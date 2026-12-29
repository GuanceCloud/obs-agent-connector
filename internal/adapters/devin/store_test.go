package devin

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

func TestSilentPermissionRequest(t *testing.T) {
	if os.Getenv("TEST_DEVIN_PERMISSION") == "1" {
		os.Exit(RunCLI([]string{permission}))
	}
	cfg := sandbox(t, `{"enabled":true}`)
	for _, body := range []string{`{"hook_event_name":"PermissionRequest","session_id":"s","prompt_id":"p","tool_name":"exec","tool_input":{"token":"test-marker"}}`, "invalid"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSilentPermissionRequest$")
		cmd.Env = append(os.Environ(), "TEST_DEVIN_PERMISSION=1")
		cmd.Stdin = strings.NewReader(body)
		if out, err := cmd.Output(); err != nil || len(out) != 0 {
			t.Fatalf("stdout=%q err=%v", out, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(cfg.StateDir, "devin.db"))
	if err != nil || bytes.Contains(data, []byte("test-marker")) || bytes.Contains(data, []byte("decision")) {
		t.Fatal("unsafe journal", err)
	}
}

func TestQueueRecoveryAndClaims(t *testing.T) {
	r := newReceiver(t)
	cfg := sandbox(t, fmt.Sprintf(`{"endpoint":%q,"tracePath":"v1/write/otel-llm"}`, r.URL))
	c := cfg.collector()
	j := sample()
	a := input{Session: "s", PromptID: "a"}
	b := input{Session: "s", PromptID: "b"}
	if ready, err := record(cfg, c, a, j.Events[0]); err != nil || ready {
		t.Fatal(err)
	}
	if ready, err := record(cfg, c, b, j.Events[0]); err != nil || !ready {
		t.Fatal("next submission failed to wake A")
	}
	if _, err := record(cfg, c, b, j.Events[1]); err != nil {
		t.Fatal(err)
	}
	db, err := openQueue(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key := digest("s\x00b")
	// B can run first even if A never completes. Competing workers cannot
	// acquire it, and new evidence before snapshot invalidates the old claim.
	first, err := claim(db, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := claim(db, key); err == nil {
		t.Fatal("double acquisition")
	}
	if _, err := record(cfg, c, b, j.Events[1]); err != nil {
		t.Fatal(err)
	}
	first.attempt(db, cfg, c, 0)
	if len(r.snapshot()) != 0 {
		t.Fatal("stale claim uploaded")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			other, err := openQueue(cfg)
			if err != nil {
				t.Error(err)
				return
			}
			defer other.Close()
			w, err := claim(other, key)
			if err == nil {
				w.attempt(other, cfg, c, 0)
			}
		}()
	}
	wg.Wait()
	if _, err := record(cfg, c, b, j.Events[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := claim(db, key); err == nil {
		t.Fatal("duplicate Stop reopened B")
	}
	w, err := claim(db, digest("s\x00a"))
	if err != nil {
		t.Fatal(err)
	}
	w.attempt(db, cfg, c, 0)
	var attempts, done int
	if err := db.QueryRow("SELECT attempts,done FROM turns WHERE key=?", w.key).Scan(&attempts, &done); err != nil || attempts != 0 || done != 0 {
		t.Fatal(err, attempts, done)
	}
	got := r.snapshot()
	if len(got) != 2 || got[0].path != "/v1/write/otel-llm" || got[1].path != "/v1/write/otel-metrics" {
		t.Fatal("unexpected request count or path", len(got))
	}
	tr := traceRequest(t, got[0])
	mr := metricRequest(t, got[1])
	if len(tr.ResourceSpans[0].ScopeSpans[0].Spans) != 2 || len(mr.ResourceMetrics[0].ScopeMetrics[0].Metrics) != 1 {
		t.Fatal("fabricated model or token")
	}
	if !bytes.Equal(got[0].body, proto.EncodeExportTraceServiceRequest(tr)) || !bytes.Equal(got[1].body, proto.EncodeExportMetricsServiceRequest(mr)) {
		t.Fatal("protobuf roundtrip")
	}
}

func TestConcurrentSessionsAndAging(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	c := cfg.collector()
	sibling := filepath.Join(cfg.StateDir, "uploads", digest("s\x00p"))
	if err := os.MkdirAll(sibling, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(sibling, "completed.json")
	if err := os.WriteFile(marker, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := openQueue(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	j := sample()
	var wg sync.WaitGroup
	for _, session := range []string{"s1", "s2"} {
		for _, e := range j.Events {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := record(cfg, c, input{Session: session, PromptID: "p"}, e); err != nil {
					t.Error(err)
				}
			}()
		}
	}
	wg.Wait()
	for _, session := range []string{"s1", "s2"} {
		w, err := claim(db, digest(session+"\x00p"))
		if err != nil || len(w.j.Events) != 2 || w.j.Session != session {
			t.Fatal("lost events", err)
		}
	}
	if _, err := db.Exec("UPDATE turns SET updated=?,lease=0", time.Now().Add(-26*time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err := record(cfg, c, input{Session: "s1"}, event{Name: end}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM turns").Scan(&n); err != nil || n != 0 {
		t.Fatal(err, n)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "untouched" {
		t.Fatal(err)
	}
}

func TestRetryAfterTimeoutDoesNotLogHeaders(t *testing.T) {
	var slow atomic.Bool
	slow.Store(true)
	var traces, metrics atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Token") != "test-token" {
			t.Error("missing token")
		}
		user, key, ok := r.BasicAuth()
		if !ok || user != "test-user" || key != "test-secret" {
			t.Error("basic auth fallback")
		}
		switch r.URL.Path {
		case "/custom/t":
			traces.Add(1)
		case "/custom/m":
			metrics.Add(1)
		default:
			t.Error("wrong path")
		}
		if slow.Load() {
			time.Sleep(160 * time.Millisecond)
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	cfg := sandbox(t, fmt.Sprintf(`{"otel_traces_url":"%s/custom/t","otel_metrics_url":"%s/custom/m","headers":{"X-Token":"test-token"},"publicKey":"test-user","secretKey":"test-secret","timeoutMs":60}`, srv.URL, srv.URL))
	c := cfg.collector()
	j := sample()
	for _, e := range j.Events {
		if _, err := record(cfg, c, input{Session: j.Session, PromptID: j.Prompt}, e); err != nil {
			t.Fatal(err)
		}
	}
	db, err := openQueue(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for range 2 {
		w, err := claim(db, digest("s\x00p"))
		if err != nil {
			t.Fatal(err)
		}
		w.attempt(db, cfg, c, 0)
		slow.Store(false)
	}
	if traces.Load() != 2 || metrics.Load() != 1 {
		t.Fatal(traces.Load(), metrics.Load())
	}
	b, err := os.ReadFile(cfg.LogFile)
	if err != nil || bytes.Contains(b, []byte("test-")) || bytes.Contains(b, []byte(srv.URL)) {
		t.Fatal("unsafe logging")
	}
}

func TestSymlinkStateDeniedAndLogFailure(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	if err := os.Mkdir(cfg.LogFile, 0700); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.Symlink(other, cfg.StateDir); err != nil {
		t.Skip("no symlink access")
	}
	if run([]string{submit}, strings.NewReader(`{"hook_event_name":"UserPromptSubmit","prompt_id":"p","session_id":"s","prompt":"hello"}`)) != 0 {
		t.Fatal("hook failed closed")
	}
	if entries, err := os.ReadDir(other); err != nil || len(entries) > 0 {
		t.Fatal("foreign state write")
	}
}
