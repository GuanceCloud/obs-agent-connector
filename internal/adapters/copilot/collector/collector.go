package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/buildinfo"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

var ErrBusy = errors.New("Copilot collector is already running")

type Options struct {
	Config     config.Config
	HTTPClient *http.Client
	// Negative delays disable waiting in deterministic tests. Zero selects
	// production defaults: two seconds to settle, five seconds before retry.
	SettleDelay  time.Duration
	RetryDelay   time.Duration
	PollInterval time.Duration
	IdleTimeout  time.Duration
	Now          func() time.Time
	// AfterCommit permits crash-boundary verification without a live model.
	AfterCommit   func() error
	RefreshConfig func() config.Config
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}
func (o Options) settleDelay() time.Duration {
	if o.SettleDelay < 0 {
		return 0
	}
	if o.SettleDelay == 0 {
		return 2 * time.Second
	}
	return o.SettleDelay
}
func (o Options) retryDelay() time.Duration {
	if o.RetryDelay < 0 {
		return 0
	}
	if o.RetryDelay == 0 {
		return 5 * time.Second
	}
	return o.RetryDelay
}

// ProcessOnce is also the recovery entry point for persisted outboxes. The
// worker uses the same transaction and uploads under one process lock.
func ProcessOnce(options Options) error {
	if !options.Config.Enabled {
		return nil
	}
	if stopped(options.Config.StateDir) {
		return nil
	}
	lock, err := acquire(options.Config.StateDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	_, err = process(options)
	return err
}

func Run(ctx context.Context, options Options) error {
	if !options.Config.Enabled {
		return nil
	}
	if stopped(options.Config.StateDir) {
		return nil
	}
	lock, err := acquire(options.Config.StateDir)
	if err != nil {
		return err
	}
	defer func() {
		if lock != nil {
			lock.Close()
		}
	}()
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
			refreshed := options.RefreshConfig()
			if refreshed.StateDir != options.Config.StateDir {
				return nil
			}
			options.Config = refreshed
			if !options.Config.Enabled {
				return nil
			}
		}
		progress, passErr := process(options)
		if passErr != nil {
			_ = hooklog.Append(options.Config.LogFile, "Copilot collector failed", map[string]any{"error": passErr.Error()})
		}
		if progress {
			lastProgress = time.Now()
		}
		if time.Since(lastProgress) >= idle {
			// Unlock before the final wake check. A concurrent Hook either
			// leaves a wake we consume or starts another worker after unlock.
			lock.Close()
			lock = nil
			entries, _ := filepath.Glob(filepath.Join(options.Config.StateDir, "wake", "*.json"))
			if len(entries) == 0 {
				return passErr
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

func stopped(dir string) bool { _, err := os.Stat(filepath.Join(dir, "stopped")); return err == nil }

// Stop holds the same OS lock through unregistering and removal. Existing
// workers observe the marker on their next pass; killed workers release their
// locks automatically. A fresh successful installation removes this marker.
func Stop(dir string) (func(), error) {
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	} else if err != nil {
		return nil, err
	}
	if err := atomicWrite(filepath.Join(dir, "stopped"), []byte("stopped\n")); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		lock, err := acquire(dir)
		if err == nil {
			return func() { _ = lock.Close() }, nil
		}
		if !errors.Is(err, ErrBusy) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, errors.New("Copilot worker has not stopped; managed files were retained")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func acquire(dir string) (*os.File, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("Copilot state directory is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "worker.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	locked, err := lockFile(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	if !locked {
		f.Close()
		return nil, ErrBusy
	}
	return f, nil
}

func process(o Options) (bool, error) {
	cfg := o.Config
	path := filepath.Join(cfg.StateDir, "collector.json")
	s, err := loadStore(path)
	if err != nil {
		return false, err
	}
	for key, stored := range s.Records {
		sanitizeRecord(&stored.Record, cfg)
		s.Records[key] = stored
	}
	for _, b := range s.Outbox {
		sanitizeSpans(b.Spans, cfg)
	}
	wakes, err := consumeWakes(s, cfg.StateDir)
	if err != nil {
		return false, err
	}
	progress, ingestErr := ingest(s, cfg, o.now())
	if err := prepareBatches(s, o); err != nil {
		return false, err
	}
	// Persist all decoded records/outbox and offsets as one durable commit
	// before any remote request or removal of wake files.
	if err := saveStore(path, s); err != nil {
		return false, err
	}
	if o.AfterCommit != nil {
		if err := o.AfterCommit(); err != nil {
			return false, err
		}
	}
	for _, wake := range wakes {
		_ = os.Remove(wake)
	}
	uploadErr := uploadBatches(s, path, o)
	if ingestErr != nil || uploadErr != nil {
		return progress || len(wakes) > 0, errors.Join(ingestErr, uploadErr)
	}
	return progress || len(wakes) > 0, nil
}

func consumeWakes(s *store, dir string) ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "wake", "*.json"))
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var wake Wake
		if len(body) > 4096 || json.Unmarshal(body, &wake) != nil {
			return nil, errors.New("invalid Copilot wake record")
		}
		if wake.Event == "agentStop" && wake.TraceID != "" && wake.SpanID != "" && wake.StopReason != "" {
			key := wake.TraceID + "/" + wake.SpanID
			if !s.Completed[key] {
				s.Hints[key] = wake.StopReason
			}
		}
	}
	return paths, nil
}

func prepareBatches(s *store, o Options) error {
	records := make([]native.Record, 0, len(s.Records))
	for _, stored := range s.Records {
		records = append(records, stored.Record)
	}
	turns, err := native.BuildTurns(records, native.Options{ResourceAttributes: o.Config.ResourceAttributes, CaptureContent: o.Config.CaptureContent, MaxChars: o.Config.MaxChars, TerminalHints: s.Hints})
	if err != nil {
		return err
	}
	for _, turn := range turns {
		key := turn.TraceID + "/" + turn.RootSpanID
		if s.Completed[key] || s.Outbox[key] != nil {
			continue
		}
		root, ok := s.Records[key]
		if !ok {
			continue
		}
		latest := root.SeenAt
		for _, candidate := range s.Records {
			if belongsTo(candidate.Record, root.Record, s.Records) && candidate.SeenAt > latest {
				latest = candidate.SeenAt
			}
		}
		if o.now().UnixNano()-latest < o.settleDelay().Nanoseconds() {
			continue
		}
		spans := (semantic.Builder{ScopeName: "obs-agent-connector/copilot", ScopeVersion: buildinfo.Version}).Build(turn)
		if len(spans) == 0 {
			continue
		}
		s.Outbox[key] = &batch{Spans: spans, Metrics: metrics.Build(spans)}
		delete(s.Hints, key)
	}
	// Keep ancestors needed by a still-pending nested invocation, even if its
	// parent's payload was already sent. Compute removals before mutating the
	// graph so map iteration order cannot change child causality.
	protected := map[string]bool{}
	for key, stored := range s.Records {
		if stored.Record.Attributes["gen_ai.operation.name"] != "invoke_agent" || s.Outbox[key] != nil || s.Completed[key] {
			continue
		}
		current := stored.Record
		for depth := 0; depth < 128; depth++ {
			id := recordKey(current)
			if protected[id] {
				break
			}
			protected[id] = true
			parent, ok := s.Records[current.TraceID+"/"+current.ParentSpanID]
			if !ok {
				break
			}
			current = parent.Record
		}
	}
	var retired []string
	for key, stored := range s.Records {
		if protected[key] {
			continue
		}
		owner := invocationOwner(stored.Record, s.Records)
		if s.Outbox[owner] != nil || s.Completed[owner] {
			retired = append(retired, key)
		}
	}
	for _, key := range retired {
		delete(s.Records, key)
	}
	return nil
}

func invocationOwner(record native.Record, records map[string]storedRecord) string {
	for depth := 0; depth < 128; depth++ {
		if record.Attributes["gen_ai.operation.name"] == "invoke_agent" {
			return recordKey(record)
		}
		parent, ok := records[record.TraceID+"/"+record.ParentSpanID]
		if !ok || parent.Record.SpanID == record.SpanID {
			return ""
		}
		record = parent.Record
	}
	return ""
}

func belongsTo(record, root native.Record, records map[string]storedRecord) bool {
	if record.TraceID != root.TraceID {
		return false
	}
	if record.Attributes["gen_ai.operation.name"] == "invoke_agent" && record.SpanID != root.SpanID {
		return false
	}
	for depth := 0; depth < 128; depth++ {
		if record.SpanID == root.SpanID {
			return true
		}
		parent, ok := records[record.TraceID+"/"+record.ParentSpanID]
		if !ok || parent.Record.SpanID == record.SpanID {
			return false
		}
		// Do not compact another invocation nested below this one.
		if parent.Record.Attributes["gen_ai.operation.name"] == "invoke_agent" && parent.Record.SpanID != root.SpanID {
			return false
		}
		record = parent.Record
	}
	return false
}

func uploadBatches(s *store, path string, o Options) error {
	keys := make([]string, 0, len(s.Outbox))
	for key := range s.Outbox {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	client := transport.Client{Config: o.Config.Transport, HTTPClient: o.HTTPClient}
	var failures []error
	for _, key := range keys {
		b := s.Outbox[key]
		if o.now().UnixNano() < b.RetryAt {
			continue
		}
		for _, signal := range []string{"traces", "metrics"} {
			if signal == "traces" && b.TracesUploaded || signal == "metrics" && b.MetricsUploaded {
				continue
			}
			var body []byte
			if signal == "traces" {
				body = proto.EncodeExportTraceServiceRequest(otlp.SpansToProtoRequest(b.Spans))
			} else {
				body = proto.EncodeExportMetricsServiceRequest(otlp.MetricsToProtoRequest(b.Metrics))
			}
			if signal == "metrics" && len(b.Metrics) == 0 {
				b.MetricsUploaded = true
			} else {
				if _, err := client.Upload(signal, body); err != nil {
					b.RetryAt = o.now().Add(o.retryDelay()).UnixNano()
					failures = append(failures, fmt.Errorf("Copilot %s upload: %w", signal, err))
					if err := saveStore(path, s); err != nil {
						return err
					}
					break
				}
				if signal == "traces" {
					b.TracesUploaded = true
				} else {
					b.MetricsUploaded = true
				}
			}
			if err := saveStore(path, s); err != nil {
				return err
			}
		}
		if b.TracesUploaded && b.MetricsUploaded {
			s.Completed[key] = true
			delete(s.Outbox, key)
			if err := saveStore(path, s); err != nil {
				return err
			}
			_ = hooklog.Append(o.Config.LogFile, "Copilot invocation uploaded", map[string]any{"spans": len(b.Spans), "metrics": len(b.Metrics)})
		}
	}
	return errors.Join(failures...)
}
