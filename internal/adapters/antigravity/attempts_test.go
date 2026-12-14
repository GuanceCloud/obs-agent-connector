package antigravity

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/state"
)

func invokeWorker(t *testing.T, h harness, id string) {
	t.Helper()
	invokeWorkerWithClient(t, h, id, nil)
}

func invokeWorkerWithClient(t *testing.T, h harness, id string, client *http.Client) {
	t.Helper()
	var out bytes.Buffer
	status := RunCLIWithOptions([]string{"--config-root", h.config.root, "worker", id}, RunOptions{
		ConfigOptions: h.options, Output: &out, HTTPClient: client, PollEvery: time.Millisecond, MaxWait: 100 * time.Millisecond,
	})
	if status != 0 || out.Len() != 0 {
		t.Fatal("worker violated the fail-open contract")
	}
}

func TestDelayedWorkerFirstFailure(t *testing.T) {
	for _, recovered := range []bool{true, false} {
		name := "late owner exhausts retry"
		if recovered {
			name = "late owner recovers"
		}
		t.Run(name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			path := filepath.Join(t.TempDir(), "private-delayed.jsonl")
			a := queueStop(t, h, "delayed-session", path, 500)
			age := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
			setQueueTime(t, h.store, a, age)
			b := queueStop(t, h, "fast-session", useFixture(t, "single-turn", "antigravity"), 1000)
			invokeWorker(t, h, b)
			assertTraceSessions(t, r.snapshot(), "fast-session")
			file, err := h.store.jobPath(a)
			if err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(file); err != nil || !info.ModTime().Equal(age) {
				t.Error("first failure lost the job or reset queue age")
			}
			if recovered {
				writeSteps(t, path, twoTurnFixture()[:2]...)
			}
			invokeWorker(t, h, a)
			if _, err := h.store.job(a); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("late owner left completed or exhausted job queued")
			}
			if recovered {
				assertTraceSessions(t, r.snapshot(), "fast-session", "delayed-session")
			} else {
				writeSteps(t, path, twoTurnFixture()[:2]...)
				invokeWorker(t, h, a)
				assertTraceSessions(t, r.snapshot(), "fast-session")
			}
		})
	}
}

func TestDelayedWorkerRecoversStagedMetrics(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "single-turn", "antigravity")
	a := queueStop(t, h, "partial-a", path, 1000)
	b := queueStop(t, h, "fast-b", path, 1100)
	r.metricError.Store(true)
	invokeWorker(t, h, b)
	first := r.snapshot()
	assertTraceSessions(t, first, "fast-b", "partial-a")
	if len(first) != 4 || first[2].status != 200 || first[3].status != 503 {
		t.Fatal("missing partial upload")
	}
	key := digest("partial-a\x00turn:0")
	if job, err := h.store.job(a); err != nil || job.TurnID != "turn:0" {
		t.Error("B lost A's bound job after one attempt")
	}
	if staged, err := os.ReadFile(h.store.metricPath(key)); err != nil || !bytes.Equal(staged, first[3].body) {
		t.Error("B lost A's original metrics on first failure")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r.metricError.Store(false)
	invokeWorker(t, h, a)
	wire := r.snapshot()
	assertTraceSessions(t, wire, "fast-b", "partial-a")
	if len(wire) != 6 || wire[4].path != "/v1/metrics" || wire[4].status != 200 || !bytes.Equal(wire[4].body, first[3].body) || !bytes.Equal(wire[5].body, first[1].body) {
		t.Errorf("expected exact metrics for A then B, got %d requests", len(wire))
	}
	manager := state.Manager{Root: filepath.Join(h.store.root, "uploads")}
	if done, err := manager.Completed("partial-a", "turn:0"); err != nil || !done {
		t.Error("A incomplete after healthy retry")
	}
	if _, err := os.Stat(h.store.metricPath(key)); !errors.Is(err, os.ErrNotExist) || len(h.store.pendingJobs()) != 0 {
		t.Error("pending data remains after recovery")
	}
}

type workerTransport func(*http.Request) (*http.Response, error)

func (rt workerTransport) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }

func TestConcurrentWorkerReadsFreshAttemptState(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "single-turn", "antigravity")
	a := queueStop(t, h, "partial-a", path, 1000)
	b := queueStop(t, h, "fast-b", path, 1100)
	r.metricError.Store(true)
	// B has already snapshotted unattempted A when A starts. Hold B on
	// its own trace so A's worker cannot take over B's in-flight job.
	started, resume := make(chan struct{}), make(chan struct{})
	client := &http.Client{Transport: workerTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/traces") {
			close(started)
			<-resume
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	done := make(chan error, 1)
	go func() { done <- runWorker(h.config, b, RunOptions{SkipWait: true, HTTPClient: client}) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("worker ended early: %v", err)
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("worker did not reach receiver")
	}
	err := runWorker(h.config, a, RunOptions{SkipWait: true})
	close(resume)
	otherErr := <-done
	if !errors.Is(err, errUpload) || !errors.Is(err, errBusy) || !errors.Is(otherErr, errUpload) {
		t.Fatalf("unexpected attempts: %v, %v", err, otherErr)
	}
	if _, err := h.store.job(a); !errors.Is(err, os.ErrNotExist) {
		t.Error("stale snapshot hid A's failed retry")
	}
	if _, err := h.store.job(b); err != nil {
		t.Error("busy skip cost B a retry")
	}
	wire := r.snapshot()
	assertTraceSessions(t, wire, "partial-a", "fast-b")
	if len(wire) != 5 || !bytes.Equal(wire[1].body, wire[4].body) {
		t.Fatal("expected exactly one retry of A")
	}
}

func TestWorkerFailureDiagnostics(t *testing.T) {
	h := newHarness(t, "", map[string]any{"headers": map[string]string{"X-Token": "fixture-private-header"}})
	path := filepath.Join(t.TempDir(), "private-missing.jsonl")
	const session = "private-missing-session"
	id := queueStop(t, h, session, path, 500)
	invokeWorker(t, h, id)
	if _, err := h.store.job(id); err != nil {
		t.Fatal("first failure should retain job")
	}
	invokeWorker(t, h, id)
	if _, err := h.store.job(id); !errors.Is(err, os.ErrNotExist) {
		t.Error("second failure did not retire job")
	}
	hash := shortHash(session)
	assertDiagnosticLog(t, h.config.LogFile, []diagnosticLogEntry{
		{hooklog.HookInvoked, map[string]any{"event": stop, "session_id_hash": hash}},
		{"job retry pending", map[string]any{"session_id_hash": hash, "outcome": "pending_transcript"}},
		{"job discarded", map[string]any{"session_id_hash": hash, "outcome": "pending_transcript"}},
	}, session, path, id, "fixture-private-header", h.home, "no such file")
}

func TestWorkerMixedDiagnostics(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "single-turn", "antigravity")
	const partial = "private-partial-session"
	id := queueStop(t, h, partial, path, 1000)
	r.metricError.Store(true)
	invokeWorker(t, h, id)
	if err := os.Remove(h.store.metricPath(digest(partial + "\x00turn:0"))); err != nil {
		t.Fatal(err)
	}
	const busy = "private-busy-session"
	locked := queueStop(t, h, busy, path, 1100)
	unlock, err := h.store.workLock(digest(busy), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	waiting := h.hook(t, path, stop, 1100, map[string]any{"fullyIdle": false, "terminationReason": "NO_TOOL_CALL"})
	setQueueTime(t, h.store, locked, time.Now().Add(-time.Hour))
	if err := os.Remove(h.config.LogFile); err != nil {
		t.Fatal(err)
	}
	invokeWorker(t, h, waiting)
	if _, err := h.store.job(id); !errors.Is(err, os.ErrNotExist) {
		t.Error("snapshot failure did not exhaust retry")
	}
	if len(h.store.pendingJobs()) != 2 || len(r.snapshot()) != 2 {
		t.Error("skips changed queue or uploaded")
	}
	assertDiagnosticLog(t, h.config.LogFile, []diagnosticLogEntry{
		{"job skipped", map[string]any{"session_id_hash": shortHash(fixtureSession), "outcome": "waiting_for_idle"}},
		{"job skipped", map[string]any{"session_id_hash": shortHash(busy), "outcome": "busy"}},
		{"job discarded", map[string]any{"session_id_hash": shortHash(partial), "turn_id_hash": shortHash("turn:0"), "outcome": "metrics_snapshot_unavailable"}},
	}, fixtureSession, busy, partial, "turn:0", id, path, h.home, "fixture-receiver-private-body", "worker deferred")
}

func TestLegacyFailureEvidence(t *testing.T) {
	for _, oldFailure := range []bool{false, true} {
		name := "no evidence"
		if oldFailure {
			name = "legacy last attempt"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, "", nil)
			id := queueStop(t, h, "legacy-session", filepath.Join(t.TempDir(), "missing.jsonl"), 500)
			file, err := h.store.jobPath(id)
			if err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil || string(fields["failures"]) != "0" {
				t.Fatal("new record lacks explicit zero failures")
			}
			delete(fields, "failures")
			if oldFailure {
				fields["last_attempt"] = json.RawMessage("1")
			}
			writeJSONFixture(t, file, fields)
			setQueueTime(t, h.store, id, time.Now().Add(-36*time.Hour))
			invokeWorker(t, h, id)
			if !oldFailure {
				got, err := os.ReadFile(file)
				if err != nil || !bytes.Contains(got, []byte(`"failures":1`)) {
					t.Fatal("age counted as prior failure")
				}
				invokeWorker(t, h, id)
			}
			if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
				t.Error("failed retry survived")
			}
		})
	}
}

func TestWorkerCleanupDiagnostics(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "single-turn", "antigravity")
	id := h.stop(t, path, 1100, "NO_TOOL_CALL")
	r.metricError.Store(true)
	invokeWorker(t, h, id)
	file, err := h.store.jobPath(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(h.config.LogFile); err != nil {
		t.Fatal(err)
	}
	// Simulate a filesystem failure while the retry is in flight. A directory
	// at the job path cannot be overwritten or removed as a queue record.
	client := &http.Client{Transport: workerTransport(func(req *http.Request) (*http.Response, error) {
		if err := os.Remove(file); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(file, 0o700); err != nil {
			t.Error(err)
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	invokeWorkerWithClient(t, h, id, client)
	if info, err := os.Stat(file); err != nil || !info.IsDir() {
		t.Fatal("test obstruction was removed")
	}
	session, turn := shortHash(fixtureSession), shortHash("turn:0")
	assertDiagnosticLog(t, h.config.LogFile, []diagnosticLogEntry{
		{"signal upload failed", map[string]any{"session_id_hash": session, "turn_id_hash": turn, "signal": "metrics", "status": 503}},
		{"job state save failed", map[string]any{"session_id_hash": session, "turn_id_hash": turn, "outcome": "unavailable"}},
		{"job exhausted", map[string]any{"session_id_hash": session, "turn_id_hash": turn, "outcome": "upload_failed"}},
		{"job cleanup failed", map[string]any{"session_id_hash": session, "turn_id_hash": turn, "outcome": "unavailable"}},
	}, file, id, fixtureSession, path, "turn:0", "fixture-receiver-private-body", "job discarded")
}

func TestExhaustedRestartOnlyCleansUp(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	id := h.stop(t, useFixture(t, "single-turn", "antigravity-cli"), 1000, "NO_TOOL_CALL")
	job, err := h.store.job(id)
	if err != nil {
		t.Fatal(err)
	}
	// Interrupted after durably recording the second failure.
	job.Failures = maxJobFailures
	if err := h.store.saveJob(id, job); err != nil {
		t.Fatal(err)
	}
	invokeWorker(t, h, id)
	if _, err := h.store.job(id); !errors.Is(err, os.ErrNotExist) || len(r.snapshot()) != 0 {
		t.Fatal("exhausted job was retried or left queued")
	}
	assertDiagnosticLog(t, h.config.LogFile, []diagnosticLogEntry{
		{hooklog.HookInvoked, map[string]any{"event": stop, "session_id_hash": shortHash(fixtureSession), "surface": "cli"}},
		{"job discarded", map[string]any{"session_id_hash": shortHash(fixtureSession), "outcome": "cleanup_only"}},
	}, fixtureSession, id)
}
