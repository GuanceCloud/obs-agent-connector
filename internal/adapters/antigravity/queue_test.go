package antigravity

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func TestWorkerRotatesPendingJobs(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "single-turn", "antigravity")
	firstPath := filepath.Join(t.TempDir(), "late.jsonl")
	first := queueStop(t, h, "older-missing-first", firstPath, 1000)
	second := queueStop(t, h, "older-missing-second", filepath.Join(t.TempDir(), "missing.jsonl"), 1001)
	third := queueStop(t, h, "retained-valid", path, 1002)

	oldest := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i, id := range []string{first, second, third} {
		setQueueTime(t, h.store, id, oldest.Add(time.Duration(i)*time.Second))
	}
	options := RunOptions{PollEvery: 2 * time.Millisecond, MaxWait: 100 * time.Millisecond}
	run := func(session string) {
		t.Helper()
		id := queueStop(t, h, session, path, 1100)
		if err := runWorker(h.config, id, options); !errors.Is(err, errPending) {
			t.Fatalf("expected missing transcripts to time out as pending: %v", err)
		}
	}

	run("first-requested")
	assertTraceSessions(t, r.snapshot(), "first-requested")
	run("second-requested")
	assertTraceSessions(t, r.snapshot(), "first-requested", "second-requested", "retained-valid")
	for i, id := range []string{first, second} {
		queuePath, err := h.store.jobPath(id)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(queuePath)
		if err != nil || !info.ModTime().Equal(oldest.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("retry removed the pending job or changed its retention age: %v", err)
		}
	}

	// A late transcript is recoverable even after another queued turn passes it.
	writeSteps(t, firstPath, baseUser("Resume the delayed fixture."), basePlanner(1, "DONE", nil))
	run("third-requested")
	assertTraceSessions(t, r.snapshot(), "first-requested", "second-requested", "retained-valid", "third-requested", "older-missing-first")

	setQueueTime(t, h.store, second, time.Now().Add(-storeTTL-time.Hour))
	if err := runWorker(h.config, queueStop(t, h, "fourth-requested", path, 1200), options); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.job(second); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired job survived pruning: %v", err)
	}
}

func TestWorkerRecoversRetainedMetricsWhileAnotherJobFails(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	missing := queueStop(t, h, "missing-transcript", filepath.Join(t.TempDir(), "missing.jsonl"), 1000)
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
		t.Fatalf("expected the missing retained transcript to defer: %v", err)
	}
	wire := r.snapshot()
	assertTraceSessions(t, wire, "partial-upload", "new-requested")
	if len(wire) != 5 || wire[4].path != "/v1/metrics" || !bytes.Equal(wire[1].body, wire[4].body) {
		t.Fatal("retained retry did not send only the original metrics batch")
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

	other = queueStop(t, h, "after-unlock", requestedPath, 1000)
	if err := runWorker(h.config, other, options); !errors.Is(err, errPending) {
		t.Fatalf("expected the missing retained transcript to defer: %v", err)
	}
	assertTraceSessions(t, r.snapshot(), "while-locked", "after-unlock", session)

	writeSteps(t, firstPath, steps[:2]...)
	if err := runWorker(h.config, first, options); err != nil {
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
