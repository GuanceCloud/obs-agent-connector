package antigravity

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/state"
)

type capturedRequest struct {
	path   string
	body   []byte
	status int
}

type receiver struct {
	URL         string
	mu          sync.Mutex
	requests    []capturedRequest
	metricError atomic.Bool
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Error("expected OTLP HTTP Protobuf POST")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var reader io.Reader = req.Body
		if req.Header.Get("Content-Encoding") == "gzip" {
			compressed, err := gzip.NewReader(req.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer compressed.Close()
			reader = compressed
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		status := http.StatusOK
		if strings.HasSuffix(req.URL.Path, "metrics") && r.metricError.Load() {
			status = http.StatusServiceUnavailable
		}
		r.mu.Lock()
		r.requests = append(r.requests, capturedRequest{path: req.URL.Path, body: body, status: status})
		r.mu.Unlock()
		w.WriteHeader(status)
		if status >= 400 {
			_, _ = io.WriteString(w, "Authorization: Bearer "+"fixture-receiver-private-body")
		}
	}))
	t.Cleanup(server.Close)
	r.URL = server.URL
	return r
}

func (r *receiver) snapshot() []capturedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]capturedRequest(nil), r.requests...)
}

func traceRequest(t *testing.T, request capturedRequest) otlp.ExportTraceServiceRequest {
	t.Helper()
	traces, err := proto.DecodeExportTraceServiceRequest(request.body)
	if err != nil || len(traces.ResourceSpans) != 1 || len(traces.ResourceSpans[0].ScopeSpans) != 1 {
		t.Fatalf("invalid Protobuf trace request: %v", err)
	}
	return traces
}

func metricRequest(t *testing.T, request capturedRequest) otlp.ExportMetricsServiceRequest {
	t.Helper()
	metrics, err := proto.DecodeExportMetricsServiceRequest(request.body)
	if err != nil || len(metrics.ResourceMetrics) != 1 || len(metrics.ResourceMetrics[0].ScopeMetrics) != 1 {
		t.Fatalf("invalid Protobuf metrics request: %v", err)
	}
	return metrics
}

func spanNamed(t *testing.T, spans []otlp.Span, name string) otlp.Span {
	t.Helper()
	for _, span := range spans {
		if span.Name == name {
			return span
		}
	}
	t.Fatalf("missing span %s", name)
	return otlp.Span{}
}

func attribute(attrs []otlp.KeyValue, key string) otlp.AnyValue {
	for _, pair := range attrs {
		if pair.Key == key {
			return pair.Value
		}
	}
	return otlp.AnyValue{}
}

func stringAttr(attrs []otlp.KeyValue, key string) string {
	if v := attribute(attrs, key).StringValue; v != nil {
		return *v
	}
	return ""
}

func intAttr(attrs []otlp.KeyValue, key string) int64 {
	if v := attribute(attrs, key).IntValue; v != nil {
		return *v
	}
	return -1
}

func assertContained(t *testing.T, child, parent otlp.Span) {
	t.Helper()
	if !bytes.Equal(child.TraceID, parent.TraceID) || !bytes.Equal(child.ParentSpanID, parent.SpanID) ||
		child.StartTimeUnixNano < parent.StartTimeUnixNano || child.EndTimeUnixNano > parent.EndTimeUnixNano ||
		child.EndTimeUnixNano <= child.StartTimeUnixNano {
		t.Fatalf("invalid hierarchy or timing for %s under %s", child.Name, parent.Name)
	}
}

func assertNoUsage(t *testing.T, span otlp.Span) {
	t.Helper()
	for _, attr := range span.Attributes {
		if strings.HasPrefix(attr.Key, "gen_ai.usage.") || strings.HasPrefix(attr.Key, "gtrace.usage") {
			t.Errorf("%s carries %s", span.Name, attr.Key)
		}
	}
}

func TestDetachedSingleTurnProtobufRoundTrip(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, map[string]any{"tracePath": "v1/write/otel-llm"})
	path := useFixture(t, "single-turn", "antigravity-cli")
	h.hook(t, path, preInvocation, 100, map[string]any{"initialNumSteps": 1, "lastUserInput": "What is two plus two?"})
	h.hook(t, path, postInvocation, 400, nil)
	request := strings.NewReader(string(marshalFixture(t, requestFixture(path, stop, map[string]any{"terminationReason": "NO_TOOL_CALL"}))))
	var output bytes.Buffer
	if status := RunCLIWithOptions([]string{"--config-root", h.options.ConfigRoot, stop}, RunOptions{
		Input: request, Output: &output, Now: func() time.Time { return fixtureTime.Add(time.Second) },
	}); status != 0 || output.String() != "{}" {
		t.Fatalf("status=%d stdout=%q", status, output.String())
	}

	manager := state.Manager{Root: filepath.Join(h.config.StateDir, "uploads")}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		done, err := manager.Completed(fixtureSession, "turn:0")
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	done, err := manager.Completed(fixtureSession, "turn:0")
	if err != nil || !done {
		t.Fatalf("detached worker did not checkpoint both signals: %v", err)
	}

	wires := r.snapshot()
	if len(wires) != 2 || wires[0].path != "/v1/write/otel-llm" || wires[1].path != "/v1/write/otel-metrics" {
		t.Fatalf("unexpected number of requests or GTrace routes: %d", len(wires))
	}
	traces := traceRequest(t, wires[0])
	tr := traces.ResourceSpans[0]
	if stringAttr(tr.Resource.Attributes, "agent_runtime") != agentName ||
		stringAttr(tr.Resource.Attributes, "antigravity_surface") != "" {
		t.Fatal("incorrect Agent resource identity")
	}
	spans := tr.ScopeSpans[0].Spans
	if len(spans) != 3 {
		t.Fatalf("want three spans, got %d", len(spans))
	}
	root, llm, assistant := spanNamed(t, spans, "invoke_agent"), spanNamed(t, spans, "llm"), spanNamed(t, spans, "assistant")
	if len(root.ParentSpanID) != 0 || root.Status.Code != 1 || stringAttr(root.Attributes, "status") != "ok" ||
		stringAttr(root.Attributes, "final_status") != "completed" ||
		stringAttr(root.Attributes, "antigravity_surface") != "cli" ||
		stringAttr(root.Attributes, "session_id") != fixtureSession ||
		stringAttr(root.Attributes, "output_preview") != "Two plus two is four." {
		t.Fatal("incorrect invoke_agent attributes")
	}
	assertContained(t, llm, root)
	assertContained(t, assistant, root)
	assertNoUsage(t, root)
	assertNoUsage(t, assistant)
	if intAttr(llm.Attributes, "gen_ai.usage.input_tokens") != 200 ||
		intAttr(llm.Attributes, "gen_ai.usage.cache_read.input_tokens") != 80 ||
		intAttr(llm.Attributes, "gen_ai.usage.output_tokens") != 13 ||
		stringAttr(llm.Attributes, "gen_ai.provider.name") != "gcp.gemini" ||
		stringAttr(llm.Attributes, "gen_ai.response.model") != "gemini-4-neon-high" ||
		llm.StartTimeUnixNano != uint64(fixtureTime.Add(100*time.Millisecond).UnixNano()) ||
		llm.EndTimeUnixNano != uint64(fixtureTime.Add(400*time.Millisecond).UnixNano()) ||
		assistant.StartTimeUnixNano != llm.EndTimeUnixNano ||
		assistant.EndTimeUnixNano-assistant.StartTimeUnixNano != uint64(time.Millisecond) ||
		stringAttr(assistant.Attributes, "triggered_by.llm_span_id") != hex.EncodeToString(llm.SpanID) {
		t.Fatal("incorrect per-invocation timing, attribution, or token usage")
	}

	metrics := metricRequest(t, wires[1]).ResourceMetrics[0].ScopeMetrics[0].Metrics
	assertSingleTurnMetrics(t, metrics, root, llm)
}

func assertSingleTurnMetrics(t *testing.T, metrics []otlp.Metric, root, llm otlp.Span) {
	t.Helper()
	if len(metrics) != 4 {
		t.Fatalf("got %d default metrics", len(metrics))
	}
	for _, m := range metrics {
		switch m.Name {
		case "gen_ai.workflow.duration":
			assertSingleHistogram(t, m, "s", float64(root.EndTimeUnixNano-root.StartTimeUnixNano)/float64(time.Second), root)
		case "gen_ai.agent.operation.duration":
			assertSingleHistogram(t, m, "ms", float64(llm.EndTimeUnixNano-llm.StartTimeUnixNano)/float64(time.Millisecond), llm)
		case "gen_ai.agent.operation.count":
			if m.Sum == nil || !m.Sum.IsMonotonic || m.Sum.AggregationTemporality != 1 || len(m.Sum.DataPoints) != 1 {
				t.Fatal("operation count is not a single delta sum")
			}
			point := m.Sum.DataPoints[0]
			if point.AsDouble == nil || *point.AsDouble != 1 || point.TimeUnixNano != llm.EndTimeUnixNano {
				t.Fatal("incorrect operation count from LLM span")
			}
			assertMetricTags(t, point.Attributes)
		case "gen_ai.client.token.usage":
			if m.Unit != "{token}" || m.Histogram == nil || len(m.Histogram.DataPoints) != 2 {
				t.Fatal("expected only the input and output token data points")
			}
			got := map[string]float64{}
			for _, point := range m.Histogram.DataPoints {
				if point.Count != 1 || point.TimeUnixNano != llm.EndTimeUnixNano {
					t.Fatal("invalid token histogram point")
				}
				got[stringAttr(point.Attributes, "gen_ai.token.type")] = point.Sum
				assertMetricTags(t, point.Attributes)
			}
			if got["input"] != 200 || got["output"] != 13 || len(got) != 2 {
				t.Fatalf("invalid token metric totals: %v", got)
			}
		default:
			t.Fatalf("unexpected metric %s", m.Name)
		}
	}
}

func assertSingleHistogram(t *testing.T, metric otlp.Metric, unit string, value float64, span otlp.Span) {
	t.Helper()
	if metric.Unit != unit || metric.Histogram == nil || metric.Histogram.AggregationTemporality != 1 ||
		len(metric.Histogram.DataPoints) != 1 {
		t.Fatalf("%s is not a single delta histogram", metric.Name)
	}
	point := metric.Histogram.DataPoints[0]
	if point.Sum != value || point.Count != 1 ||
		point.StartTimeUnixNano != span.StartTimeUnixNano || point.TimeUnixNano != span.EndTimeUnixNano {
		t.Fatalf("%s was not derived from the selected span", metric.Name)
	}
	assertMetricTags(t, point.Attributes)
}

func assertMetricTags(t *testing.T, attrs []otlp.KeyValue) {
	t.Helper()
	for _, pair := range attrs {
		switch pair.Key {
		case "session_id", "gen_ai.conversation.id", "antigravity_surface", "tool_command", "error.message":
			t.Errorf("unexpected metric tag %s", pair.Key)
		}
	}
}

func TestConcurrentDuplicateStopsAndStaleClaim(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "single-turn", "antigravity")
	manager := state.Manager{Root: filepath.Join(h.config.StateDir, "uploads"), Now: func() time.Time {
		return time.Now().Add(-time.Hour)
	}}
	stale, err := manager.Claim(fixtureSession, "turn:0", "synthetic-stale")
	if err != nil || stale == nil {
		t.Fatalf("creating stale claim: %v", err)
	}

	const workers = 12
	var group sync.WaitGroup
	ids := make(chan string, workers)
	for i := range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			id, stdout, status, err := h.invoke(path, stop, 1000+i, map[string]any{
				"terminationReason": "NO_TOOL_CALL", "executionNum": i % 2, "continuationActive": i%2 == 1,
			})
			if err != nil || status != 0 || stdout != "{}" || id == "" {
				t.Errorf("duplicate Stop did not queue: %v", err)
				return
			}
			ids <- id
		}()
	}
	group.Wait()
	close(ids)
	unique := make(map[string]bool)
	for id := range ids {
		unique[id] = true
		group.Add(1)
		go func() {
			defer group.Done()
			if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
				t.Errorf("duplicate worker: %v", err)
			}
		}()
	}
	group.Wait()
	if len(unique) != workers || len(r.snapshot()) != 2 {
		t.Fatalf("got %d queue entries and %d requests", len(unique), len(r.snapshot()))
	}
	if done, err := manager.Completed(fixtureSession, "turn:0"); err != nil || !done {
		t.Fatalf("turn did not complete after stale claim: %v", err)
	}
}

func TestUploadDiagnostics(t *testing.T) {
	const prompt = "What is two plus two?"
	const token = "fixture-upload-token"
	r := newReceiver(t)
	h := newHarness(t, r.URL, map[string]any{"headers": map[string]string{"X-Token": token}})
	path := useFixture(t, "single-turn", "antigravity-cli")
	id := h.hook(t, path, stop, 1000, map[string]any{"terminationReason": "NO_TOOL_CALL", "lastUserInput": prompt})
	if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
		t.Fatal(err)
	}
	wires := r.snapshot()
	if len(wires) != 2 {
		t.Fatalf("got %d requests, want two", len(wires))
	}
	sessionHash, turnHash := digest(fixtureSession)[:12], digest("turn:0")[:12]
	// This turn has three spans and five metric points across four metric families.
	assertDiagnosticLog(t, h.config.LogFile, []diagnosticLogEntry{
		{hooklog.HookInvoked, map[string]any{"event": stop, "session_id_hash": sessionHash, "surface": "cli"}},
		{hooklog.ParsedTranscript, map[string]any{
			"session_id_hash": sessionHash, "turn_id_hash": turnHash, "surface": "cli", "final_status": "completed", "spans": 3, "metrics": 5,
		}},
		{hooklog.UploadedSpans, map[string]any{
			"session_id_hash": sessionHash, "turn_id_hash": turnHash, "status": http.StatusOK, "spans": 3, "bytes": len(wires[0].body),
		}},
		{hooklog.UploadedMetrics, map[string]any{
			"session_id_hash": sessionHash, "turn_id_hash": turnHash, "status": http.StatusOK, "metrics": 5, "bytes": len(wires[1].body),
		}},
		{"turn uploaded", map[string]any{
			"session_id_hash": sessionHash, "turn_id_hash": turnHash, "surface": "cli", "final_status": "completed",
		}},
	}, fixtureSession, "turn:0", path, prompt, token, "Two plus two is four.")
}

func TestMetricsOnlyRetrySurvivesMissingTranscript(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "single-turn", "antigravity-ide")
	id := h.stop(t, path, 1000, "NO_TOOL_CALL")
	r.metricError.Store(true)
	if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); !errors.Is(err, errUpload) {
		t.Fatalf("expected metrics failure, got %v", err)
	}
	first := r.snapshot()
	if len(first) != 2 || first[0].status != http.StatusOK || first[1].status != http.StatusServiceUnavailable {
		t.Fatal("receiver did not simulate partial delivery")
	}
	key := digest(fixtureSession + "\x00turn:0")
	uploadDir := filepath.Join(h.config.StateDir, "uploads", key)
	for _, signal := range []string{"metrics.json", "completed.json"} {
		if _, err := os.Stat(filepath.Join(uploadDir, signal)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("premature %s checkpoint: %v", signal, err)
		}
	}
	if _, err := os.Stat(filepath.Join(uploadDir, "traces.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r.metricError.Store(false)

	// Resolve a fresh worker config and retry solely from the queued checkpoint.
	cfg, err := ResolveConfig(h.options)
	if err != nil {
		t.Fatal(err)
	}
	invokeWorker(t, h, id)
	after := r.snapshot()
	if len(after) != 3 || after[2].path != "/v1/metrics" ||
		after[2].status != http.StatusOK || !bytes.Equal(after[2].body, first[1].body) {
		t.Fatal("worker did not send the original metrics batch without traces")
	}
	if _, err := os.Stat(filepath.Join(uploadDir, "completed.json")); err != nil {
		t.Fatal(err)
	}
	sessionHash, turnHash := digest(fixtureSession)[:12], digest("turn:0")[:12]
	assertDiagnosticLog(t, cfg.LogFile, []diagnosticLogEntry{
		{hooklog.HookInvoked, map[string]any{"event": stop, "session_id_hash": sessionHash, "surface": "ide"}},
		{hooklog.ParsedTranscript, map[string]any{
			"session_id_hash": sessionHash, "turn_id_hash": turnHash, "surface": "ide", "final_status": "completed", "spans": 3, "metrics": 5,
		}},
		{hooklog.UploadedSpans, map[string]any{
			"session_id_hash": sessionHash, "turn_id_hash": turnHash, "status": http.StatusOK, "spans": 3, "bytes": len(first[0].body),
		}},
		{"signal upload failed", map[string]any{
			"session_id_hash": sessionHash, "turn_id_hash": turnHash, "signal": "metrics", "status": http.StatusServiceUnavailable,
		}},
		{"job retry pending", map[string]any{
			"session_id_hash": sessionHash, "turn_id_hash": turnHash, "outcome": "upload_failed",
		}},
		{hooklog.UploadedMetrics, map[string]any{
			"session_id_hash": sessionHash, "turn_id_hash": turnHash, "status": http.StatusOK, "bytes": len(after[2].body),
		}},
		{"turn uploaded", map[string]any{"session_id_hash": sessionHash, "turn_id_hash": turnHash}},
	}, fixtureSession, "turn:0", path, "fixture-receiver-private-body")
}

func TestNonIdleStopDefersCompleteBatch(t *testing.T) {
	for _, removeJournal := range []bool{false, true} {
		name := "journal and queue"
		if removeJournal {
			name = "retained queue only"
		}
		t.Run(name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			user := baseUser("Wait for the fixture work.")
			first := basePlanner(1, "DONE", map[string]any{"content": "Intermediate reply.", "input_tokens": 3, "output_tokens": 5})
			writeSteps(t, path, user, first)
			early := h.hook(t, path, stop, 500, map[string]any{
				"terminationReason": "NO_TOOL_CALL", "fullyIdle": false, "executionNum": 1, "continuationActive": true,
			})
			if removeJournal {
				if err := os.Remove(h.store.journalPath(fixtureSession)); err != nil {
					t.Fatal(err)
				}
			}
			options := RunOptions{PollEvery: 2 * time.Millisecond, MaxWait: 100 * time.Millisecond}
			if err := runWorker(h.config, early, options); !errors.Is(err, errPending) {
				t.Fatalf("expected a stable non-idle turn to remain pending: %v", err)
			}
			manager := state.Manager{Root: filepath.Join(h.config.StateDir, "uploads")}
			if done, err := manager.Completed(fixtureSession, "turn:0"); err != nil || done || len(r.snapshot()) != 0 {
				t.Fatalf("non-idle Stop exported or marked completion: done=%v, error=%v", done, err)
			}

			h.hook(t, path, preInvocation, 600, map[string]any{"invocationNum": 1, "initialNumSteps": 2})
			writeSteps(t, path, user, first, basePlanner(2, "DONE", map[string]any{
				"content": "Finished background work.", "input_tokens": 17, "output_tokens": 11,
				"created_at": fixtureTime.Add(700 * time.Millisecond).Format(time.RFC3339Nano),
			}))
			idle := h.hook(t, path, stop, 900, map[string]any{
				"terminationReason": "NO_TOOL_CALL", "fullyIdle": true, "executionNum": 1,
			})
			replay := idle
			if removeJournal {
				if err := os.Remove(h.store.journalPath(fixtureSession)); err != nil {
					t.Fatal(err)
				}
				// Replay the original job while the later idle evidence is only in the queue.
				replay = early
			}
			if err := runWorker(h.config, replay, options); err != nil {
				t.Fatal(err)
			}
			if err := runWorker(h.config, h.stop(t, path, 1000, "NO_TOOL_CALL"), options); err != nil {
				t.Fatal(err)
			}
			wire := r.snapshot()
			if len(wire) != 2 {
				t.Fatalf("expected exactly one complete trace and metrics batch, got %d requests", len(wire))
			}
			spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
			root := spanNamed(t, spans, "invoke_agent")
			if stringAttr(root.Attributes, "output_preview") != "Finished background work." {
				t.Fatal("trace did not include the later planner result")
			}
			var llms, input, output int64
			for _, span := range spans {
				if span.Name == "llm" {
					llms++
					input += intAttr(span.Attributes, "gen_ai.usage.input_tokens")
					output += intAttr(span.Attributes, "gen_ai.usage.output_tokens")
				}
			}
			if llms != 2 || input != 20 || output != 16 {
				t.Fatalf("expected two LLM spans with full usage, got %d spans and usage %d/%d", llms, input, output)
			}
			var tokenPoints int
			tokens := map[string]float64{}
			for _, metric := range metricRequest(t, wire[1]).ResourceMetrics[0].ScopeMetrics[0].Metrics {
				if metric.Name == "gen_ai.client.token.usage" && metric.Histogram != nil {
					for _, point := range metric.Histogram.DataPoints {
						tokenPoints++
						tokens[stringAttr(point.Attributes, "gen_ai.token.type")] += point.Sum
					}
				}
			}
			if tokenPoints != 4 || tokens["input"] != 20 || tokens["output"] != 16 {
				t.Fatalf("expected token metrics for both calls, got %d points and totals %v", tokenPoints, tokens)
			}
			if done, err := manager.Completed(fixtureSession, "turn:0"); err != nil || !done {
				t.Fatalf("idle turn did not complete: %v", err)
			}
		})
	}
}

func TestStopReplayPreservesExecutionOrder(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := useFixture(t, "single-turn", "antigravity")
	options := RunOptions{SkipWait: true}
	h.hook(t, path, stop, 1000, map[string]any{
		"terminationReason": "NO_TOOL_CALL", "fullyIdle": false, "executionNum": 2, "continuationActive": true,
	})
	staleIdle := h.hook(t, path, stop, 1100, map[string]any{
		"terminationReason": "NO_TOOL_CALL", "fullyIdle": true, "executionNum": 1,
	})
	if err := runWorker(h.config, staleIdle, options); !errors.Is(err, errPending) || len(r.snapshot()) != 0 {
		t.Fatalf("older execution's idle Stop prematurely completed the turn: %v", err)
	}

	h.hook(t, path, stop, 1200, map[string]any{
		"terminationReason": "NO_TOOL_CALL", "fullyIdle": true, "executionNum": 2,
	})
	staleError := h.hook(t, path, stop, 1300, map[string]any{
		"terminationReason": "ERROR", "fullyIdle": false, "executionNum": 1,
	})
	if err := runWorker(h.config, staleError, options); err != nil {
		t.Fatal(err)
	}
	wire := r.snapshot()
	if len(wire) != 2 {
		t.Fatalf("expected one trace and one metrics batch from the idle execution, got %d requests", len(wire))
	}
	spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
	root := spanNamed(t, spans, "invoke_agent")
	if stringAttr(root.Attributes, "status") != "ok" ||
		root.EndTimeUnixNano != uint64(fixtureTime.Add(1200*time.Millisecond).UnixNano()) {
		t.Fatal("the delayed error replaced the newer execution's idle Stop")
	}
	assertSingleTurnMetrics(t, metricRequest(t, wire[1]).ResourceMetrics[0].ScopeMetrics[0].Metrics, root, spanNamed(t, spans, "llm"))
}
