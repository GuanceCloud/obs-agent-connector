package devin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

func TestCoarseToolTimestamps(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	db := fixtureDB(t)
	j := sample()
	start := time.Now().Truncate(time.Second).Add(500 * time.Millisecond)
	j.Events[0].At = start.UnixNano()
	j.Events[1].At = start.Add(10 * time.Millisecond).UnixNano()
	for i, raw := range []string{userRow, callsRow, resultB, resultA, mixedRow, skillResult, answerRow} {
		row(t, db, i+1, raw)
	}
	if _, err := db.Exec("UPDATE message_nodes SET created_at=?", start.Unix()); err != nil {
		t.Fatal(err)
	}
	rows, err := readSession(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []time.Duration{-500 * time.Millisecond, 0, 500 * time.Microsecond, 3 * time.Millisecond} {
		t.Run(offset.String(), func(t *testing.T) {
			for i := range rows {
				if rows[i].Role == "tool" {
					rows[i].At = start.Add(offset).UnixNano()
				}
			}
			turn, err := normalize(j, rows, false)
			if err != nil {
				t.Fatal(err)
			}
			b := encode(turn, cfg, cfg.collector(), "session")
			spans := traceRequest(t, capturedRequest{body: b.Trace}).ResourceSpans[0].ScopeSpans[0].Spans
			metrics := metricRequest(t, capturedRequest{body: b.Metrics}).ResourceMetrics[0].ScopeMetrics[0].Metrics
			root := spanNamed(t, spans, "invoke_agent")
			tool := spanNamed(t, spans, "tool:skill")
			var count int
			for _, m := range metrics {
				switch m.Name {
				case "gen_ai.agent.operation.duration":
					t.Errorf("exported %d placeholder durations", len(m.Histogram.DataPoints))
				case "gen_ai.agent.operation.count":
					count = len(m.Sum.DataPoints)
				}
			}
			if count != 7 || len(spans) != 10 {
				t.Fatal(count, len(spans))
			}
			for _, s := range spans {
				if s.Name == "invoke_agent" {
					continue
				}
				if s.Name == "skill:testing" {
					assertContained(t, s, tool)
					if s.StartTimeUnixNano != tool.StartTimeUnixNano || s.EndTimeUnixNano != tool.EndTimeUnixNano {
						t.Error("skill differs from tool")
					}
				} else {
					assertContained(t, s, root)
				}
				ns := s.EndTimeUnixNano - s.StartTimeUnixNano
				synthetic := attribute(s.Attributes, "devin.synthetic_duration").BoolValue
				if ns != uint64(millisecond) || synthetic == nil || !*synthetic {
					t.Errorf("%s: expected marked 1 ms placeholder, got %d ns", s.Name, ns)
				}
			}
		})
	}
}

func checkFilteredLengths(t *testing.T, spans []otlp.Span, expected [2]string) {
	t.Helper()
	for _, s := range spans {
		for i, key := range []string{"input", "output"} {
			preview := stringAttr(s.Attributes, key+"_preview")
			length := intAttr(s.Attributes, key+"_length")
			want := int64(utf8.RuneCountInString(preview))
			if want == 0 {
				want = -1
			}
			if length != want {
				t.Errorf("%s %s length=%d, filtered preview length=%d", s.Name, key, length, want)
			}
			if s.Name == "invoke_agent" && preview != expected[i] {
				t.Errorf("unexpected root %s preview", key)
			}
		}
	}
}

func TestFilteredLengthsOTLP(t *testing.T) {
	for _, tc := range []struct {
		mode, rule string
		want       [2]string
	}{
		{"control", "", [2]string{"question", "answer"}},
		{"drop", `{"id":"private","pattern":"question|answer","action":"drop"}`, [2]string{}},
		{"replace", `{"id":"short","pattern":"question|answer","action":"replace","replacement":"é!"}`, [2]string{"é!", "é!"}},
		{"input-only", `{"id":"in","pattern":"question","action":"drop"}`, [2]string{"", "answer"}},
		{"output-only", `{"id":"out","pattern":"answer","action":"drop"}`, [2]string{"question", ""}},
		{"preview-out", `{"id":"out","fieldPath":"output_preview","pattern":"answer","action":"drop"}`, [2]string{"question", ""}},
		{"preview-both", `{"id":"in","fieldPath":"input_preview","pattern":"question","action":"drop"},{"id":"out","fieldPath":"output_preview","pattern":"answer","action":"drop"}`, [2]string{}},
		{"preview-in", `{"id":"pre","fieldPath":"input_preview","pattern":"question","action":"drop"}`, [2]string{"", "answer"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cfg := sandbox(t, `{"enabled":true}`)
			if err := os.WriteFile(filepath.Join(cfg.root, "..", "config.json"), []byte(`{"privacy":{"defaults":{"rules":[`+tc.rule+`]}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			c := cfg.collector()
			fixtureRows(t)
			rows, err := readSession(context.Background(), "s")
			if err != nil {
				t.Fatal(err)
			}
			turn, err := normalize(sample(), rows, false)
			if err != nil {
				t.Fatal(err)
			}
			b := encode(turn, cfg, c, "session")
			spans := traceRequest(t, capturedRequest{body: b.Trace}).ResourceSpans[0].ScopeSpans[0].Spans
			metricRequest(t, capturedRequest{body: b.Metrics})
			checkFilteredLengths(t, spans, tc.want)
			root := spanNamed(t, spans, "invoke_agent")
			t.Logf("root input_length=%d output_length=%d (-1 means absent)", intAttr(root.Attributes, "input_length"), intAttr(root.Attributes, "output_length"))
			for i, raw := range []string{"question", "answer"} {
				if bytes.Contains(b.Metrics, []byte(raw)) {
					t.Fatal("content in metrics")
				}
				allowed := tc.want[i] == raw || strings.HasPrefix(tc.mode, "preview-")
				if bytes.Contains(b.Trace, []byte(raw)) != allowed {
					t.Fatal("unexpected raw text presence", i)
				}
			}
		})
	}
}

func TestFilteredLengthRetry(t *testing.T) {
	r := newReceiver(t)
	cfg := sandbox(t, fmt.Sprintf(`{"enabled":true,"endpoint":%q}`, r.URL))
	if err := os.WriteFile(filepath.Join(cfg.root, "..", "config.json"), []byte(`{"privacy":{"defaults":{"rules":[{"id":"private","pattern":"question|answer","action":"drop"}]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	c := cfg.collector()
	j := sample()
	for _, ev := range j.Events {
		raw := fmt.Sprintf(`{"hook_event_name":%q,"session_id":"s","prompt_id":"u","prompt":"question","last_assistant_message":"answer"}`, ev.Name)
		in, e, ok := parse(ev.Name, strings.NewReader(raw), c)
		if !ok {
			t.Fatal("hook")
		}
		if _, err := record(cfg, c, in, e); err != nil {
			t.Fatal(err)
		}
	}
	fixtureRows(t)
	db, err := openQueue(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key := digest("s\x00u")
	attempt := func() {
		t.Helper()
		w, err := claim(db, key)
		if err != nil {
			t.Fatal(err)
		}
		w.attempt(db, cfg, c, 0)
	}
	r.traceError.Store(true)
	attempt()
	var raw []byte
	if err := db.QueryRow("SELECT snapshot FROM turns WHERE key=?", key).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var frozen batch
	if err := json.Unmarshal(raw, &frozen); err != nil {
		t.Fatal(err)
	}
	tr := traceRequest(t, capturedRequest{body: frozen.Trace})
	checkFilteredLengths(t, tr.ResourceSpans[0].ScopeSpans[0].Spans, [2]string{})
	// Simulate an unsent snapshot from the previous collector, where
	// both length attributes survived the drop. Fail once during migration.
	n := int64(8)
	root := &tr.ResourceSpans[0].ScopeSpans[0].Spans[0]
	for _, key := range []string{"input_length", "output_length"} {
		root.Attributes = append(root.Attributes, otlp.KeyValue{Key: key, Value: otlp.AnyValue{IntValue: &n}})
	}
	old := frozen
	old.Trace = proto.EncodeExportTraceServiceRequest(tr)
	old.FilteredLengths = false
	raw, err = json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE turns SET snapshot=? WHERE key=?", raw, key); err != nil {
		t.Fatal(err)
	}
	attempt()
	if err := db.QueryRow("SELECT snapshot FROM turns WHERE key=?", key).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var repaired batch
	if err := json.Unmarshal(raw, &repaired); err != nil || !repaired.FilteredLengths || !bytes.Equal(repaired.Trace, frozen.Trace) {
		t.Fatal("unsafe retained snapshot", err)
	}
	r.traceError.Store(false)
	attempt()
	reqs := r.snapshot()
	if len(reqs) != 4 || !bytes.Equal(reqs[2].body, frozen.Trace) || !bytes.Equal(reqs[0].body, frozen.Trace) || !bytes.Equal(reqs[1].body, frozen.Trace) {
		t.Fatal("retry changed filtered trace")
	}
	for _, b := range [][]byte{frozen.Trace, frozen.Metrics, reqs[3].body} {
		if bytes.Contains(b, []byte("question")) || bytes.Contains(b, []byte("answer")) {
			t.Fatal("unfiltered content")
		}
	}
}

func TestCacheUsageOnWire(t *testing.T) {
	for _, cache := range []string{`"cache_read_tokens":800`, `"cache_creation_tokens":100`, `"cache_read_tokens":800,"cache_creation_tokens":100`} {
		cfg := sandbox(t, `{"enabled":true}`)
		db := fixtureDB(t)
		row(t, db, 1, userRow)
		row(t, db, 2, strings.Replace(answerRow, `"input_tokens":10`, `"input_tokens":1000,`+cache, 1))
		rows, err := readSession(context.Background(), "s")
		if err != nil {
			t.Fatal(err)
		}
		turn, err := normalize(sample(), rows, false)
		if err != nil {
			t.Fatal(err)
		}
		b := encode(turn, cfg, cfg.collector(), "session")
		spans := traceRequest(t, capturedRequest{body: b.Trace}).ResourceSpans[0].ScopeSpans[0].Spans
		attrs := spanNamed(t, spans, "llm").Attributes
		var usage map[string]int64
		if err := json.Unmarshal([]byte(stringAttr(attrs, "gtrace.usage")), &usage); err != nil {
			t.Fatal(err)
		}
		_, hasInput := usage["input"]
		_, hasTotal := usage["total"]
		if intAttr(attrs, "gen_ai.usage.input_tokens") != -1 || hasInput || hasTotal || usage["output"] != 2 {
			t.Fatal("cached usage must retain output and omit input and total")
		}
		for _, kind := range []string{"cache_read", "cache_creation"} {
			want := int64(0)
			if strings.Contains(cache, kind) {
				want = map[string]int64{"cache_read": 800, "cache_creation": 100}[kind]
			}
			if max(0, intAttr(attrs, "gen_ai.usage."+kind+".input_tokens")) != want || usage[kind+"_input_tokens"] != want {
				t.Fatal("wrong cache evidence", kind)
			}
		}
		var points int
		for _, m := range metricRequest(t, capturedRequest{body: b.Metrics}).ResourceMetrics[0].ScopeMetrics[0].Metrics {
			if m.Name == "gen_ai.client.token.usage" {
				for _, p := range m.Histogram.DataPoints {
					points++
					if p.Sum != 2 || stringAttr(p.Attributes, "gen_ai.token.type") != "output" {
						t.Fatal("unexpected token metric")
					}
				}
			}
		}
		if points != 1 {
			t.Fatal("expected only output token point")
		}
	}
}

func TestUnmatchedPreWithoutPost(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	db := fixtureDB(t)
	row(t, db, 1, userRow)
	row(t, db, 2, callsRow)
	row(t, db, 3, answerRow)
	j := sample()
	j.Events = append(j.Events, event{Name: pre, Tool: "read", ID: "read_12", At: j.Events[0].At + millisecond})
	rows, err := readSession(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := normalize(j, rows, false)
	if err != nil || len(turn.ToolCalls) != 0 {
		t.Fatal("unproven execution", err)
	}
	b := encode(turn, cfg, cfg.collector(), "session")
	tr := traceRequest(t, capturedRequest{body: b.Trace})
	for _, s := range tr.ResourceSpans[0].ScopeSpans[0].Spans {
		if strings.HasPrefix(s.Name, "tool:") {
			t.Fatal("unproven tool span")
		}
	}
	t.Setenv("DEVIN_SESSION_STORE", "files")
	if _, _, err := stable(j, 0); err != errPending {
		t.Fatal("files backend reported an unfinished tool", err)
	}
}

func TestHookWindowsAtTurnStart(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	for _, tc := range []struct {
		name                          string
		preOffset, postOffset, wantNS int64
		measured                      bool
	}{
		{"missing-pre", 0, 50, millisecond, false},
		{"early-pre", -500, 50, millisecond, false},
		{"reordered", 90, 50, millisecond, false},
		{"coincident", 50, 50, millisecond, false},
		{"clock-tick", 50, 51, millisecond, false},
		{"measured", 50, 450050, 450000, true},
		{"measured-1ms", 50, millisecond + 50, millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := sample()
			start := j.Events[0].At
			if tc.preOffset != 0 {
				j.Events = append(j.Events, event{Name: pre, Tool: "read", ID: "call", At: start + tc.preOffset})
			}
			j.Events = append(j.Events, event{Name: post, Tool: "read", ID: "call", At: start + tc.postOffset})
			turn, err := normalize(j, nil, true)
			if err != nil {
				t.Fatal(err)
			}
			b := encode(turn, cfg, cfg.collector(), "hooks")
			spans := traceRequest(t, capturedRequest{body: b.Trace}).ResourceSpans[0].ScopeSpans[0].Spans
			tool := spanNamed(t, spans, "tool:read")
			assertContained(t, tool, spanNamed(t, spans, "invoke_agent"))
			if tool.EndTimeUnixNano-tool.StartTimeUnixNano != uint64(tc.wantNS) {
				t.Fatal("wrong wire duration")
			}
			var points int
			for _, m := range metricRequest(t, capturedRequest{body: b.Metrics}).ResourceMetrics[0].ScopeMetrics[0].Metrics {
				if m.Name == "gen_ai.agent.operation.duration" {
					for _, p := range m.Histogram.DataPoints {
						points++
						if p.Sum != float64(tc.wantNS)/float64(millisecond) {
							t.Fatal("metric and trace duration differ")
						}
					}
				}
			}
			synthetic := attribute(tool.Attributes, "devin.synthetic_duration").BoolValue
			if (synthetic != nil && *synthetic) == tc.measured || points > 1 || (points == 1) != tc.measured {
				t.Fatalf("measured=%t, duration points=%d", tc.measured, points)
			}
		})
	}
}
