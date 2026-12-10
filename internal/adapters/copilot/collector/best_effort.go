package collector

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

const (
	bestEffortCheckpointName = "file-checkpoint.json"
	bestEffortMaxIDs         = 10_000
	bestEffortMaxPending     = 10_000
	bestEffortMaxBytes       = 8 << 20
	bestEffortMaxCursors     = 64
	bestEffortTTL            = 5 * time.Minute
	bestEffortBatchTTL       = 5 * time.Minute
	bestEffortAttempts       = 3
	bestEffortTruncateBytes  = 32 << 20
)

// This checkpoint deliberately has no records, spans, metrics or upload queue.
// Advancing it before an upload permits bounded loss after a worker exit.
type bestEffortCheckpoint struct {
	Version int                `json:"version"`
	Cursors map[string]*cursor `json:"cursors"`
	Seen    map[string]int64   `json:"seen"`
}

type bestEffortAttempt struct {
	CreatedAt      int64
	TraceAttempts  int
	MetricAttempts int
}

type bestEffortState struct {
	store          *store
	seenUntil      map[string]int64
	seenOrder      []string
	seenHead       int
	attempts       map[string]*bestEffortAttempt
	payloadSizes   map[string]int
	payloadOrder   []string
	payloadHead    int
	payloadBytes   int
	dropped        uint64
	lastLoggedDrop uint64
	checkpoint     []byte
	reset          bool
}

// RunBestEffort is the normal FILE-mode worker. Pending telemetry lives only in
// this process; a later Hook resumes file cursors, never an earlier upload queue.
// The older Run/ProcessOnce entry points retain their recovery compatibility.
func RunBestEffort(ctx context.Context, options Options) error {
	if !options.Config.Enabled || stopped(options.Config.StateDir) {
		return nil
	}
	lock, err := acquire(options.Config.StateDir)
	if err != nil {
		return err
	}
	defer func() {
		if lock != nil {
			_ = lock.Close()
		}
	}()
	state, err := loadBestEffort(options.Config.StateDir, options.now())
	if err != nil {
		return err
	}
	poll, idle := options.PollInterval, options.IdleTimeout
	if poll <= 0 {
		poll = time.Second
	}
	if idle <= 0 {
		idle = 45 * time.Second
	}
	lastProgress := time.Now()
	for {
		if stopped(options.Config.StateDir) {
			return nil
		}
		if options.RefreshConfig != nil {
			next := options.RefreshConfig()
			if !next.Enabled || next.StateDir != options.Config.StateDir {
				return nil
			}
			options.Config = next
		}
		progress, passErr := state.process(options)
		if passErr != nil {
			// Avoid putting request payloads or upload credentials in diagnostics.
			_ = hooklog.Append(options.Config.LogFile, "Copilot file collection failed", nil)
		}
		if progress {
			lastProgress = time.Now()
		}
		if time.Since(lastProgress) >= idle {
			_ = lock.Close()
			lock = nil
			wakes, _ := filepath.Glob(filepath.Join(options.Config.StateDir, "wake", "*.json"))
			if len(wakes) == 0 {
				return nil
			}
			lock, err = acquire(options.Config.StateDir)
			if errors.Is(err, ErrBusy) {
				return nil
			}
			if err != nil {
				return err
			}
			lastProgress = time.Now()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func loadBestEffort(dir string, now time.Time) (*bestEffortState, error) {
	state := &bestEffortState{
		store:     &store{Version: 1, Cursors: map[string]*cursor{}, Records: map[string]storedRecord{}, Seen: map[string]bool{}, Completed: map[string]bool{}, Outbox: map[string]*batch{}, Hints: map[string]string{}},
		seenUntil: map[string]int64{}, attempts: map[string]*bestEffortAttempt{}, payloadSizes: map[string]int{},
	}
	path := filepath.Join(dir, bestEffortCheckpointName)
	body, err := readSmallCheckpoint(path)
	if errors.Is(err, os.ErrNotExist) {
		// The old state begins with version and cursors. Stream only that prefix
		// so old payloads/outboxes are neither restored nor held in memory.
		state.store.Cursors, err = legacyBestEffortCursors(filepath.Join(dir, "collector.json"))
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	} else if err == nil {
		var checkpoint bestEffortCheckpoint
		if json.Unmarshal(body, &checkpoint) != nil || checkpoint.Version != 1 || checkpoint.Cursors == nil || checkpoint.Seen == nil {
			state.reset = true
			return state, nil
		}
		state.store.Cursors = checkpoint.Cursors
		state.seenUntil = checkpoint.Seen
		state.checkpoint = body
	}
	if err != nil {
		var pathError *os.PathError
		if errors.As(err, &pathError) {
			return nil, err
		}
		state.store.Cursors = map[string]*cursor{}
		state.reset = true
		return state, nil
	}
	if state.store.Cursors == nil {
		state.store.Cursors = map[string]*cursor{}
	}
	for key := range state.seenUntil {
		state.store.Seen[key] = true
		state.seenOrder = append(state.seenOrder, key)
	}
	sort.Slice(state.seenOrder, func(i, j int) bool {
		left, right := state.seenOrder[i], state.seenOrder[j]
		if state.seenUntil[left] != state.seenUntil[right] {
			return state.seenUntil[left] < state.seenUntil[right]
		}
		return left < right
	})
	state.expire(now)
	state.boundSeen()
	state.boundCursors(nil)
	return state, nil
}

func readSmallCheckpoint(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, 2<<20+1))
	if err == nil && len(body) > 2<<20 {
		err = errors.New("Copilot file checkpoint exceeds 2 MiB")
	}
	return body, err
}

func legacyBestEffortCursors(path string) (map[string]*cursor, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	decoder := json.NewDecoder(io.LimitReader(f, 2<<20))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errors.New("invalid previous Copilot file state")
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		if key == "cursors" {
			var cursors map[string]*cursor
			if err := decoder.Decode(&cursors); err != nil {
				return nil, err
			}
			return cursors, nil
		}
		// Version precedes cursors in the connector's legacy snapshot. Refuse
		// an unexpected payload prefix rather than recovering an old queue.
		if key != "version" {
			return nil, errors.New("previous Copilot file state has no cursor prefix")
		}
		var version int
		if err := decoder.Decode(&version); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("previous Copilot file state has no cursors")
}

func (s *bestEffortState) process(o Options) (bool, error) {
	now := o.now()
	if s.reset {
		// A lost checkpoint must not turn old native data into a replay queue.
		// Discard the existing prefix and resume future appends instead.
		if err := s.resumeAfterReset(o.Config); err != nil {
			return false, err
		}
		s.reset = false
		_ = hooklog.Append(o.Config.LogFile, "Copilot file checkpoint reset; existing file contents skipped", nil)
	}
	s.expire(now)
	for key, stored := range s.store.Records {
		sanitizeRecord(&stored.Record, o.Config)
		s.store.Records[key] = stored
	}
	for _, pending := range s.store.Outbox {
		sanitizeSpans(pending.Spans, o.Config)
	}
	wakes, err := consumeWakes(s.store, o.Config.StateDir)
	if err != nil {
		return false, err
	}
	for len(s.store.Hints) > bestEffortMaxIDs {
		for key := range s.store.Hints {
			delete(s.store.Hints, key)
			break
		}
	}
	policy := &ingestPolicy{activeOnly: true, onRecord: func(key string) {
		s.noteSeen(key, now)
		s.trackPayload("r:"+key, s.store.Records[key])
		s.trimPayload()
	}, onDrop: func() { s.dropped++ }}
	cfg := o.Config
	if len(cfg.NativeFiles) > bestEffortMaxCursors {
		cfg.NativeFiles = cfg.NativeFiles[:bestEffortMaxCursors]
	}
	progress, ingestErr := ingestWithPolicy(s.store, cfg, now, policy)
	if err := prepareBatches(s.store, o); err != nil {
		return progress, err
	}
	s.syncPayloads(now)
	s.boundCursors(cfg.NativeFiles)
	cleanErr := s.cleanManagedFiles(cfg)
	// Only identity/cursor changes reach disk. There is deliberately no durable
	// upload transaction; a crash after this point may lose the in-memory turn.
	if err := s.saveCheckpoint(cfg.StateDir); err != nil {
		return progress, err
	}
	for _, wake := range wakes {
		_ = os.Remove(wake)
	}
	uploaded, uploadErr := s.upload(o, now)
	if s.dropped != s.lastLoggedDrop {
		_ = hooklog.Append(cfg.LogFile, "Copilot file telemetry dropped", map[string]any{"dropped": s.dropped})
		s.lastLoggedDrop = s.dropped
	}
	return progress || len(wakes) > 0 || uploaded, errors.Join(ingestErr, cleanErr, uploadErr)
}

func (s *bestEffortState) noteSeen(key string, now time.Time) {
	if _, exists := s.seenUntil[key]; !exists {
		s.seenOrder = append(s.seenOrder, key)
	}
	s.seenUntil[key] = now.Add(bestEffortTTL).UnixNano()
	s.boundSeen()
}

func (s *bestEffortState) boundSeen() {
	for len(s.seenUntil) > bestEffortMaxIDs && s.seenHead < len(s.seenOrder) {
		s.forgetID(s.seenOrder[s.seenHead])
		s.seenHead++
	}
	if s.seenHead > bestEffortMaxIDs {
		s.seenOrder = append([]string(nil), s.seenOrder[s.seenHead:]...)
		s.seenHead = 0
	}
}

func (s *bestEffortState) forgetID(key string) {
	delete(s.seenUntil, key)
	delete(s.store.Seen, key)
	delete(s.store.Completed, key)
	delete(s.store.Hints, key)
}

func (s *bestEffortState) expire(now time.Time) {
	forgotten := false
	for key, expiry := range s.seenUntil {
		if expiry <= now.UnixNano() {
			s.forgetID(key)
			forgotten = true
		}
	}
	if forgotten {
		s.seenOrder = s.seenOrder[:0]
		for key := range s.seenUntil {
			s.seenOrder = append(s.seenOrder, key)
		}
		sort.Slice(s.seenOrder, func(i, j int) bool {
			return s.seenUntil[s.seenOrder[i]] < s.seenUntil[s.seenOrder[j]]
		})
		s.seenHead = 0
	}
	for key, stored := range s.store.Records {
		if now.UnixNano()-stored.SeenAt >= int64(bestEffortTTL) {
			delete(s.store.Records, key)
			s.removePayload("r:" + key)
			s.dropped++
		}
	}
	for key, attempt := range s.attempts {
		if now.UnixNano()-attempt.CreatedAt >= int64(bestEffortBatchTTL) {
			s.dropBatch(key)
		}
	}
}

func (s *bestEffortState) trackPayload(key string, value any) {
	if _, exists := s.payloadSizes[key]; exists {
		return
	}
	body, err := json.Marshal(value)
	if err != nil {
		return
	}
	s.payloadSizes[key] = len(body)
	s.payloadBytes += len(body)
	s.payloadOrder = append(s.payloadOrder, key)
}

func (s *bestEffortState) removePayload(key string) {
	s.payloadBytes -= s.payloadSizes[key]
	delete(s.payloadSizes, key)
}

func (s *bestEffortState) syncPayloads(now time.Time) {
	for key := range s.payloadSizes {
		if strings.HasPrefix(key, "r:") && s.store.Records[key[2:]].Record.SpanID == "" || strings.HasPrefix(key, "b:") && s.store.Outbox[key[2:]] == nil {
			s.removePayload(key)
		}
	}
	for key, pending := range s.store.Outbox {
		if s.attempts[key] == nil {
			s.attempts[key] = &bestEffortAttempt{CreatedAt: now.UnixNano()}
		}
		s.trackPayload("b:"+key, pending)
	}
	s.trimPayload()
}

func (s *bestEffortState) trimPayload() {
	for (s.payloadBytes > bestEffortMaxBytes || len(s.payloadSizes) > bestEffortMaxPending) && s.payloadHead < len(s.payloadOrder) {
		key := s.payloadOrder[s.payloadHead]
		s.payloadHead++
		if _, exists := s.payloadSizes[key]; !exists {
			continue
		}
		if strings.HasPrefix(key, "r:") {
			delete(s.store.Records, key[2:])
			s.removePayload(key)
			s.dropped++
		} else {
			s.dropBatch(key[2:])
		}
	}
	if len(s.payloadOrder) > 2*bestEffortMaxPending {
		order := make([]string, 0, len(s.payloadSizes))
		for _, key := range s.payloadOrder[s.payloadHead:] {
			if _, exists := s.payloadSizes[key]; exists {
				order = append(order, key)
			}
		}
		s.payloadOrder, s.payloadHead = order, 0
	}
}

func (s *bestEffortState) dropBatch(key string) {
	if s.store.Outbox[key] != nil {
		s.dropped++
	}
	delete(s.store.Outbox, key)
	delete(s.attempts, key)
	s.removePayload("b:" + key)
	if s.store.Seen[key] {
		s.store.Completed[key] = true
	}
}

func (s *bestEffortState) upload(o Options, now time.Time) (bool, error) {
	keys := make([]string, 0, len(s.store.Outbox))
	for key := range s.store.Outbox {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	client := transport.Client{Config: o.Config.Transport, HTTPClient: o.HTTPClient}
	progress := false
	var failures []error
	for _, key := range keys {
		pending, attempt := s.store.Outbox[key], s.attempts[key]
		if attempt == nil || now.UnixNano() < pending.RetryAt {
			continue
		}
		for _, signal := range []string{"traces", "metrics"} {
			if signal == "traces" && pending.TracesUploaded || signal == "metrics" && pending.MetricsUploaded {
				continue
			}
			var body []byte
			if signal == "traces" {
				attempt.TraceAttempts++
				body = proto.EncodeExportTraceServiceRequest(otlp.SpansToProtoRequest(pending.Spans))
			} else {
				attempt.MetricAttempts++
				body = proto.EncodeExportMetricsServiceRequest(otlp.MetricsToProtoRequest(pending.Metrics))
			}
			progress = true
			var err error
			if signal != "metrics" || len(pending.Metrics) != 0 {
				_, err = client.Upload(signal, body)
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("Copilot %s upload failed", signal))
				if signal == "traces" && attempt.TraceAttempts >= bestEffortAttempts || signal == "metrics" && attempt.MetricAttempts >= bestEffortAttempts {
					s.dropBatch(key)
				} else {
					pending.RetryAt = now.Add(o.retryDelay()).UnixNano()
				}
				break
			}
			if signal == "traces" {
				pending.TracesUploaded = true
			} else {
				pending.MetricsUploaded = true
			}
		}
		if pending.TracesUploaded && pending.MetricsUploaded {
			delete(s.store.Outbox, key)
			delete(s.attempts, key)
			s.removePayload("b:" + key)
			if s.store.Seen[key] {
				s.store.Completed[key] = true
			}
			_ = hooklog.Append(o.Config.LogFile, "Copilot invocation uploaded", map[string]any{"spans": len(pending.Spans), "metrics": len(pending.Metrics)})
		}
	}
	return progress, errors.Join(failures...)
}

func (s *bestEffortState) boundCursors(active []string) {
	if len(s.store.Cursors) <= bestEffortMaxCursors {
		return
	}
	activePaths := map[string]bool{}
	for _, path := range active {
		activePaths[path] = true
	}
	keys := make([]string, 0, len(s.store.Cursors))
	for key := range s.store.Cursors {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		left, right := s.store.Cursors[keys[i]], s.store.Cursors[keys[j]]
		leftActive, rightActive := left != nil && activePaths[left.Path], right != nil && activePaths[right.Path]
		if leftActive != rightActive {
			return leftActive
		}
		return keys[i] < keys[j]
	})
	for _, key := range keys[bestEffortMaxCursors:] {
		delete(s.store.Cursors, key)
	}
}

func (s *bestEffortState) saveCheckpoint(dir string) error {
	body, err := json.Marshal(bestEffortCheckpoint{Version: 1, Cursors: s.store.Cursors, Seen: s.seenUntil})
	if err != nil || bytes.Equal(body, s.checkpoint) {
		return err
	}
	if err := atomicWrite(filepath.Join(dir, bestEffortCheckpointName), body); err != nil {
		return err
	}
	s.checkpoint = body
	return nil
}

func (s *bestEffortState) cleanManagedFiles(cfg config.Config) error {
	managed := filepath.Dir(cfg.LogFile)
	if filepath.Base(managed) != "copilot" || filepath.Base(filepath.Dir(managed)) != ".obs-agent-connector" {
		return nil
	}
	nativeDir := filepath.Join(managed, "native")
	// Resolve ancestors above the managed directory (including macOS /var),
	// then forbid links in every connector-owned component itself.
	base := filepath.Dir(filepath.Dir(managed))
	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return nil
	}
	for _, directory := range []string{filepath.Dir(managed), managed, nativeDir} {
		info, err := os.Lstat(directory)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
	}
	resolved, err := filepath.EvalSymlinks(nativeDir)
	if err != nil || filepath.Clean(resolved) != filepath.Join(resolvedBase, ".obs-agent-connector", "copilot", "native") {
		return nil
	}
	for _, path := range cfg.NativeFiles {
		if filepath.Dir(path) != nativeDir {
			continue
		}
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() < bestEffortTruncateBytes {
			continue
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		id, identityErr := fileID(f)
		current, statErr := f.Stat()
		c := s.store.Cursors[id]
		latest, pathErr := os.Lstat(path)
		if identityErr != nil || statErr != nil || pathErr != nil || c == nil || c.Offset != current.Size() || current.Size() != info.Size() || !os.SameFile(current, latest) || !os.SameFile(info, current) || !matchesAnchor(f, c) {
			_ = f.Close()
			continue
		}
		// Keep the inode so append-mode Copilot writers continue on this file.
		// A native write between the final stat and truncate may be lost; this
		// is the explicit best-effort cleanup boundary, not an atomic rotation.
		err = f.Truncate(0)
		_ = f.Close()
		if err != nil {
			return err
		}
		c.Offset, c.Anchor, c.AnchorBytes, c.Discarding = 0, "", 0, false
	}
	return nil
}

func (s *bestEffortState) resumeAfterReset(cfg config.Config) error {
	for index, path := range cfg.NativeFiles {
		if index >= bestEffortMaxCursors {
			break
		}
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		info, statErr := f.Stat()
		id, idErr := fileID(f)
		if statErr != nil || idErr != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			return errors.New("Copilot native file is unavailable during checkpoint reset")
		}
		source := "copilot"
		if index > 0 {
			source = "vscode"
		}
		c := &cursor{Path: path, Source: source, Offset: info.Size()}
		if c.Offset > 0 {
			var last [1]byte
			if _, err := f.ReadAt(last[:], c.Offset-1); err != nil {
				_ = f.Close()
				return err
			}
			c.Discarding = last[0] != '\n'
		}
		_ = f.Close()
		s.store.Cursors[id] = c
	}
	return nil
}

// Discard oversized records without retaining their content. A skipped partial
// tail is remembered in the cursor so later bytes are discarded through newline.
func readBestEffortLine(reader *bufio.Reader, discarding bool) ([]byte, int64, bool, bool, error) {
	var line []byte
	var size int64
	dropped := discarding
	for {
		part, err := reader.ReadSlice('\n')
		size += int64(len(part))
		if !dropped && int64(len(line))+int64(len(part)) > maxLineBytes {
			dropped = true
			line = nil
		}
		if !dropped {
			line = append(line, part...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if dropped {
			return nil, size, true, err == io.EOF, nil
		}
		return line, size, false, false, err
	}
}
