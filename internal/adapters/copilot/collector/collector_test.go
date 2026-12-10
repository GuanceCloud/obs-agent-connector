package collector

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

type localReceiver func(*http.Request) (*http.Response, error)

func (f localReceiver) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func collectorTestConfig(t *testing.T) config.Config {
	t.Helper()
	dir := t.TempDir()
	return config.Config{Enabled: true, CaptureContent: "preview", MaxChars: 1000, StateDir: filepath.Join(dir, "state"), NativeFiles: []string{filepath.Join(dir, "cli.jsonl")}, LogFile: filepath.Join(dir, "hooks.json"), Transport: transport.Config{Endpoint: "http://local.invalid", TracePath: "traces", MetricsPath: "metrics", Headers: map[string]string{"Content-Encoding": "identity"}}}
}

func localClient(t *testing.T, traces, metrics *int) *http.Client {
	t.Helper()
	return &http.Client{Transport: localReceiver(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(r.URL.Path, "/traces") {
			request, err := proto.DecodeExportTraceServiceRequest(body)
			if err != nil {
				t.Fatal(err)
			}
			if len(request.ResourceSpans) == 0 {
				t.Fatal("empty trace payload")
			}
			*traces++
		} else {
			request, err := proto.DecodeExportMetricsServiceRequest(body)
			if err != nil {
				t.Fatal(err)
			}
			if len(request.ResourceMetrics) == 0 {
				t.Fatal("empty metrics payload")
			}
			*metrics++
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
}

func nativeTestLine(id, parent, operation, output string) []byte {
	attrs := map[string]any{"gen_ai.operation.name": operation, "gen_ai.conversation.id": "synthetic-session", "gen_ai.provider.name": "local", "gen_ai.request.model": "probe"}
	start, end := []int64{1700000000, 100000000}, []int64{1700000000, 900000000}
	if operation == "chat" {
		start, end = []int64{1700000000, 200000000}, []int64{1700000000, 500000000}
		attrs["gen_ai.usage.input_tokens"] = 11
		attrs["gen_ai.usage.output_tokens"] = 7
	}
	if output != "" {
		attrs["gen_ai.output.messages"] = []any{map[string]any{"role": "assistant", "parts": []any{map[string]any{"type": "text", "content": output}}}}
	}
	body, _ := json.Marshal(map[string]any{"type": "span", "traceId": "11111111111111111111111111111111", "spanId": id, "parentSpanId": parent, "name": operation, "startTime": start, "endTime": end, "attributes": attrs, "instrumentationScope": map[string]any{"name": "github.copilot", "version": "1.0.117"}})
	return append(body, '\n')
}

func appendTest(t *testing.T, path string, body []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(body); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDurableCommitRecoversWithoutSourceAndDeduplicates(t *testing.T) {
	cfg := collectorTestConfig(t)
	fixture, err := os.ReadFile("../native/testdata/two-invocations.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	appendTest(t, cfg.NativeFiles[0], fixture)
	traces, points := 0, 0
	o := Options{Config: cfg, HTTPClient: localClient(t, &traces, &points), SettleDelay: -1, RetryDelay: -1, AfterCommit: func() error { return errors.New("simulated exit after durable commit") }}
	if err := ProcessOnce(o); err == nil {
		t.Fatal("crash boundary was not reached")
	}
	s, err := loadStore(filepath.Join(cfg.StateDir, "collector.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Outbox) != 2 || traces != 0 || points != 0 {
		t.Fatalf("outbox=%d traces=%d metrics=%d", len(s.Outbox), traces, points)
	}
	if err := os.Remove(cfg.NativeFiles[0]); err != nil {
		t.Fatal(err)
	}
	o.AfterCommit = nil
	if err := ProcessOnce(o); err != nil {
		t.Fatal(err)
	}
	if traces != 2 || points != 2 {
		t.Fatalf("recovered traces=%d metrics=%d", traces, points)
	}
	appendTest(t, cfg.NativeFiles[0], fixture)
	if err := ProcessOnce(o); err != nil {
		t.Fatal(err)
	}
	if traces != 2 || points != 2 {
		t.Fatal("reread duplicated completed invocations")
	}
}

func TestPartialLargeLineWaitsAndResumes(t *testing.T) {
	cfg := collectorTestConfig(t)
	chat := nativeTestLine("cccccccccccccccc", "bbbbbbbbbbbbbbbb", "chat", strings.Repeat("x", 512<<10))
	appendTest(t, cfg.NativeFiles[0], chat[:len(chat)/2])
	traces, points := 0, 0
	o := Options{Config: cfg, HTTPClient: localClient(t, &traces, &points), SettleDelay: -1, RetryDelay: -1}
	if err := ProcessOnce(o); err != nil {
		t.Fatal(err)
	}
	s, _ := loadStore(filepath.Join(cfg.StateDir, "collector.json"))
	for _, c := range s.Cursors {
		if c.Offset != 0 {
			t.Fatal("partial line advanced cursor")
		}
	}
	appendTest(t, cfg.NativeFiles[0], chat[len(chat)/2:])
	appendTest(t, cfg.NativeFiles[0], nativeTestLine("bbbbbbbbbbbbbbbb", "", "invoke_agent", "done"))
	if err := ProcessOnce(o); err != nil {
		t.Fatal(err)
	}
	if traces != 1 || points != 1 {
		t.Fatalf("large line produced %d traces, %d metrics", traces, points)
	}
}

func TestRenameContinuesOldIdentityAndCopytruncateRescans(t *testing.T) {
	cfg := collectorTestConfig(t)
	path := cfg.NativeFiles[0]
	appendTest(t, path, nativeTestLine("cccccccccccccccc", "bbbbbbbbbbbbbbbb", "chat", "first"))
	traces, points := 0, 0
	o := Options{Config: cfg, HTTPClient: localClient(t, &traces, &points), SettleDelay: -1, RetryDelay: -1}
	if err := ProcessOnce(o); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(filepath.Dir(path), "arbitrary-renamed-file")
	if err := os.Rename(path, old); err != nil {
		t.Fatal(err)
	}
	appendTest(t, path, nil)
	appendTest(t, old, nativeTestLine("bbbbbbbbbbbbbbbb", "", "invoke_agent", "first"))
	if err := ProcessOnce(o); err != nil {
		t.Fatal(err)
	}
	if traces != 1 {
		t.Fatal("lost records appended to renamed file")
	}
	second := append(nativeTestLine("ffffffffffffffff", "eeeeeeeeeeeeeeee", "chat", "second"), nativeTestLine("eeeeeeeeeeeeeeee", "", "invoke_agent", "second")...)
	appendTest(t, path, second)
	if err := ProcessOnce(o); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".1", second, 0o600); err != nil {
		t.Fatal(err)
	}
	// Replacement is longer than the previous content; anchor comparison must
	// detect this truncate-and-rewrite even when size alone cannot.
	third := append(nativeTestLine("3434343434343434", "1212121212121212", "chat", strings.Repeat("third", 100)), nativeTestLine("1212121212121212", "", "invoke_agent", "third")...)
	if err := os.WriteFile(path, third, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ProcessOnce(o); err != nil {
		t.Fatal(err)
	}
	if traces != 3 || points != 3 {
		t.Fatalf("rotation duplicated or lost invocation: %d/%d", traces, points)
	}
}

func TestSignalRetryNeverResendsAcceptedTrace(t *testing.T) {
	cfg := collectorTestConfig(t)
	appendTest(t, cfg.NativeFiles[0], nativeTestLine("cccccccccccccccc", "bbbbbbbbbbbbbbbb", "chat", "done"))
	appendTest(t, cfg.NativeFiles[0], nativeTestLine("bbbbbbbbbbbbbbbb", "", "invoke_agent", "done"))
	traces, points := 0, 0
	client := &http.Client{Transport: localReceiver(func(r *http.Request) (*http.Response, error) {
		code := 200
		if strings.HasSuffix(r.URL.Path, "/traces") {
			traces++
		} else {
			points++
			if points == 1 {
				code = 503
			}
		}
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	o := Options{Config: cfg, HTTPClient: client, SettleDelay: -1, RetryDelay: -1}
	if err := ProcessOnce(o); err == nil {
		t.Fatal("metrics failure was swallowed")
	}
	if err := ProcessOnce(o); err != nil {
		t.Fatal(err)
	}
	if traces != 1 || points != 2 {
		t.Fatalf("signal retry=%d/%d", traces, points)
	}
}

func TestDisabledAndExclusiveWorkerAndStop(t *testing.T) {
	cfg := collectorTestConfig(t)
	cfg.Enabled = false
	if err := ProcessOnce(Options{Config: cfg}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cfg.StateDir); !os.IsNotExist(err) {
		t.Fatal("disabled collector touched state")
	}
	cfg.Enabled = true
	lock, err := acquire(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := ProcessOnce(Options{Config: cfg}); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected exclusive lock, got %v", err)
	}
	lock.Close()
	release, err := Stop(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := ProcessOnce(Options{Config: cfg}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "collector.json")); !os.IsNotExist(err) {
		t.Fatal("stopped collector progressed")
	}
}

func TestMalformedLineDiagnosticOmitsPayload(t *testing.T) {
	cfg := collectorTestConfig(t)
	appendTest(t, cfg.NativeFiles[0], []byte("{\"password\":\"do-not-log-this\",invalid}\n"))
	if err := ProcessOnce(Options{Config: cfg}); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(cfg.LogFile)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte("do-not-log-this")) {
		t.Fatal("diagnostic leaked raw payload")
	}
	if !bytes.Contains(body, []byte("invalid Copilot native record")) {
		t.Fatal("missing diagnostic")
	}
}

func TestRepeatedSiblingScanPreservesEntrypoint(t *testing.T) {
	cfg := collectorTestConfig(t)
	cfg.NativeFiles = append(cfg.NativeFiles, filepath.Join(filepath.Dir(cfg.NativeFiles[0]), "vscode.jsonl"))
	appendTest(t, cfg.NativeFiles[0], nativeTestLine("cccccccccccccccc", "bbbbbbbbbbbbbbbb", "chat", "cli"))
	appendTest(t, cfg.NativeFiles[1], nativeTestLine("ffffffffffffffff", "eeeeeeeeeeeeeeee", "chat", "vscode"))
	s, err := loadStore(filepath.Join(cfg.StateDir, "collector.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ingest(s, cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	appendTest(t, cfg.NativeFiles[0], nativeTestLine("bbbbbbbbbbbbbbbb", "", "invoke_agent", "cli"))
	appendTest(t, cfg.NativeFiles[1], nativeTestLine("eeeeeeeeeeeeeeee", "", "invoke_agent", "vscode"))
	if _, err := ingest(s, cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"bbbbbbbbbbbbbbbb", "cccccccccccccccc"} {
		if s.Records["11111111111111111111111111111111/"+id].Record.Attributes["copilot.entrypoint"] != "cli" {
			t.Fatal("known sibling inode overwrote CLI source")
		}
	}
	for _, id := range []string{"eeeeeeeeeeeeeeee", "ffffffffffffffff"} {
		if s.Records["11111111111111111111111111111111/"+id].Record.Attributes["copilot.entrypoint"] != "vscode" {
			t.Fatal("known sibling inode overwrote VS Code source")
		}
	}
}
