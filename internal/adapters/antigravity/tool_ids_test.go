package antigravity

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestToolIDsWithinPlanner(t *testing.T) {
	// Each expected list is in source order. An empty ID means an unlinked
	// request or a result that must not be attributed to any request.
	for _, tc := range []struct {
		name                 string
		planned, hooks       []string
		requests, executions []string
	}{
		{"duplicate planner without hooks", []string{"dup", "dup"}, []string{"", ""},
			[]string{"", ""}, []string{"", ""}},
		{"duplicate planner and unique neighbor", []string{"dup", "dup", "unique"}, []string{"", "", ""},
			[]string{"", "", "unique"}, []string{"", "", "unique"}},
		{"duplicate hook and unique neighbor", []string{"", "", ""}, []string{"dup", "dup", "unique"},
			[]string{"", "", "unique"}, []string{"", "", "unique"}},
		{"one hook for duplicate plans", []string{"dup", "dup", "unique"}, []string{"dup", "unique"},
			[]string{"", "", "unique"}, []string{"", "unique"}},
		{"two hooks for one plan", []string{"dup", "unique"}, []string{"dup", "dup", "unique"},
			[]string{"", "unique"}, []string{"", "", "unique"}},
		{"contradictory hook reserves both IDs", []string{"", "dup", "ok"}, []string{"left/dup", "dup", "ok"},
			[]string{"", "", "ok"}, []string{"", "", "ok"}},
		{"multiple executions for one unnamed ID", []string{""}, []string{"left", "right"},
			[]string{""}, []string{"", ""}},
		{"duplicate hooks across plan boundary", []string{"dup", "", "ok"}, []string{"dup", "dup", ""},
			[]string{"", "", "ok"}, []string{"", "", "ok"}},
		{"reversed unique IDs", []string{"left", "right"}, []string{"right", "left"},
			[]string{"left", "right"}, []string{"right", "left"}},
		{"hook matches later plan", []string{"", "right"}, []string{"right", ""},
			[]string{"", "right"}, []string{"right", ""}},
		{"fallback hits planner ID", []string{"", "1:0"}, []string{"", ""},
			[]string{"", "1:0"}, []string{"", "1:0"}},
		{"fallback hits hook ID", []string{"", ""}, []string{"", "1:0"},
			[]string{"", "1:0"}, []string{"", "1:0"}},
		{"duplicate hook leaves unrelated plan intact", []string{"", "", "unique"}, []string{"dup", "dup", ""},
			[]string{"", "", "unique"}, []string{"", "", "unique"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			var specs []toolSpec
			var wantParts []any
			paths := make(map[string]string)
			for i, id := range tc.planned {
				location := fmt.Sprintf("/fixture/%d", i)
				args := map[string]any{"Path": location}
				specs = append(specs, toolSpec{ID: id, Name: "read_file", Args: args})
				part := map[string]any{"type": "tool_call", "name": "read_file", "arguments": args}
				if want := tc.requests[i]; want != "" {
					part["id"] = want
					paths[want] = location
				}
				wantParts = append(wantParts, part)
			}
			steps := []map[string]any{baseUser("Read the fixtures."), basePlanner(1, "DONE", map[string]any{"tool_calls": specs})}
			var wantInput []any
			for i, id := range tc.hooks {
				step := i + 2
				result := fmt.Sprintf("result-%d", i)
				steps = append(steps, map[string]any{"step_index": step, "type": "GENERIC", "status": "DONE", "content": result})
				if id != "" {
					// A slash separates conflicting pre/post IDs in this fixture.
					pre, post, split := strings.Cut(id, "/")
					if !split {
						post = pre
					}
					call := map[string]any{"id": pre, "name": "read_file"}
					fields := map[string]any{"stepIdx": step, "toolCall": call}
					h.hook(t, path, preToolUse, step*100, fields)
					call["id"] = post
					h.hook(t, path, postToolUse, step*100+50, fields)
				}
				if want := tc.executions[i]; want != "" {
					part := map[string]any{"type": "tool_call_response", "id": want, "response": result}
					wantInput = append(wantInput, map[string]any{"role": "tool", "name": "read_file", "parts": []any{part}})
				}
			}
			writeSteps(t, path, append(steps, basePlanner(len(steps), "DONE", map[string]any{"content": "Done."}))...)
			if err := processJob(h.store, h.config, h.stop(t, path, 1000, "NO_TOOL_CALL"), RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			wire := r.snapshot()
			if len(wire) != 2 {
				t.Fatalf("got %d uploads, want two", len(wire))
			}
			spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
			if len(spans) < 4 || spans[1].Name != "llm" || spans[2].Name != "llm" {
				t.Fatal("expected two planner spans")
			}
			for _, check := range []struct {
				index int
				side  string
				want  []any
			}{
				{1, "output", []any{map[string]any{"role": "assistant", "parts": wantParts}}},
				{2, "input", wantInput},
			} {
				attrs := spans[check.index].Attributes
				raw := stringAttr(attrs, "gen_ai."+check.side+".messages")
				var got []any
				if raw != "" && json.Unmarshal([]byte(raw), &got) != nil || !reflect.DeepEqual(got, check.want) ||
					stringAttr(attrs, check.side+"_preview") != raw || stringAttr(attrs, "gtrace.observation."+check.side) != raw {
					t.Errorf("LLM %s or its previews misattributed tool data: %s", check.side, raw)
				}
			}
			// The shared protobuf writer omits zero integer values.
			count := intAttr(spans[0].Attributes, "tool_count")
			if len(spans) != 4+len(wantInput) || (count != int64(len(wantInput)) && !(count == -1 && len(wantInput) == 0)) {
				t.Fatalf("got %d tool spans, want %d", len(spans)-4, len(wantInput))
			}
			next := 3
			for i, id := range tc.executions {
				result := fmt.Sprintf("result-%d", i)
				if id == "" {
					if bytes.Contains(wire[0].body, []byte(result)) {
						t.Error("unattributed result escaped into trace")
					}
					continue
				}
				tool := spans[next]
				next++
				args := attribute(tool.Attributes, "gen_ai.tool.call.arguments").KVListValue
				if tool.Name != "tool:read_file" || stringAttr(tool.Attributes, "gen_ai.tool.call.id") != id ||
					stringAttr(tool.Attributes, "gen_ai.tool.call.result") != result || args == nil || stringAttr(args.Values, "Path") != paths[id] ||
					stringAttr(tool.Attributes, "triggered_by.llm_span_id") != hex.EncodeToString(spans[1].SpanID) {
					t.Errorf("wrong attribution for execution %d", i)
				}
			}
		})
	}
}
