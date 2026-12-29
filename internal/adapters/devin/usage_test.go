package devin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

// Give every operation the same 1 ms interval. Only its evidence, never
// the elapsed time or the presence of cache tokens, determines eligibility.
func TestMixedTimingAndUsage(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	const start int64 = 1770000000000000000
	for _, cachedFirst := range []bool{false, true} {
		turn := model.Turn{
			SessionID: "s", TurnID: "p", AgentRuntime: "devin", FinalStatus: model.FinalStatusCompleted,
			StartUnixNano: start, EndUnixNano: start + 10*millisecond,
		}
		for i, name := range []string{"measured", "placeholder"} {
			at := start + int64(1+4*i)*millisecond
			call := model.LLMCall{CallID: name, StartUnixNano: at, EndUnixNano: at + millisecond,
				Usage: model.Usage{InputTokens: 11, OutputTokens: 3}}
			if cachedFirst == (i == 0) {
				call.Usage = model.Usage{CacheReadTokens: 128, OutputTokens: 7}
			}
			ok := true
			hooks := evidence{after: &event{At: at + 3*millisecond, Success: &ok}}
			if i == 0 {
				hooks.before = &event{At: at + 2*millisecond}
			} else {
				call.ExtraAttributes = object{"devin.synthetic_duration": true}
			}
			tool := execution(request{Name: "skill", ID: name, Args: object{"skill": name}}, hooks, nil, at)
			tool.TriggeringLLMCall = name
			turn.LLMCalls = append(turn.LLMCalls, call)
			turn.ToolCalls = append(turn.ToolCalls, tool)
		}
		b := encode(turn, cfg, cfg.collector(), "session")
		spans := traceRequest(t, capturedRequest{body: b.Trace}).ResourceSpans[0].ScopeSpans[0].Spans
		if len(spans) != 7 {
			t.Fatal("missing operations")
		}
		for _, s := range spans[1:] {
			flag := attribute(s.Attributes, "devin.synthetic_duration").BoolValue
			if (flag != nil && *flag) != (s.StartTimeUnixNano >= uint64(start+5*millisecond)) {
				t.Fatalf("incorrect timing flag on %s", s.Name)
			}
			if s.Name != "llm" {
				assertNoUsage(t, s)
				continue
			}
			var got map[string]int64
			if err := json.Unmarshal([]byte(stringAttr(s.Attributes, "gtrace.usage")), &got); err != nil {
				t.Fatal(err)
			}
			want := map[string]int64{"input": 11, "output": 3, "total": 14}
			if cachedFirst == (s.StartTimeUnixNano == uint64(start+millisecond)) {
				want = map[string]int64{"cache_read_input_tokens": 128, "output": 7}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("usage=%v want %v", got, want)
			}
		}
		durations := map[string]int{}
		tokens := map[string]float64{}
		var count, workflow, tokenPoints int
		for _, m := range metricRequest(t, capturedRequest{body: b.Metrics}).ResourceMetrics[0].ScopeMetrics[0].Metrics {
			switch m.Name {
			case "gen_ai.workflow.duration":
				if len(m.Histogram.DataPoints) != 1 || m.Histogram.DataPoints[0].Sum != 0.01 {
					t.Fatal("workflow duration changed")
				}
				workflow++
			case "gen_ai.agent.operation.count":
				count += len(m.Sum.DataPoints)
			case "gen_ai.agent.operation.duration":
				for _, p := range m.Histogram.DataPoints {
					if p.Sum != 1 || p.StartTimeUnixNano >= uint64(start+5*millisecond) {
						t.Fatal("wrong duration source")
					}
					durations[stringAttr(p.Attributes, "gen_ai.operation.name")]++
				}
			case "gen_ai.client.token.usage":
				for _, p := range m.Histogram.DataPoints {
					tokens[stringAttr(p.Attributes, "gen_ai.token.type")] += p.Sum
					tokenPoints++
				}
			}
		}
		if workflow != 1 || count != 6 || tokenPoints != 3 || b.PointCount != 13 ||
			!reflect.DeepEqual(durations, map[string]int{"chat": 1, "execute_tool": 1, "skill": 1}) ||
			!reflect.DeepEqual(tokens, map[string]float64{"input": 11, "output": 10}) {
			t.Fatalf("counts=%d/%d/%d durations=%v tokens=%v", workflow, count, tokenPoints, durations, tokens)
		}
	}
}

// An old batch may already have a trace receipt. Its metrics must remain
// paired with that trace even when the collector changes between attempts.
func TestFrozenUsageRetry(t *testing.T) {
	for _, sent := range []bool{false, true} {
		t.Run(fmt.Sprintf("trace_sent=%t", sent), func(t *testing.T) {
			r := newReceiver(t)
			cfg := sandbox(t, fmt.Sprintf(`{"endpoint":%q}`, r.URL))
			c := cfg.collector()
			const start int64 = 1770000000000000000
			turn := model.Turn{SessionID: "s", TurnID: "p", AgentRuntime: "devin",
				StartUnixNano: start, EndUnixNano: start + 5*millisecond, FinalStatus: model.FinalStatusCompleted,
				LLMCalls: []model.LLMCall{{StartUnixNano: start, EndUnixNano: start + millisecond,
					Usage: model.Usage{CacheReadTokens: 128, OutputTokens: 7}}}}
			// Construct the prior wire shape with its 1 ms point and partial total.
			old := encode(turn, cfg, c, "session")
			trace := traceRequest(t, capturedRequest{body: old.Trace})
			llm := &trace.ResourceSpans[0].ScopeSpans[0].Spans[1]
			v := true
			llm.Attributes = append(llm.Attributes, otlp.KeyValue{Key: "devin.synthetic_duration", Value: otlp.AnyValue{BoolValue: &v}})
			*attribute(llm.Attributes, "gtrace.usage").StringValue = `{"cache_read_input_tokens":128,"output":7,"total":7}`
			old.Trace = proto.EncodeExportTraceServiceRequest(trace)
			if sent {
				old.Trace = nil
			}
			db := queueForTest(t, cfg)
			raw, err := json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			key := digest(t.Name())
			if _, err := db.Exec("INSERT INTO turns(key,store,session,updated,ready,snapshot,traces) VALUES(?,?,?,1,1,?,?)", key, digest(sessionPath()), "s", raw, sent); err != nil {
				t.Fatal(err)
			}
			r.metricError.Store(true)
			drain(cfg, c)
			r.metricError.Store(false)
			drain(cfg, c)
			drain(cfg, c)
			got := r.snapshot()
			if !sent {
				if len(got) != 3 || got[0].path != "/v1/traces" || !bytes.Equal(got[0].body, old.Trace) {
					t.Fatal("frozen trace changed or repeated")
				}
				got = got[1:]
			}
			if len(got) != 2 || got[0].status != 503 || got[1].status != 200 {
				t.Fatal("wrong retry sequence")
			}
			for _, req := range got {
				if req.path != "/v1/metrics" || !bytes.Equal(req.body, old.Metrics) {
					t.Fatal("frozen metrics changed or confirmed trace replayed")
				}
			}
		})
	}
}
