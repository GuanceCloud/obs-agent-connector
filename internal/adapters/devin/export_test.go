package devin

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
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
	traceError  atomic.Bool
}

func newReceiver(t *testing.T) *receiver {
	return newReceiverBeforeReply(t, nil)
}

func newReceiverBeforeReply(t *testing.T, beforeReply func(string)) *receiver {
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
		if strings.HasSuffix(req.URL.Path, "traces") && r.traceError.Load() {
			status = http.StatusBadGateway
		}
		if strings.HasSuffix(req.URL.Path, "metrics") && r.metricError.Load() {
			status = http.StatusServiceUnavailable
		}
		r.mu.Lock()
		r.requests = append(r.requests, capturedRequest{path: req.URL.Path, body: body, status: status})
		r.mu.Unlock()
		if beforeReply != nil {
			beforeReply(req.URL.Path)
		}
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

const callsRow = `{"message_id":"a","role":"assistant","content":"","tool_calls":[{"id":"read_12","name":"read","arguments":{"path":"first","nested":[{"token":"maskedFixture"}]}},{"id":"read_13","name":"read","arguments":"{\"path\":\"second\"}"}],"metadata":{"generation_model":"claude-a","request_id":"one","finish_reason":"tool_calls","metrics":{"input_tokens":11,"output_tokens":3}}}`
const resultB = `{"message_id":"r2","role":"tool","tool_call_id":"read_13","content":"denied","metadata":{"extensions":{"chisel/tool_result_meta":{"success":false,"failure_reason":{"Rejected":{"interactive":true}}}}}}`
const resultA = `{"message_id":"r1","role":"tool","tool_call_id":"read_12","content":{"ok":"firstResult","secret":"maskedFixture"},"metadata":{"extensions":{"chisel/tool_result_meta":{"success":true},"chisel/approved_by":"user"}}}`
const mixedRow = `{"message_id":"b","role":"assistant","content":"mid","tool_calls":[{"id":"read_12","name":"skill","arguments":{"skill":"testing"}}],"metadata":{"generation_model":"gemini-b","request_id":"two","finish_reason":"tool_call","metrics":{"input_tokens":12,"output_tokens":4}}}`
const skillResult = `{"message_id":"r3","role":"tool","tool_call_id":"read_12","content":"skillResult","metadata":{"extensions":{"chisel/tool_result_meta":{"success":true}}}}`

func fixtureRows(t *testing.T) {
	db := fixtureDB(t)
	for i, raw := range []string{userRow, callsRow, resultB, resultA, mixedRow, skillResult, answerRow} {
		row(t, db, i+1, raw)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func checkWire(t *testing.T, trace, metrics capturedRequest, surface string) {
	tr := traceRequest(t, trace).ResourceSpans[0]
	mr := metricRequest(t, metrics).ResourceMetrics[0]
	if !reflect.DeepEqual(tr.Resource, mr.Resource) || stringAttr(tr.Resource.Attributes, "devin_surface") != "" || stringAttr(tr.Resource.Attributes, "agent_runtime") != "devin" {
		t.Fatal("resource mismatch")
	}
	spans := tr.ScopeSpans[0].Spans
	root := spanNamed(t, spans, "invoke_agent")
	if got := stringAttr(root.Attributes, "devin_surface"); got != surface {
		t.Fatalf("surface=%q", got)
	}
	t.Logf("decoded invoke_agent devin_surface=%q spans=%d", surface, len(spans))
	if len(spans) != 10 {
		t.Fatalf("span count=%d", len(spans))
	}
	var llm, tools []otlp.Span
	for _, s := range spans {
		if s.Name != "invoke_agent" && s.Name != "skill:testing" {
			assertContained(t, s, root)
		}
		if s.Name != "llm" {
			assertNoUsage(t, s)
		}
		if s.Name != "invoke_agent" && stringAttr(s.Attributes, "devin_surface") != "" {
			t.Fatal(s.Name)
		}
		if s.Name == "llm" {
			llm = append(llm, s)
		}
		if strings.HasPrefix(s.Name, "tool:") {
			tools = append(tools, s)
		}
	}
	if len(llm) != 3 || len(tools) != 3 {
		t.Fatal("wrong call boundaries")
	}
	assertContained(t, spanNamed(t, spans, "skill:testing"), tools[2])
	for i, m := range []string{"claude-a", "gemini-b", "gpt-5"} {
		if stringAttr(llm[i].Attributes, "gen_ai.response.model") != m || intAttr(llm[i].Attributes, "gen_ai.usage.input_tokens") != []int64{11, 12, 10}[i] {
			t.Fatal("model usage", i)
		}
		source := llm[0]
		if i == 2 {
			source = llm[1]
		}
		if stringAttr(tools[i].Attributes, "triggered_by.llm_span_id") != hex.EncodeToString(source.SpanID) {
			t.Fatal("tool attribution", i)
		}
	}
	if stringAttr(tools[1].Attributes, "error.type") != "rejected" || stringAttr(tools[0].Attributes, "devin.approval_decision") != "approved" || stringAttr(tools[1].Attributes, "devin.approval_decision") != "rejected" {
		t.Fatal("decision")
	}
	if stringAttr(llm[1].Attributes, "output_kind") != "mixed" {
		t.Fatal("mixed output missing")
	}
	for i, want := range []string{"question", "firstResult", "skillResult"} {
		data := stringAttr(llm[i].Attributes, "gen_ai.input.messages")
		var messages []object
		if !strings.Contains(data, want) || json.Unmarshal([]byte(data), &messages) != nil {
			t.Fatal(i, data)
		}
		if i == 1 {
			if len(messages) != 2 {
				t.Fatal("wrong tool responses")
			}
			for k, m := range messages {
				part := obj(m["parts"].([]any)[0])
				if m["role"] != "tool" || part["type"] != "tool_call_response" || part["id"] != []string{"read_12", "read_13"}[k] {
					t.Fatal("wrong result order")
				}
			}
		}
		if i == 2 && strings.Contains(data, "firstResult") {
			t.Fatal("cross batch")
		}
		data = stringAttr(llm[i].Attributes, "gen_ai.output.messages")
		if !strings.Contains(data, []string{"second", "mid", "answer"}[i]) {
			t.Fatal(i, data)
		}
	}
	if bytes.Contains(trace.body, []byte("maskedFixture")) || bytes.Contains(metrics.body, []byte("session_id")) || bytes.Contains(metrics.body, []byte("firstResult")) {
		t.Fatal("leak")
	}
	counts := map[string]int{}
	tokens := 0.
	for _, m := range mr.ScopeMetrics[0].Metrics {
		if m.Sum != nil {
			if m.Sum.AggregationTemporality != 1 {
				t.Fatal(m.Name)
			}
			for _, p := range m.Sum.DataPoints {
				counts[m.Name]++
				if (p.AsInt == nil || *p.AsInt != 1) && (p.AsDouble == nil || *p.AsDouble != 1) {
					t.Fatal("bad count")
				}
			}
		} else {
			if m.Histogram == nil || m.Histogram.AggregationTemporality != 1 {
				t.Fatal(m.Name)
			}
			for _, p := range m.Histogram.DataPoints {
				counts[m.Name]++
				if p.Count != 1 || p.Sum <= 0 || len(p.BucketCounts) != len(p.ExplicitBounds)+1 {
					t.Fatal("invalid point")
				}
				if m.Name == "gen_ai.agent.operation.duration" {
					// Only the second read has both hook boundaries.
					if p.StartTimeUnixNano != tools[1].StartTimeUnixNano || p.TimeUnixNano != tools[1].EndTimeUnixNano ||
						p.Sum != float64(p.TimeUnixNano-p.StartTimeUnixNano)/float64(millisecond) {
						t.Fatal("duration is not the measured read")
					}
				}
				if m.Name == "gen_ai.client.token.usage" {
					tokens += p.Sum
				}
			}
		}
	}
	want := map[string]int{"gen_ai.workflow.duration": 1, "gen_ai.agent.operation.count": 7, "gen_ai.agent.operation.duration": 1, "gen_ai.client.token.usage": 6}
	if !reflect.DeepEqual(counts, want) || tokens != 42 {
		t.Fatal(counts, tokens)
	}
	t.Logf("decoded metrics %v token sum %.0f", counts, tokens)
}

func TestDualSourceLoopback(t *testing.T) {
	for _, surface := range []string{"cli", "desktop", ""} {
		t.Run("surface-"+surface, func(t *testing.T) {
			r := newReceiver(t)
			cfg := sandbox(t, fmt.Sprintf(`{"enabled":true,"endpoint":%q,"headers":{"X-Token":"syntheticHeader"},"resourceAttributes":{"devin_surface":"forged"}}`, r.URL))
			t.Setenv("OBS_DEVIN_SURFACE", surface)
			c := cfg.collector()
			for _, body := range []string{
				`{"hook_event_name":"UserPromptSubmit","prompt":"question"}`,
				`{"hook_event_name":"PreToolUse","tool_name":"read","tool_input":{"path":"second"}}`,
				`{"hook_event_name":"PermissionRequest","tool_name":"read","tool_input":{"path":"second"}}`,
				`{"hook_event_name":"PostToolUse","tool_name":"read","tool_input":{"path":"second"},"tool_response":{"success":false,"error":"rejected password=maskedFixture"}}`,
				`{"hook_event_name":"Stop","last_assistant_message":"answer"}`,
			} {
				var payload input
				if err := json.Unmarshal([]byte(body), &payload); err != nil {
					t.Fatal(err)
				}
				raw := strings.TrimSuffix(body, "}") + `,"session_id":"s","prompt_id":"p"}`
				in, e, ok := parse(payload.Name, strings.NewReader(raw), c)
				if !ok {
					t.Fatal(body)
				}
				cfg.log(hooklog.HookInvoked, object{"event": e.Name})
				if _, err := record(cfg, c, in, e); err != nil {
					t.Fatal(err)
				}
			}
			fixtureRows(t)
			if surface == "cli" {
				r.metricError.Store(true)
			}
			drain(cfg, c)
			if surface == "cli" {
				if err := os.Rename(sessionPath(), sessionPath()+".old"); err != nil {
					t.Fatal(err)
				}
				r.metricError.Store(false)
			}
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() { defer wg.Done(); drain(cfg, c) }()
			}
			wg.Wait()
			got := r.snapshot()
			if len(got) != 2 && surface != "cli" || surface == "cli" && (len(got) != 3 || got[1].status != 503 || !bytes.Equal(got[1].body, got[2].body)) {
				t.Fatalf("upload attempts=%d", len(got))
			}
			if got[0].path != "/v1/traces" || got[1].path != "/v1/metrics" {
				t.Fatal("signal path")
			}
			checkWire(t, got[0], got[1], surface)
			log, err := os.ReadFile(cfg.LogFile)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range []string{hooklog.HookInvoked, hooklog.ParsedTranscript, hooklog.UploadedSpans, hooklog.UploadedMetrics, "turn uploaded"} {
				if !bytes.Contains(log, []byte(s)) {
					t.Fatal(s, string(log))
				}
			}
			for _, path := range []string{cfg.LogFile, filepath.Join(cfg.StateDir, "devin.db")} {
				raw, err := os.ReadFile(path)
				if err != nil || bytes.Contains(raw, []byte("syntheticHeader")) || bytes.Contains(raw, []byte("maskedFixture")) {
					t.Fatal("unsafe store", err)
				}
			}
		})
	}
}

func TestTraceFailureAndStaleClaim(t *testing.T) {
	r := newReceiver(t)
	r.traceError.Store(true)
	cfg := sandbox(t, fmt.Sprintf(`{"endpoint":%q}`, r.URL))
	fixtureRows(t)
	c := cfg.collector()
	j := sample()
	in := input{Session: j.Session, PromptID: j.Prompt}
	for _, e := range j.Events {
		if _, err := record(cfg, c, in, e); err != nil {
			t.Fatal(err)
		}
	}
	db, err := openQueue(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key := digest("s\x00p")
	if _, err := claim(db, key); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE turns SET lease=1"); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		w, err := claim(db, key)
		if err == nil {
			w.attempt(db, cfg, c, 0)
		}
	}
	if len(r.snapshot()) != 3 {
		t.Fatal("bounded retry")
	}
	var done int
	if err := db.QueryRow("SELECT done FROM turns WHERE snapshot IS NULL AND journal IS NULL").Scan(&done); err != nil || done != -1 {
		t.Fatal(done, err)
	}
}

func TestDelayedCommit(t *testing.T) {
	sandbox(t, `{}`)
	db := fixtureDB(t)
	row(t, db, 1, userRow)
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	row(t, tx, 2, answerRow)
	done := make(chan error, 1)
	go func() { time.Sleep(40 * time.Millisecond); done <- tx.Commit() }()
	turn, _, err := stable(sample(), 20*time.Millisecond)
	if <-done != nil || err != nil || len(turn.LLMCalls) != 1 {
		t.Fatal(err)
	}
}

func TestUnknownResultHasNoSuccessDimension(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	j := sample()
	j.Events = append(j.Events, event{Name: post, Tool: "read", At: j.Events[0].At + 1})
	turn, err := normalize(j, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	b := encode(turn, cfg, cfg.collector(), "hooks")
	tr := traceRequest(t, capturedRequest{body: b.Trace})
	tool := spanNamed(t, tr.ResourceSpans[0].ScopeSpans[0].Spans, "tool:read")
	if tool.Status.Code != 0 || stringAttr(tool.Attributes, "tool_result_status") != "unknown" {
		t.Fatal("false success")
	}
	mr := metricRequest(t, capturedRequest{body: b.Metrics})
	for _, m := range mr.ResourceMetrics[0].ScopeMetrics[0].Metrics {
		if !strings.HasPrefix(m.Name, "gen_ai.agent.operation") {
			continue
		}
		var attrs []otlp.KeyValue
		if m.Sum != nil {
			attrs = m.Sum.DataPoints[0].Attributes
		} else {
			attrs = m.Histogram.DataPoints[0].Attributes
		}
		if stringAttr(attrs, "status") != "" {
			t.Fatal("false metric success")
		}
	}
}
