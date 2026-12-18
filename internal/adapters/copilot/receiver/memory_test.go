package receiver

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

const testTrace = "11111111111111111111111111111111"

func nativeRequest(includeChat bool) []byte {
	attr := func(k string, v any) map[string]any {
		kind := "stringValue"
		switch v.(type) {
		case int:
			kind = "intValue"
		}
		return map[string]any{"key": k, "value": map[string]any{kind: v}}
	}
	span := func(id, parent, op string, start, end int, attrs ...map[string]any) map[string]any {
		attrs = append(attrs, attr("gen_ai.operation.name", op))
		return map[string]any{"traceId": testTrace, "spanId": id, "parentSpanId": parent, "name": op, "startTimeUnixNano": fmt.Sprint(1700000000000000000 + start), "endTimeUnixNano": fmt.Sprint(1700000000000000000 + end), "attributes": attrs}
	}
	spans := []any{span("bbbbbbbbbbbbbbbb", "", "invoke_agent", 0, 1000, attr("gen_ai.conversation.id", "session-1"), attr("github.copilot.turn_count", 1))}
	if includeChat {
		spans = append(spans,
			span("cccccccccccccccc", "bbbbbbbbbbbbbbbb", "chat", 100, 500, attr("gen_ai.request.model", "offline-test-model"), attr("gen_ai.provider.name", "local"), attr("gen_ai.usage.input_tokens", 11), attr("gen_ai.usage.output_tokens", 7), attr("gen_ai.input.messages", `[{"role":"user","parts":[{"type":"text","content":"hello"}]}]`)),
			span("dddddddddddddddd", "cccccccccccccccc", "execute_tool", 600, 800, attr("gen_ai.tool.name", "read_file"), attr("gen_ai.tool.call.id", "call-1"), attr("gen_ai.tool.call.arguments", `{"path":"test.txt","password":"private"}`)))
	}
	return encoded(map[string]any{"resourceSpans": []any{map[string]any{"resource": map[string]any{"attributes": []any{attr("service.name", "copilot-cli")}}, "scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "github.copilot", "version": "offline-test"}, "spans": spans}}}}})
}

func openTest(t *testing.T, o processorOptions) *engine {
	t.Helper()
	if o.Config.Target == "" {
		o.Config.Target = target.CLI
	}
	o.Config.Enabled = true
	o.SettleDelay = -1
	r := newProcessor(o, false).engine
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// Step the same immutable in-memory engine used by Processor's worker without
// starting a private listener or a polling process.
func (r *engine) ProcessOnce() error {
	r.processMu.Lock()
	defer r.processMu.Unlock()
	if _, err := r.prepareOne(); err != nil {
		return err
	}
	_, err := r.uploadOne()
	return err
}
func (r *engine) Close() error {
	r.cancel()
	r.client.CloseIdleConnections()
	return nil
}
func processTest(t *testing.T, r *engine, body []byte) error {
	t.Helper()
	p := &Processor{engine: r}
	return p.Process(context.Background(), "traces", "application/json", body)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
func fakeConfig() config.Config {
	return config.Config{Target: target.CLI, Transport: transport.Config{Endpoint: "http://localhost.invalid", TracePath: "v1/traces", MetricsPath: "v1/metrics"}}
}

func TestMemoryProtobufDedupAndNoRestartRecovery(t *testing.T) {
	var traceCalls, metricCalls int
	var ids []string
	tokenMetric := false
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		g, e := gzip.NewReader(req.Body)
		if e != nil {
			t.Fatal(e)
		}
		body, e := io.ReadAll(g)
		_ = g.Close()
		if e != nil {
			t.Fatal(e)
		}
		if strings.HasSuffix(req.URL.Path, "traces") {
			traceCalls++
			decoded, e := proto.DecodeExportTraceServiceRequest(body)
			if e != nil {
				t.Fatal(e)
			}
			for _, rs := range decoded.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					for _, s := range ss.Spans {
						ids = append(ids, hex.EncodeToString(s.SpanID))
					}
				}
			}
			if strings.Contains(string(body), "private") {
				t.Fatal("secret reached protobuf")
			}
		} else {
			metricCalls++
			decoded, e := proto.DecodeExportMetricsServiceRequest(body)
			if e != nil {
				t.Fatal(e)
			}
			for _, rm := range decoded.ResourceMetrics {
				for _, sm := range rm.ScopeMetrics {
					for _, m := range sm.Metrics {
						tokenMetric = tokenMetric || m.Name == "gen_ai.client.token.usage"
					}
				}
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header)}, nil
	})}
	r := openTest(t, processorOptions{HTTPClient: client, Config: fakeConfig()})
	body := nativeRequest(true)
	for i := 0; i < 2; i++ {
		if err := processTest(t, r, body); err != nil {
			t.Fatal(err)
		}
	}
	if e := r.ProcessOnce(); e != nil {
		t.Fatal(e)
	}
	if e := r.ProcessOnce(); e != nil {
		t.Fatal(e)
	}
	if traceCalls != 1 || metricCalls != 1 || !tokenMetric {
		t.Fatal(traceCalls, metricCalls, tokenMetric)
	}
	for _, id := range []string{"bbbbbbbbbbbbbbbb", "cccccccccccccccc", "dddddddddddddddd"} {
		if !strings.Contains(strings.Join(ids, ","), id) {
			t.Fatal("missing stable native ID", id, ids)
		}
	}
	if len(r.batches) != 0 || len(r.traces) != 0 || r.stats.Duplicates.Load() != 3 {
		t.Fatal("completed memory state not released")
	}
	_ = r.Close()
	r = openTest(t, processorOptions{HTTPClient: client, Config: fakeConfig()})
	if len(r.seen) != 0 || r.used != 0 {
		t.Fatal("unexpected restart recovery")
	}
	if e := r.ProcessOnce(); e != nil {
		t.Fatal(e)
	}
	if traceCalls != 1 {
		t.Fatal("restart replayed previous records")
	}
}
func TestSignalRetriesAreFiniteAndSuccessIsNotReplayed(t *testing.T) {
	now := time.Unix(1800000000, 0)
	var traces, metrics int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		status := 200
		if strings.HasSuffix(req.URL.Path, "traces") {
			traces++
		} else {
			metrics++
			status = 503
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})}
	r := openTest(t, processorOptions{HTTPClient: client, Config: fakeConfig(), Now: func() time.Time { return now }})
	if err := processTest(t, r, nativeRequest(true)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if e := r.ProcessOnce(); e != nil {
			t.Fatal(e)
		}
		now = now.Add(3 * time.Second)
	}
	if traces != 1 || metrics != 3 || len(r.batches) != 0 || r.stats.DroppedMetricBatches.Load() != 1 || r.stats.DroppedTraceBatches.Load() != 0 {
		t.Fatal("unbounded or repeated successful signal", traces, metrics)
	}
	if r.stats.DroppedSpans.Load() != 0 {
		t.Fatal("metric failure counted as lost spans")
	}
}
func TestBatchDeadlineDropsWithoutAnExtraAttempt(t *testing.T) {
	now := time.Unix(1800000000, 0)
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) { calls++; return nil, fmt.Errorf("offline") })}
	r := openTest(t, processorOptions{HTTPClient: client, Config: fakeConfig(), Now: func() time.Time { return now }})
	if err := processTest(t, r, nativeRequest(true)); err != nil {
		t.Fatal(err)
	}
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	now = now.Add(31 * time.Second)
	if _, e := r.uploadOne(); e != nil {
		t.Fatal(e)
	}
	if calls != 0 || len(r.batches) != 0 || r.stats.DroppedSpans.Load() != 3 {
		t.Fatal("expired batch was sent or retained", calls)
	}
}
func TestCapacityIncompleteTTLAndBoundedDedup(t *testing.T) {
	r := openTest(t, processorOptions{MemoryMaxBytes: 100})
	if err := processTest(t, r, nativeRequest(true)); !errors.Is(err, ErrCapacity) {
		t.Fatal("capacity refusal did not return the bounded-admission error", err)
	}
	if r.used != 0 || len(r.seen) != 0 {
		t.Fatal("refused memory request took ownership")
	}
	now := time.Unix(1800000000, 0)
	r = openTest(t, processorOptions{IncompleteTTL: time.Second, DedupTTL: time.Second, Now: func() time.Time { return now }})
	if err := processTest(t, r, ancestrySubset(t, nativeRequest(true), 1)); err != nil {
		t.Fatal(err)
	}
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	now = now.Add(2 * time.Second)
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	if len(r.traces) != 0 || r.stats.IncompleteSpans.Load() != 1 || r.stats.DroppedSpans.Load() != 1 {
		t.Fatal("incomplete data not dropped after TTL")
	}
	now = now.Add(2 * time.Second)
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	if len(r.seen) != 0 || r.used != 0 {
		t.Fatal("dedup did not expire")
	}
}
func TestPartialSuccessIsNotReplayed(t *testing.T) {
	traces := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := "{}"
		if strings.HasSuffix(req.URL.Path, "traces") {
			traces++
			body = `{"partialSuccess":{"rejectedSpans":"1"}}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	r := openTest(t, processorOptions{HTTPClient: client, Config: fakeConfig()})
	if err := processTest(t, r, nativeRequest(true)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if e := r.ProcessOnce(); e != nil {
			t.Fatal(e)
		}
	}
	if traces != 1 || r.stats.DroppedTraceBatches.Load() != 1 {
		t.Fatal("partial acceptance replayed")
	}
	for _, tc := range []struct {
		body []byte
		want uint64
		bad  bool
	}{{nil, 0, false}, {[]byte{10, 2, 8, 3}, 3, false}, {[]byte{10, 2, 8}, 0, true}, {[]byte(`{"partialSuccess":{"rejectedDataPoints":2}}`), 2, false}} {
		n, e := rejectedCount(tc.body, "")
		if n != tc.want || (e != nil) != tc.bad {
			t.Fatal(tc, n, e)
		}
	}
}
func TestNewTurnSurvivesOldSessionAnchorTTL(t *testing.T) {
	now := time.Unix(1800000000, 0)
	r := openTest(t, processorOptions{IncompleteTTL: time.Minute, Now: func() time.Time { return now }})
	var request map[string]any
	_ = json.Unmarshal(nativeRequest(true), &request)
	rs := request["resourceSpans"].([]any)[0].(map[string]any)
	scope := rs["scopeSpans"].([]any)[0].(map[string]any)
	spans := scope["spans"].([]any)
	root := spans[0].(map[string]any)
	anchor := map[string]any{"traceId": testTrace, "spanId": "aaaaaaaaaaaaaaaa", "name": "vscode.agent_host.session", "startTimeUnixNano": "1700000000000000000", "endTimeUnixNano": "1700000000000000001"}
	scope["spans"] = []any{anchor}
	if err := processTest(t, r, encoded(request)); err != nil {
		t.Fatal(err)
	}
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	now = now.Add(2 * time.Minute)
	root["parentSpanId"] = "aaaaaaaaaaaaaaaa"
	scope["spans"] = spans
	if err := processTest(t, r, encoded(request)); err != nil {
		t.Fatal(err)
	}
	if _, e := r.prepareOne(); e != nil {
		t.Fatal(e)
	}
	if len(r.batches) != 1 || r.stats.IncompleteSpans.Load() != 0 {
		t.Fatal("old session anchor expired a fresh complete turn")
	}
}
func TestNewInvocationBelowClosedParentIsNotLate(t *testing.T) {
	r := openTest(t, processorOptions{})
	if err := processTest(t, r, nativeRequest(true)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.prepareOne(); err != nil {
		t.Fatal(err)
	}
	body := bytes.ReplaceAll(nativeRequest(true), []byte("bbbbbbbbbbbbbbbb"), []byte("eeeeeeeeeeeeeeee"))
	body = bytes.ReplaceAll(body, []byte("cccccccccccccccc"), []byte("ffffffffffffffff"))
	body = bytes.ReplaceAll(body, []byte("dddddddddddddddd"), []byte("1212121212121212"))
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	spans := request["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
	spans[0].(map[string]any)["parentSpanId"] = "bbbbbbbbbbbbbbbb"
	if err := processTest(t, r, encoded(request)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.prepareOne(); err != nil {
		t.Fatal(err)
	}
	if len(r.batches) != 2 || r.stats.LateSpans.Load() != 0 {
		t.Fatal("new independent invocation was mistaken for late parent data")
	}
	// A genuinely new operation may append below the original native root.
	tool := spans[2].(map[string]any)
	tool["spanId"] = "3434343434343434"
	tool["parentSpanId"] = "bbbbbbbbbbbbbbbb"
	request["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"] = []any{tool}
	if err := processTest(t, r, encoded(request)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.prepareOne(); err != nil {
		t.Fatal(err)
	}
	if r.stats.DroppedSpans.Load() != 0 || len(r.batches) != 3 {
		t.Fatal("late native operation was dropped or did not form a separate append batch")
	}
}
