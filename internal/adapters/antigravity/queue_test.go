package antigravity

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/state"
)

func queueStop(t *testing.T, h harness, session, transcript string, ms int) string {
	t.Helper()
	return h.hook(t, transcript, stop, ms, map[string]any{
		"conversationId": session, "terminationReason": "NO_TOOL_CALL", "fullyIdle": true,
	})
}

// Give this job a real initial timeout in isolation, without another
// pending job being attempted by the same worker.
func failMissingJob(t *testing.T, h harness, id string) {
	t.Helper()
	opts := RunOptions{PollEvery: time.Millisecond, MaxWait: 25 * time.Millisecond}
	if err := processJob(h.store, h.config, id, opts); !errors.Is(err, errPending) {
		t.Fatalf("expected first timeout: %v", err)
	}
	if job, err := h.store.job(id); err != nil || job.Failures != 1 {
		t.Fatal("first failure did not persist a retry")
	}
}

func TestWorkerDiscardsFailedRetainedJobs(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "single-turn", "antigravity")
	firstPath := filepath.Join(t.TempDir(), "late.jsonl")
	first := queueStop(t, h, "older-missing-first", firstPath, 1000)
	second := queueStop(t, h, "older-missing-second", filepath.Join(t.TempDir(), "missing.jsonl"), 1001)
	failMissingJob(t, h, first)
	failMissingJob(t, h, second)
	third := queueStop(t, h, "retained-valid", path, 1002)

	oldest := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i, id := range []string{first, second, third} {
		setQueueTime(t, h.store, id, oldest.Add(time.Duration(i)*time.Second))
	}
	options := RunOptions{PollEvery: 2 * time.Millisecond, MaxWait: 100 * time.Millisecond}
	run := func(session string) error {
		return runWorker(h.config, queueStop(t, h, session, path, 1100), options)
	}
	if err := run("first-requested"); !errors.Is(err, errPending) {
		t.Fatalf("expected missing transcript timeouts: %v", err)
	}
	assertTraceSessions(t, r.snapshot(), "first-requested")
	for _, id := range []string{first, second} {
		if _, err := h.store.job(id); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("failed retained job survived its retry: %v", err)
		}
	}
	for _, session := range []string{"older-missing-first", "older-missing-second"} {
		if _, err := os.Stat(h.store.journalPath(session)); !errors.Is(err, os.ErrNotExist) {
			t.Error("exclusive pending record survived retry")
		}
	}
	if _, err := h.store.job(third); err != nil {
		t.Fatalf("third job consumed too early: %v", err)
	}
	if err := run("second-requested"); err != nil {
		t.Errorf("second worker: %v", err)
	}
	assertTraceSessions(t, r.snapshot(), "first-requested", "second-requested", "retained-valid")
	writeSteps(t, firstPath, baseUser("Resume the delayed fixture."), basePlanner(1, "DONE", nil))
	if err := run("third-requested"); err != nil {
		t.Errorf("third worker: %v", err)
	}
	assertTraceSessions(t, r.snapshot(), "first-requested", "second-requested", "retained-valid", "third-requested")
	if err := runWorker(h.config, queueStop(t, h, "older-missing-first", firstPath, 1200), options); err != nil {
		t.Fatal(err)
	}
	assertTraceSessions(t, r.snapshot(), "first-requested", "second-requested", "retained-valid", "third-requested", "older-missing-first")
}

func TestRequestedTimeoutCanRecoverOnLaterWorker(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	late := filepath.Join(t.TempDir(), "delayed.jsonl")
	id := queueStop(t, h, "delayed", late, 500)
	opts := RunOptions{PollEvery: time.Millisecond, MaxWait: 100 * time.Millisecond}
	if err := runWorker(h.config, id, opts); !errors.Is(err, errPending) {
		t.Fatalf("expected initial timeout: %v", err)
	}
	if _, err := h.store.job(id); err != nil {
		t.Fatal(err)
	}
	writeSteps(t, late, twoTurnFixture()[:2]...)
	next := queueStop(t, h, "next", late, 600)
	if err := runWorker(h.config, next, opts); err != nil {
		t.Fatal(err)
	}
	assertTraceSessions(t, r.snapshot(), "next", "delayed")
}

func TestBusyClaimAndNonIdleWaitDoNotConsumeAttempts(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "single-turn", "antigravity")
	manager := state.Manager{Root: filepath.Join(h.store.root, "uploads")}
	claim, err := manager.Claim("busy", "turn:0", "active")
	if err != nil || claim == nil {
		t.Fatal("could not create busy claim")
	}
	busy := queueStop(t, h, "busy", path, 1000)
	waiting := h.hook(t, path, stop, 1000, map[string]any{"fullyIdle": false, "terminationReason": "NO_TOOL_CALL"})
	valid := queueStop(t, h, "valid", path, 1000)
	last := queueStop(t, h, "last", path, 1000)
	for i, id := range []string{busy, waiting, valid, last} {
		setQueueTime(t, h.store, id, time.Now().Add(time.Duration(i-10)*time.Minute))
	}
	opts := RunOptions{SkipWait: true}
	if err := runWorker(h.config, queueStop(t, h, "requested", path, 1000), opts); !errors.Is(err, errBusy) || !errors.Is(err, errPending) {
		t.Fatalf("expected both skips, got %v", err)
	}
	assertTraceSessions(t, r.snapshot(), "requested", "valid", "last")
	if len(h.store.pendingJobs()) != 2 || claim.SignalWasUploaded("traces") {
		t.Fatal("busy or non-idle job consumed")
	}
	for _, id := range []string{busy, waiting} {
		if job, err := h.store.job(id); err != nil || job.Failures != 0 {
			t.Fatal("waiting or busy job recorded a failure")
		}
	}
	if err := claim.Release(); err != nil {
		t.Fatal(err)
	}
	if err := runWorker(h.config, h.stop(t, path, 1100, "NO_TOOL_CALL"), opts); err != nil {
		t.Fatal(err)
	}
	assertTraceSessions(t, r.snapshot(), "requested", "valid", "last", fixtureSession, "busy")
	if len(h.store.pendingJobs()) != 0 {
		t.Fatal("skipped jobs did not finish")
	}
}

func TestExhaustionPreservesOtherPendingData(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := filepath.Join(t.TempDir(), "turns.jsonl")
	writeSteps(t, path, twoTurnFixture()...)
	opts := RunOptions{SkipWait: true}
	r.metricError.Store(true)
	first := h.stop(t, path, 500, "NO_TOOL_CALL")
	duplicate := h.stop(t, path, 550, "NO_TOOL_CALL")
	second := h.stop(t, path, 1500, "NO_TOOL_CALL")
	for _, id := range []string{first, duplicate, second} {
		if err := processJob(h.store, h.config, id, opts); !errors.Is(err, errUpload) {
			t.Fatalf("stage: %v", err)
		}
	}
	journal := h.store.journalPath(fixtureSession)
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// Use the other retained slot for a missing job so the duplicate and
	// independent turn both stay in the queue during cleanup.
	missing := queueStop(t, h, "missing", path, 500)
	failMissingJob(t, h, missing)
	setQueueTime(t, h.store, missing, time.Now().Add(-2*time.Hour))
	setQueueTime(t, h.store, first, time.Now().Add(-time.Hour))
	if err := runWorker(h.config, "event-"+strings.Repeat("0", 32)+".json", opts); !errors.Is(err, errUpload) {
		t.Fatalf("retry: %v", err)
	}
	if _, err := h.store.job(first); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("exhausted job left behind")
	}
	if got, err := os.ReadFile(journal); err != nil || !bytes.Equal(got, before) {
		t.Fatal("shared journal changed")
	}
	r.metricError.Store(false)
	if err := runWorker(h.config, duplicate, opts); err != nil {
		t.Fatal(err)
	}
	wire := r.snapshot()
	if len(wire) != 8 || !bytes.Equal(wire[1].body, wire[6].body) || !bytes.Equal(wire[4].body, wire[7].body) {
		t.Fatalf("lost a shared or independent snapshot, got %d requests", len(wire))
	}
	assertTraceSessions(t, wire, fixtureSession, fixtureSession)
}

func TestWaitingTurnDoesNotKeepExhaustedSnapshot(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := filepath.Join(t.TempDir(), "turns.jsonl")
	writeSteps(t, path, twoTurnFixture()...)
	opts := RunOptions{SkipWait: true}
	r.metricError.Store(true)
	id := h.stop(t, path, 500, "NO_TOOL_CALL")
	if err := runWorker(h.config, id, opts); !errors.Is(err, errUpload) {
		t.Fatal(err)
	}
	waiting := h.hook(t, path, stop, 1500, map[string]any{"fullyIdle": false, "terminationReason": "NO_TOOL_CALL"})
	if err := runWorker(h.config, waiting, opts); !errors.Is(err, errUpload) || !errors.Is(err, errPending) {
		t.Fatalf("expected one failure and one wait: %v", err)
	}
	if _, err := os.Stat(h.store.metricPath(digest(fixtureSession + "\x00turn:0"))); !errors.Is(err, os.ErrNotExist) {
		t.Error("unrelated unbound turn kept orphan metrics")
	}
	if _, err := h.store.job(waiting); err != nil {
		t.Fatal("waiting job lost")
	}
	if _, err := os.Stat(h.store.journalPath(fixtureSession)); err != nil {
		t.Fatal("shared journal lost")
	}
}

func TestConcurrentExhaustedMetricsRetry(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "single-turn", "antigravity")
	id := h.stop(t, path, 1000, "NO_TOOL_CALL")
	opts := RunOptions{SkipWait: true}
	r.metricError.Store(true)
	if err := runWorker(h.config, id, opts); !errors.Is(err, errUpload) {
		t.Fatal(err)
	}
	key := digest(fixtureSession + "\x00turn:0")
	marker := filepath.Join(h.store.root, "uploads", key, "traces.json")
	accepted, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for range 6 {
		group.Add(1)
		go func() {
			defer group.Done()
			// A requested entry may already have been processed by another worker.
			err := runWorker(h.config, "event-"+strings.Repeat("0", 32)+".json", opts)
			if err != nil && !errors.Is(err, errBusy) && !errors.Is(err, errUpload) {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	if _, err := h.store.job(id); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("exhausted metrics job still queued: %v", err)
	}
	for _, file := range []string{h.store.metricPath(key), filepath.Join(filepath.Dir(marker), "claim.json"), filepath.Join(filepath.Dir(marker), "completed.json")} {
		if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected pending or completed file %s", filepath.Base(file))
		}
	}
	if got, err := os.ReadFile(marker); err != nil || !bytes.Equal(accepted, got) {
		t.Fatal("lost accepted Trace checkpoint")
	}
	wire := r.snapshot()
	if len(wire) != 3 || wire[2].path != "/v1/metrics" || !bytes.Equal(wire[1].body, wire[2].body) {
		t.Fatalf("expected exactly one identical Metrics retry, got %d total requests", len(wire))
	}
	r.metricError.Store(false)
	writeSteps(t, path, baseUser("Changed fixture."), basePlanner(1, "DONE", nil))
	if err := runWorker(h.config, h.stop(t, path, 1100, "NO_TOOL_CALL"), opts); !errors.Is(err, errMetricSnapshot) || len(r.snapshot()) != 3 {
		t.Fatalf("accepted Trace replayed or batch reconstructed: %v", err)
	}
}

func TestWorkerRecoversRetainedMetricsWhileAnotherJobFails(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	missing := queueStop(t, h, "missing-transcript", filepath.Join(t.TempDir(), "missing.jsonl"), 1000)
	failMissingJob(t, h, missing)
	setQueueTime(t, h.store, missing, time.Now().Add(-time.Hour))
	path := useFixture(t, "single-turn", "antigravity")
	partial := queueStop(t, h, "partial-upload", path, 1000)
	r.metricError.Store(true)
	if err := processJob(h.store, h.config, partial, RunOptions{SkipWait: true}); !errors.Is(err, errUpload) {
		t.Fatalf("expected trace success and metrics failure: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r.metricError.Store(false)

	requested := queueStop(t, h, "new-requested", useFixture(t, "single-turn", "antigravity"), 1000)
	options := RunOptions{PollEvery: 2 * time.Millisecond, MaxWait: 100 * time.Millisecond}
	if err := runWorker(h.config, requested, options); !errors.Is(err, errPending) {
		t.Fatalf("expected the missing retained transcript to time out: %v", err)
	}
	wire := r.snapshot()
	assertTraceSessions(t, wire, "partial-upload", "new-requested")
	if len(wire) != 5 || wire[4].path != "/v1/metrics" || !bytes.Equal(wire[1].body, wire[4].body) {
		t.Fatal("retained retry did not send only the original metrics batch")
	}
	if _, err := os.Stat(h.store.metricPath(digest("partial-upload\x00turn:0"))); !errors.Is(err, os.ErrNotExist) {
		t.Error("orphan metrics snapshot")
	}
	if _, err := h.store.job(missing); !errors.Is(err, os.ErrNotExist) {
		t.Error("missing retained job survived retry")
	}
	if _, err := h.store.job(partial); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("metrics recovery did not finish the retained job: %v", err)
	}
}

func TestWorkerExportsLaterTurnWhileNonIdleTurnPending(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := filepath.Join(t.TempDir(), "conversation.jsonl")
	steps := twoTurnFixture()
	writeSteps(t, path, steps[:2]...)
	first := h.hook(t, path, stop, 500, map[string]any{"terminationReason": "NO_TOOL_CALL", "fullyIdle": false})
	options := RunOptions{SkipWait: true}
	if err := runWorker(h.config, first, options); !errors.Is(err, errPending) || len(r.snapshot()) != 0 {
		t.Fatalf("expected the first turn to defer without exporting: %v", err)
	}

	writeSteps(t, path, steps...)
	second := h.stop(t, path, 1500, "NO_TOOL_CALL")
	if err := runWorker(h.config, second, options); !errors.Is(err, errPending) {
		t.Fatalf("expected the first turn to remain pending after the second turn was attempted: %v", err)
	}
	wire := r.snapshot()
	if len(wire) != 2 {
		t.Fatalf("expected exactly one trace and one metrics batch from the second turn, got %d requests", len(wire))
	}
	spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
	root := spanNamed(t, spans, "invoke_agent")
	if stringAttr(root.Attributes, "input_preview") != "Second request." ||
		stringAttr(root.Attributes, "output_preview") != "Second answer." {
		t.Fatal("the non-idle Stop affected the independent second turn")
	}
	assertSingleTurnMetrics(t, metricRequest(t, wire[1]).ResourceMetrics[0].ScopeMetrics[0].Metrics, root, spanNamed(t, spans, "llm"))
	if _, err := h.store.job(first); err != nil {
		t.Fatalf("the first job was not retained: %v", err)
	}
	manager := state.Manager{Root: filepath.Join(h.store.root, "uploads")}
	for turnID, want := range map[string]bool{"turn:0": false, "turn:2": true} {
		if completed, err := manager.Completed(fixtureSession, turnID); err != nil || completed != want {
			t.Fatalf("%s completion: got %v, want %v, error %v", turnID, completed, want, err)
		}
	}
}

func TestWorkerRetriesRetainedTurnsInSameSessionAfterLockRelease(t *testing.T) {
	const session = "retained-session"
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	firstPath := filepath.Join(t.TempDir(), "late.jsonl")
	first := queueStop(t, h, session, firstPath, 500)
	failMissingJob(t, h, first)
	secondPath := filepath.Join(t.TempDir(), "later.jsonl")
	steps := twoTurnFixture()
	writeSteps(t, secondPath, steps...)
	queueStop(t, h, session, secondPath, 1500)
	setQueueTime(t, h.store, first, time.Now().Add(-time.Hour))

	requestedPath := useFixture(t, "single-turn", "antigravity")
	options := RunOptions{PollEvery: 2 * time.Millisecond, MaxWait: 100 * time.Millisecond}
	unlock, err := h.store.workLock(digest(session), 0)
	if err != nil {
		t.Fatal(err)
	}
	other := queueStop(t, h, "while-locked", requestedPath, 1000)
	err = runWorker(h.config, other, options)
	unlock()
	if !errors.Is(err, errBusy) {
		t.Fatalf("expected the locked retained conversation to defer: %v", err)
	}
	assertTraceSessions(t, r.snapshot(), "while-locked")
	if job, err := h.store.job(first); err != nil || job.Failures != 1 {
		t.Fatal("busy conversation consumed a pending retry")
	}

	other = queueStop(t, h, "after-unlock", requestedPath, 1000)
	if err := runWorker(h.config, other, options); !errors.Is(err, errPending) {
		t.Fatalf("expected the missing retained transcript to time out: %v", err)
	}
	assertTraceSessions(t, r.snapshot(), "while-locked", "after-unlock", session)

	writeSteps(t, firstPath, steps[:2]...)
	if err := runWorker(h.config, first, options); err != nil {
		t.Fatal(err)
	}
	assertTraceSessions(t, r.snapshot(), "while-locked", "after-unlock", session)
	if err := runWorker(h.config, queueStop(t, h, session, firstPath, 500), options); err != nil {
		t.Fatal(err)
	}
	wire := r.snapshot()
	assertTraceSessions(t, wire, "while-locked", "after-unlock", session, session)
	for i, want := range []string{"Second request.", "First request."} {
		spans := traceRequest(t, wire[4+i*2]).ResourceSpans[0].ScopeSpans[0].Spans
		if got := stringAttr(spanNamed(t, spans, "invoke_agent").Attributes, "input_preview"); got != want {
			t.Fatalf("expected independent turn %q, got %q", want, got)
		}
	}
}

func twoTurnFixture() []map[string]any {
	second := baseUser("Second request.")
	second["step_index"] = 2
	second["created_at"] = fixtureTime.Add(time.Second).Format(time.RFC3339Nano)
	return []map[string]any{
		baseUser("First request."), basePlanner(1, "DONE", map[string]any{"content": "First answer."}),
		second, basePlanner(3, "DONE", map[string]any{
			"created_at": fixtureTime.Add(1200 * time.Millisecond).Format(time.RFC3339Nano),
			"content":    "Second answer.", "input_tokens": 200, "output_tokens": 13,
		}),
	}
}

func setQueueTime(t *testing.T, s localStore, id string, at time.Time) {
	t.Helper()
	path, err := s.jobPath(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func assertTraceSessions(t *testing.T, wire []capturedRequest, want ...string) {
	t.Helper()
	var sessions []string
	for _, request := range wire {
		if strings.HasSuffix(request.path, "/traces") {
			spans := traceRequest(t, request).ResourceSpans[0].ScopeSpans[0].Spans
			sessions = append(sessions, stringAttr(spanNamed(t, spans, "invoke_agent").Attributes, "session_id"))
		}
	}
	if strings.Join(sessions, ",") != strings.Join(want, ",") {
		t.Fatalf("trace sessions %v, want %v", sessions, want)
	}
}
