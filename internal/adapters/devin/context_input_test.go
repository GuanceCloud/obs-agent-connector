package devin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"testing"
)

// The input components match a numerical check on the local client.
// All content and the output count are synthetic.
const highCache = `"input_tokens":235,"cache_read_tokens":38400,"cache_creation_tokens":0,"context_input_tokens":38635`

// A native metrics record with a cache read and no cache write.
const nullCreation = `"input_tokens":17125,"output_tokens":40,"cache_read_tokens":14080,"cache_creation_tokens":null,"context_input_tokens":31205`

func withMetrics(fields string) string {
	return strings.Replace(answerRow, `"input_tokens":10,"output_tokens":2`, fields, 1)
}

// Check one logical call across all three representations. Zero denotes
// an absent positive-only attribute, never a zero-valued histogram point.
func checkContextWire(t *testing.T, trace, metric capturedRequest, input, output, read, create, total int64) {
	t.Helper()
	spans := traceRequest(t, trace).ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 3 {
		t.Fatalf("expected root, one LLM and assistant, got %d", len(spans))
	}
	for _, s := range spans {
		if s.Name != "llm" {
			assertNoUsage(t, s)
		}
	}
	attrs := spanNamed(t, spans, "llm").Attributes
	want := map[string]int64{}
	for _, v := range []struct {
		attr, key string
		value     int64
	}{
		{"input_tokens", "input", input}, {"output_tokens", "output", output},
		{"cache_read.input_tokens", "cache_read_input_tokens", read},
		{"cache_creation.input_tokens", "cache_creation_input_tokens", create},
	} {
		expected := int64(-1)
		if v.value > 0 {
			expected = v.value
			want[v.key] = v.value
		}
		if got := intAttr(attrs, "gen_ai.usage."+v.attr); got != expected {
			t.Fatalf("%s=%d want %d", v.attr, got, expected)
		}
	}
	if total > 0 {
		want["total"] = total
	}
	var got map[string]int64
	if raw := stringAttr(attrs, "gtrace.usage"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatal(err)
		}
	}
	if !maps.Equal(got, want) {
		t.Fatalf("usage %v want %v", got, want)
	}
	expected := map[string]int64{}
	if input > 0 {
		expected["input"] = input
	}
	if output > 0 {
		expected["output"] = output
	}
	for _, m := range metricRequest(t, metric).ResourceMetrics[0].ScopeMetrics[0].Metrics {
		if m.Name != "gen_ai.client.token.usage" {
			continue
		}
		if m.Unit != "{token}" || m.Histogram == nil || m.Histogram.AggregationTemporality != 1 {
			t.Fatal("expected DELTA token histogram")
		}
		for _, p := range m.Histogram.DataPoints {
			kind := stringAttr(p.Attributes, "gen_ai.token.type")
			n, ok := expected[kind]
			var buckets uint64
			for _, v := range p.BucketCounts {
				buckets += v
			}
			if !ok || p.Count != 1 || buckets != 1 || p.Sum != float64(n) {
				t.Fatalf("unexpected %q point %g", kind, p.Sum)
			}
			delete(expected, kind)
		}
	}
	if len(expected) != 0 {
		t.Fatalf("missing points %v", expected)
	}
}

func TestContextInput(t *testing.T) {
	for _, tc := range []struct {
		name, fields                        string
		input, output, read, created, total int64
	}{
		{"high_cache", highCache + `,"output_tokens":2`, 38635, 2, 38400, 0, 38637},
		{"mixed", `"input_tokens":8,"cache_read_tokens":5,"cache_creation_tokens":3,"context_input_tokens":16,"output_tokens":4`, 16, 4, 5, 3, 20},
		{"fully_cached", `"input_tokens":0,"cache_read_tokens":12,"context_input_tokens":12,"output_tokens":4`, 12, 4, 12, 0, 16},
		{"creation_only", `"input_tokens":2,"cache_creation_tokens":12,"context_input_tokens":14,"output_tokens":4`, 14, 4, 0, 12, 18},
		{"legacy", `"input_tokens":10,"output_tokens":2`, 10, 2, 0, 0, 12},
		{"zero_cache", `"input_tokens":10.0,"cache_read_tokens":0,"cache_creation_tokens":0,"output_tokens":2`, 10, 2, 0, 0, 12},
		{"no_input", `"cache_read_tokens":12,"context_input_tokens":12,"output_tokens":4`, 0, 4, 12, 0, 0},
		{"no_context", `"input_tokens":2,"cache_read_tokens":12,"output_tokens":4`, 0, 4, 12, 0, 0},
		{"wrong_context", `"input_tokens":2,"cache_read_tokens":12,"context_input_tokens":15,"output_tokens":4`, 0, 4, 12, 0, 0},
		{"context_only", `"context_input_tokens":15,"output_tokens":4`, 0, 4, 0, 0, 0},
		{"unexplained_delta", `"input_tokens":2,"context_input_tokens":15,"output_tokens":4`, 0, 4, 0, 0, 0},
		{"null_creation", nullCreation, 31205, 40, 14080, 0, 31245},
		{"null_read", `"input_tokens":3,"cache_read_tokens":null,"cache_creation_tokens":128,"context_input_tokens":131,"output_tokens":5`, 131, 5, 0, 128, 136},
		{"null_read_uncached", `"input_tokens":2,"cache_read_tokens":null,"context_input_tokens":2,"output_tokens":4`, 2, 4, 0, 0, 6},
		{"null_both", `"input_tokens":2,"cache_read_tokens":null,"cache_creation_tokens":null,"context_input_tokens":2,"output_tokens":4`, 2, 4, 0, 0, 6},
		{"null_legacy", `"input_tokens":2,"cache_read_tokens":null,"cache_creation_tokens":null,"output_tokens":4`, 2, 4, 0, 0, 6},
		{"null_creation_mismatch", `"input_tokens":2,"cache_read_tokens":12,"cache_creation_tokens":null,"context_input_tokens":15,"output_tokens":4`, 0, 4, 12, 0, 0},
		{"null_read_mismatch", `"input_tokens":2,"cache_read_tokens":null,"cache_creation_tokens":12,"context_input_tokens":15,"output_tokens":4`, 0, 4, 0, 12, 0},
		{"null_both_mismatch", `"input_tokens":2,"cache_read_tokens":null,"cache_creation_tokens":null,"context_input_tokens":3,"output_tokens":4`, 0, 4, 0, 0, 0},
		{"null_missing_context", `"input_tokens":2,"cache_read_tokens":12,"cache_creation_tokens":null,"output_tokens":4`, 0, 4, 12, 0, 0},
		{"null_input", `"input_tokens":null,"cache_read_tokens":12,"cache_creation_tokens":null,"context_input_tokens":12,"output_tokens":4`, 0, 4, 12, 0, 0},
		{"null_context", `"input_tokens":2,"cache_read_tokens":null,"context_input_tokens":null,"output_tokens":4`, 0, 4, 0, 0, 0},
		{"null_output", `"input_tokens":2,"cache_read_tokens":null,"context_input_tokens":2,"output_tokens":null`, 2, 0, 0, 0, 0},
		{"quoted_null", `"input_tokens":2,"cache_read_tokens":"null","context_input_tokens":2,"output_tokens":4`, 0, 4, 0, 0, 0},
		{"zero_output", highCache + `,"output_tokens":0`, 38635, 0, 38400, 0, 38635},
		{"missing_output", highCache, 38635, 0, 38400, 0, 0},
		{"invalid_output", highCache + `,"output_tokens":-2`, 38635, 0, 38400, 0, 0},
		{"exact_limit", `"input_tokens":1,"cache_read_tokens":9007199254740989,"context_input_tokens":9007199254740990,"output_tokens":1`, maxTokenCount - 1, 1, maxTokenCount - 2, 0, maxTokenCount},
		{"unsafe_total", `"input_tokens":1,"cache_read_tokens":9007199254740990,"context_input_tokens":9007199254740991,"output_tokens":2`, maxTokenCount, 2, maxTokenCount - 1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := sandbox(t, `{}`)
			db := fixtureDB(t)
			row(t, db, 1, userRow)
			row(t, db, 2, withMetrics(tc.fields))
			rows, err := readSession(context.Background(), "s")
			if err != nil {
				t.Fatal(err)
			}
			turn, err := normalize(sample(), rows, false)
			if err != nil {
				t.Fatal(err)
			}
			b := encode(turn, cfg, cfg.collector(), "session")
			checkContextWire(t, capturedRequest{body: b.Trace}, capturedRequest{body: b.Metrics}, tc.input, tc.output, tc.read, tc.created, tc.total)
		})
	}
}

func TestContextInvalidCounters(t *testing.T) {
	keys := []string{"input_tokens", "cache_read_tokens", "cache_creation_tokens", "context_input_tokens", "output_tokens"}
	for _, bad := range []string{`null`, `"0"`, `"null"`, `false`, `[]`, `{}`, `-1`, `0.5`, `0.00000000000000000001`, `9007199254740992`, `9223372036854775808`, `1e999`} {
		if _, ok := tokenCount(json.RawMessage(bad)); ok {
			t.Fatalf("accepted %s as a number", bad)
		}
		for _, key := range keys {
			fields := map[string]json.RawMessage{}
			for _, k := range keys {
				fields[k] = json.RawMessage("0")
			}
			fields[key] = json.RawMessage(bad)
			raw, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			var s usageSnapshot
			if err := json.Unmarshal(raw, &s); err != nil {
				t.Fatal(err)
			}
			want := usageSnapshot{input: inputSnapshot{state: unresolvedInput}, hasOutput: true}
			switch {
			case key == "output_tokens":
				want.input.state, want.hasOutput = verifiedInput, false
			case bad == "null" && (key == "cache_read_tokens" || key == "cache_creation_tokens"):
				want.input.state = verifiedInput
			}
			if s != want {
				t.Fatalf("%s=%s: got %+v, want %+v", key, bad, s, want)
			}
		}
	}
	for _, raw := range []string{
		`{"input_tokens":9007199254740990.1,"cache_read_tokens":1,"context_input_tokens":9007199254740991}`,
		`{"input_tokens":9007199254740991,"cache_read_tokens":9007199254740991,"cache_creation_tokens":9007199254740991,"context_input_tokens":9007199254740989}`,
	} {
		var s usageSnapshot
		if err := json.Unmarshal([]byte(raw), &s); err != nil || s.input.full != 0 {
			t.Fatal("rounded or overflowing equation accepted", err)
		}
	}
}

func TestContextSnapshotIdentity(t *testing.T) {
	const input = `"input_tokens":235`
	const cache = `"cache_read_tokens":38400`
	const full = `"context_input_tokens":38635`
	const partial = input + "," + cache + `,"cache_creation_tokens":null`
	const verified = partial + "," + full
	const wrong = `"input_tokens":7,"cache_read_tokens":10,"context_input_tokens":17`
	for _, tc := range []struct {
		name        string
		parts       []string
		input, read int64
	}{
		{"split", []string{input, cache, full}, 0, 38400},
		{"reverse", []string{full, cache, input}, 0, 38400},
		{"partial", []string{input + "," + cache, full}, 0, 38400},
		{"null_split", []string{partial, full}, 0, 38400},
		{"null_reverse", []string{full, partial}, 0, 38400},
		{"null_equivalent", []string{verified, highCache, input + "," + cache + "," + full}, 38635, 38400},
		{"null_partial_after_proof", []string{verified, partial, input}, 38635, 38400},
		{"null_conflict", []string{verified, wrong, verified}, 0, 0},
		{"valid_late", []string{cache, input, highCache}, 38635, 38400},
		{"valid_early", []string{highCache, `"cache_read_tokens":7`, `"context_input_tokens":1`, input}, 38635, 38400},
		{"duplicate", []string{highCache, highCache}, 38635, 38400},
		{"conflict", []string{highCache, wrong, highCache}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := sandbox(t, `{}`)
			db := fixtureDB(t)
			row(t, db, 1, userRow)
			row(t, db, 2, strings.Replace(withMetrics(wrong), `"gpt-5"`, `"compactor"`, 1))
			for i, part := range append(tc.parts, `"output_tokens":2`) {
				body := strings.Replace(withMetrics(part), `"message_id":"answer"`, fmt.Sprintf(`"message_id":"a%d"`, i), 1)
				row(t, db, i+3, body)
			}
			rows, err := readSession(context.Background(), "s")
			if err != nil {
				t.Fatal(err)
			}
			j := sample()
			for range 2 {
				turn, err := normalize(j, rows, false)
				if err != nil || len(turn.LLMCalls) != 1 {
					t.Fatal(err, len(turn.LLMCalls))
				}
				b := encode(turn, cfg, cfg.collector(), "session")
				var total int64
				if tc.input > 0 {
					total = tc.input + 2
				}
				checkContextWire(t, capturedRequest{body: b.Trace}, capturedRequest{body: b.Metrics}, tc.input, 2, tc.read, 0, total)
			}
		})
	}
}

func TestContextRetryLoopback(t *testing.T) {
	for _, protocol := range []struct{ name, trace, metric string }{
		{"standard", "/v1/traces", "/v1/metrics"}, {"gtrace", "/v1/write/otel-llm", "/v1/write/otel-metrics"},
	} {
		t.Run(protocol.name, func(t *testing.T) {
			r := newReceiver(t)
			cfg := sandbox(t, fmt.Sprintf(`{"endpoint":%q,"tracePath":%q,"metricsPath":%q}`, r.URL, protocol.trace, protocol.metric))
			db := fixtureDB(t)
			row(t, db, 1, userRow)
			row(t, db, 2, withMetrics(highCache+`,"output_tokens":2`))
			row(t, db, 3, withMetrics(highCache+`,"output_tokens":2`))
			c := cfg.collector()
			j := sample()
			in := input{Session: j.Session, PromptID: j.Prompt}
			for _, e := range append(j.Events, j.Events[1]) {
				if _, err := record(cfg, c, in, e); err != nil {
					t.Fatal(err)
				}
			}
			r.metricError.Store(true)
			drain(cfg, c)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(sessionPath(), sessionPath()+".old"); err != nil {
				t.Fatal(err)
			}
			r.metricError.Store(false)
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() { defer wg.Done(); drain(cfg, c) }()
			}
			wg.Wait()
			got := r.snapshot()
			if len(got) != 3 || got[0].path != protocol.trace || got[1].path != protocol.metric || got[2].path != protocol.metric ||
				got[0].status != 200 || got[1].status != 503 || got[2].status != 200 || !bytes.Equal(got[1].body, got[2].body) {
				t.Fatal("partial retry lost, changed or duplicated")
			}
			checkContextWire(t, got[0], got[2], 38635, 2, 38400, 0, 38637)
		})
	}
}

func TestContextRequestIdentity(t *testing.T) {
	sandbox(t, `{}`)
	db := fixtureDB(t)
	row(t, db, 1, userRow)
	row(t, db, 2, withMetrics(highCache+`,"output_tokens":2`))
	row(t, db, 3, `{"message_id":"later","role":"user","content":"followup","metadata":{"is_user_input":true}}`)
	row(t, db, 4, strings.Replace(withMetrics(highCache), `"request_id":"final",`, "", 1))
	row(t, db, 5, `{"message_id":"fresh","role":"assistant","content":"answer","metadata":{"request_id":"next","finish_reason":"stop","metrics":{"output_tokens":4}}}`)
	rows, err := readSession(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	j := sample()
	j.Events[0].Output.Value = "followup"
	turn, err := normalize(j, rows, false)
	if err != nil || len(turn.LLMCalls) != 1 || turn.LLMCalls[0].Usage.InputTokens != 0 || turn.LLMCalls[0].Usage.OutputTokens != 4 {
		t.Fatal("a replay without a request ID crossed prompts", err)
	}
	first, second := rows[1], rows[1]
	second.Meta.Request = "another"
	if _, err := normalize(sample(), []message{rows[0], first, second}, false); err != errPending {
		t.Fatal("one message ID joined distinct requests")
	}
	second.ID = "separate"
	third := second
	third.Meta.Request = first.Meta.Request
	if _, err := normalize(sample(), []message{rows[0], first, second, third}, false); err != errPending {
		t.Fatal("a later record joined two distinct calls")
	}
}

// Replay only the observed output and cache-read counts. Uncached inputs,
// contexts, messages and tool results here are synthetic controls.
func TestContextPerCall(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		read1, read2, out1, out2 int64
	}{
		{"first", 12544, 1408, 38, 48},
		{"second", 13952, 15616, 40, 68},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := sandbox(t, `{}`)
			db := fixtureDB(t)
			row(t, db, 1, userRow)
			first := strings.Replace(callsRow, `"input_tokens":11,"output_tokens":3`, fmt.Sprintf(`"input_tokens":11,"cache_read_tokens":%d,"cache_creation_tokens":null,"context_input_tokens":%d,"output_tokens":%d`, tc.read1, tc.read1+11, tc.out1), 1)
			row(t, db, 2, first)
			row(t, db, 3, first)
			row(t, db, 4, resultA)
			row(t, db, 5, resultB)
			row(t, db, 6, withMetrics(fmt.Sprintf(`"input_tokens":0,"cache_read_tokens":%d,"context_input_tokens":%d,"output_tokens":%d`, tc.read2, tc.read2, tc.out2)))
			turn, _, err := stable(sample(), 0)
			if err != nil || len(turn.LLMCalls) != 2 {
				t.Fatal("call attribution", err)
			}
			b := encode(turn, cfg, cfg.collector(), "session")
			expected := map[int64]int64{tc.read1: 11 + tc.read1, tc.read2: tc.read2}
			outputs := map[int64]int64{tc.read1: tc.out1, tc.read2: tc.out2}
			for _, s := range traceRequest(t, capturedRequest{body: b.Trace}).ResourceSpans[0].ScopeSpans[0].Spans {
				if s.Name != "llm" {
					assertNoUsage(t, s)
					continue
				}
				read := intAttr(s.Attributes, "gen_ai.usage.cache_read.input_tokens")
				input, ok := expected[read]
				output := outputs[read]
				var usage map[string]int64
				if !ok || intAttr(s.Attributes, "gen_ai.usage.input_tokens") != input || intAttr(s.Attributes, "gen_ai.usage.output_tokens") != output ||
					json.Unmarshal([]byte(stringAttr(s.Attributes, "gtrace.usage")), &usage) != nil ||
					!maps.Equal(usage, map[string]int64{"input": input, "output": output, "total": input + output, "cache_read_input_tokens": read}) {
					t.Fatalf("mismatched call for cache read %d", read)
				}
				delete(expected, read)
			}
			points := map[int64]string{11 + tc.read1: "input", tc.read2: "input", tc.out1: "output", tc.out2: "output"}
			for _, m := range metricRequest(t, capturedRequest{body: b.Metrics}).ResourceMetrics[0].ScopeMetrics[0].Metrics {
				if m.Name != "gen_ai.client.token.usage" {
					continue
				}
				for _, p := range m.Histogram.DataPoints {
					n := int64(p.Sum)
					kind, ok := points[n]
					if !ok || float64(n) != p.Sum || p.Count != 1 || stringAttr(p.Attributes, "gen_ai.token.type") != kind {
						t.Fatal("extra or incorrect point", p.Sum)
					}
					delete(points, n)
				}
			}
			if len(points)+len(expected) != 0 {
				t.Fatal("missing calls or points", expected, points)
			}
		})
	}
}
