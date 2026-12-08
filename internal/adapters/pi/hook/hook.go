package hook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/pi/buildinfo"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/pi/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/pi/parse"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/state"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

func RunCLI(args []string) int {
	home, _ := os.UserHomeDir()
	fs := flag.NewFlagSet("hook pi", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	snapshotPath := fs.String("snapshot", "", "Terminal snapshot file")
	prepare := fs.Bool("prepare-snapshot", false, "Filter a terminal snapshot from stdin before writing it")
	path := fs.String("config", agentfiles.ConfigPath(home, "pi"), "Runtime configuration")
	drain := fs.Bool("drain", false, "Drain queued Pi snapshots")
	workerLock := fs.String("worker-lock", "", "Pi worker lock file")
	if fs.Parse(args) != nil || fs.NArg() != 0 || *snapshotPath == "" {
		return 1
	}
	cfg, err := config.LoadConfig(*path)
	if err != nil {
		return 1
	}
	if cfg.PrivacyInvalid {
		appendLog(cfg.LogFile, "invalid privacy policy", map[string]any{"code": "PRIVACY_POLICY_INVALID"})
	}
	if *prepare {
		if err := prepareSnapshot(os.Stdin, *snapshotPath, cfg); err != nil {
			appendLog(cfg.LogFile, "snapshot preparation failed", map[string]any{"code": "PREPARE_FAILED"})
			return 1
		}
		return 0
	}

	var processErr error
	if *drain {
		processErr = DrainQueue(*snapshotPath, *workerLock, cfg, nil)
	} else {
		processErr = ProcessFile(*snapshotPath, cfg, nil)
	}
	if processErr != nil {
		appendLog(cfg.LogFile, "Pi telemetry error", map[string]any{"stage": "process", "code": "PROCESS_FAILED"})
		return 1
	}
	return 0
}

// ProcessFile handles one connector handoff file. Upload failures keep the file
// for a bounded opportunistic retry launched by a later terminal request.
func ProcessFile(path string, cfg config.Config, client *http.Client) error {
	absolute, err := validateSnapshotPath(path, cfg)
	if err != nil {
		return err
	}
	cleanup(cfg, time.Now())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return processSnapshot(ctx, absolute, cfg, client)
}

func validateSnapshotPath(path string, cfg config.Config) (string, error) {
	// Refuse arbitrary paths: only regular JSON files in Pi's handoff directory.
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	directory, err := filepath.Abs(filepath.Join(cfg.StateDir, "queue"))
	if err != nil {
		return "", err
	}
	if filepath.Dir(absolute) != directory || !strings.HasSuffix(absolute, ".json") {
		return "", errors.New("invalid Pi snapshot path")
	}
	info, err := os.Lstat(absolute)
	if os.IsNotExist(err) {
		return absolute, nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("invalid Pi snapshot file")
	}
	return absolute, nil
}

const maxDrainFiles = 8

// DrainQueue serializes nearby parent and child terminal snapshots in one
// bounded worker. The JS extension creates the lock before spawning this
// process, which avoids a burst of workers when several Pi processes settle at
// the same time.
func DrainQueue(primary, lockPath string, cfg config.Config, client *http.Client) error {
	primary, err := validateSnapshotPath(primary, cfg)
	if err != nil {
		return err
	}
	expectedLock, err := filepath.Abs(filepath.Join(cfg.StateDir, "pi-worker.lock"))
	if err != nil {
		return err
	}
	lockPath, err = filepath.Abs(lockPath)
	if err != nil || lockPath != expectedLock {
		return errors.New("invalid Pi worker lock path")
	}
	lockInfo, err := os.Lstat(lockPath)
	if err != nil || !lockInfo.Mode().IsRegular() {
		return errors.New("invalid Pi worker lock file")
	}
	defer os.Remove(lockPath)
	cleanup(cfg, time.Now())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	attempted := map[string]bool{}
	var failures []error
	for len(attempted) < maxDrainFiles {
		paths := queuedSnapshots(primary, cfg)
		var next string
		for _, path := range paths {
			if !attempted[path] {
				next = path
				break
			}
		}
		if next == "" {
			// Release before the final rescan. A snapshot already written by a
			// process that observed the old lock is then claimed here; a later
			// writer can acquire the lock and start its own worker.
			_ = os.Remove(lockPath)
			paths = queuedSnapshots(primary, cfg)
			for _, path := range paths {
				if !attempted[path] {
					next = path
					break
				}
			}
			if next == "" {
				break
			}
			file, lockErr := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if lockErr != nil {
				break
			}
			_ = file.Close()
		}
		attempted[next] = true
		if err := processSnapshot(ctx, next, cfg, client); err != nil && !errors.Is(err, errClaimBusy) {
			failures = append(failures, err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return errors.Join(failures...)
}

func queuedSnapshots(primary string, cfg config.Config) []string {
	paths := []string{}
	if _, err := os.Lstat(primary); err == nil {
		paths = append(paths, primary)
	}
	entries, _ := os.ReadDir(filepath.Join(cfg.StateDir, "queue"))
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(cfg.StateDir, "queue", entry.Name())
		if path != primary {
			names = append(names, path)
		}
	}
	sort.Strings(names)
	return append(paths, names...)
}

func processSnapshot(ctx context.Context, path string, cfg config.Config, client *http.Client) error {
	if !cfg.Enabled {
		return removeSnapshot(path, cfg)
	}
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Size() > maxSnapshotBytes {
		return errors.Join(errors.New("Pi snapshot exceeds size limit"), removeSnapshot(path, cfg))
	}
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	snapshot, err := parse.DecodeSnapshot(body)
	if err != nil {
		_ = removeSnapshot(path, cfg)
		return err
	}
	filtered := snapshot.Filter(cfg)
	if filtered.PrivacyRevision != snapshot.PrivacyRevision {
		// A legacy or stale-policy snapshot can be retried later. Replace
		// it before any network attempt so the queue retains safe content.
		body, err = writeSnapshot(path, filtered)
		if err != nil {
			return errors.Join(err, removeSnapshot(path, cfg))
		}
		snapshot = filtered
	}

	if err := uploadSnapshotContext(ctx, snapshot, body, cfg, client); err != nil {
		return err
	}
	return removeSnapshot(path, cfg)
}

func removeSnapshot(path string, cfg config.Config) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		appendLog(cfg.LogFile, "Pi telemetry error", map[string]any{"stage": "cleanup", "code": "REMOVE_FAILED"})
		return err
	}
	return nil
}

func uploadWithRetry(ctx context.Context, uploader transport.Client, signal string, body []byte) (transport.Result, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return transport.Result{}, err
		}
		result, err := uploader.Upload(signal, body)
		if err == nil || attempt == 2 {
			return result, err
		}
		var networkErr *url.Error
		retryable := errors.As(err, &networkErr) || result.StatusCode == 429 ||
			result.StatusCode == 502 || result.StatusCode == 503 || result.StatusCode == 504
		if !retryable {
			return result, err
		}
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 500 * time.Millisecond):
		}
	}
}

var errClaimBusy = errors.New("Pi turn is being uploaded")

// Bind every HTTP attempt to the same per-snapshot deadline without changing other adapters.
type deadlineTransport struct {
	ctx  context.Context
	base http.RoundTripper
}

func (t deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(t.ctx, cancel)
	release := func() { stop(); cancel() }
	response, err := t.base.RoundTrip(r.Clone(ctx))
	if err != nil {
		release()
		return nil, err
	}
	response.Body = &deadlineBody{ReadCloser: response.Body, release: release}
	return response, nil
}

type deadlineBody struct {
	io.ReadCloser
	release func()
}

func (b *deadlineBody) Close() error { defer b.release(); return b.ReadCloser.Close() }

func uploadSnapshotContext(ctx context.Context, snapshot parse.Snapshot, body []byte, cfg config.Config, client *http.Client) error {
	turn, err := parse.Normalize(snapshot, cfg)
	if err != nil {
		return err
	}
	if turn.SessionID == "" {
		return nil
	}
	manager := state.Manager{Root: filepath.Join(cfg.StateDir, "uploads"), StaleAfter: 5 * time.Minute}
	hash := sha256.Sum256(body)
	claim, err := manager.Claim(turn.SessionID, turn.TurnID, hex.EncodeToString(hash[:]))
	if errors.Is(err, state.ErrAlreadyCompleted) {
		return nil
	}
	if err != nil {
		return err
	}
	if claim == nil {
		return errClaimBusy
	}
	defer claim.Release()
	spans := buildSpans(turn)
	if len(spans) == 0 {
		return nil
	}
	items := buildMetrics(spans)
	// Session/run identifiers belong on traces, not default metric dimensions.
	for i := range items {
		for _, key := range []string{"session_id", "gen_ai.conversation.id", "run_id", "run_ids"} {
			delete(items[i].Attributes, key)
		}
	}
	httpClient := http.Client{Timeout: cfg.Transport.Timeout}
	if client != nil {
		httpClient = *client
	}
	base := httpClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	httpClient.Transport = deadlineTransport{ctx: ctx, base: base}
	uploader := transport.Client{Config: cfg.Transport, HTTPClient: &httpClient}
	signals := []struct {
		name string
		body []byte
	}{
		{"traces", proto.EncodeExportTraceServiceRequest(otlp.SpansToProtoRequest(spans))},
		{"metrics", proto.EncodeExportMetricsServiceRequest(otlp.MetricsToProtoRequest(items))},
	}
	for _, signal := range signals {
		if claim.SignalWasUploaded(signal.name) {
			continue
		}
		result, err := uploadWithRetry(ctx, uploader, signal.name, signal.body)
		if err != nil {
			appendLog(cfg.LogFile, "Pi telemetry error", map[string]any{"stage": "upload", "signal": signal.name, "http_status": result.StatusCode, "code": "UPLOAD_FAILED"})
			return err
		}
		if err := claim.MarkSignalUploaded(signal.name, map[string]any{"status": result.StatusCode}); err != nil {
			return err
		}
	}
	if err := claim.Complete("traces", "metrics"); err != nil {
		return err
	}
	appendLog(cfg.LogFile, "uploaded Pi turn", map[string]any{"spans": len(spans), "metrics": len(items)})
	return nil
}

// buildSpans keeps Pi on the published GenAI/GTrace semantic fields. The shared
// builder also emits legacy presentation aliases used by other adapters.
func buildSpans(turn model.Turn) []model.Span {
	spans := (semantic.Builder{ScopeName: "gtrace-pi-collector", ScopeVersion: buildinfo.Version}).Build(turn)
	for i := range spans {
		if strings.HasPrefix(spans[i].Name, "skill:") && spans[i].Attributes["status"] == "completed" {
			spans[i].Attributes["status"] = "ok"
		}
		for _, key := range []string{"gtrace.observation.input", "gtrace.observation.output", "gtrace.observation.type", "gtrace.usage", "gtrace.model.name"} {
			delete(spans[i].Attributes, key)
		}
	}
	return spans
}

// Preserve the request terminal state separately from the aggregate status.
func buildMetrics(spans []model.Span) []model.Metric {
	items := metrics.Build(spans)
	for _, span := range spans {
		if span.Name != "invoke_agent" {
			continue
		}
		for i := range items {
			if items[i].Name == "gen_ai.workflow.duration" {
				items[i].Attributes["final_status"] = span.Attributes["final_status"]
			}
		}
	}
	return items
}
