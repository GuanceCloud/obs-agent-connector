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
	// Fixtures use id@name (default read_file) and pre/post for disagreements.
	identity := func(raw string) toolSpec {
		id, name, named := strings.Cut(raw, "@")
		if !named {
			name = "read_file"
		}
		return toolSpec{ID: id, Name: name}
	}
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
			[]string{"", "", "ok"}, []string{"", "", ""}},
		{"reversed unique IDs", []string{"left", "right"}, []string{"right", "left"},
			[]string{"left", "right"}, []string{"right", "left"}},
		{"hook matches later plan", []string{"", "right"}, []string{"right", ""},
			[]string{"", "right"}, []string{"right", ""}},
		{"fallback hits planner ID", []string{"", "1:0"}, []string{"", ""},
			[]string{"", "1:0"}, []string{"", "1:0"}},
		{"fallback hits hook ID", []string{"", ""}, []string{"", "1:0"},
			[]string{"", "1:0"}, []string{"", "1:0"}},
		{"duplicate hooks leave unconfirmed request intact", []string{"", "", "unique"}, []string{"dup", "dup", ""},
			[]string{"", "", "unique"}, []string{"", "", ""}},
		{"A1 extra unhooked execution", []string{""}, []string{"", "h1"},
			[]string{""}, []string{"", ""}},
		{"A2 unhooked execution and mismatched ID", []string{"", "p1"}, []string{"", "h1"},
			[]string{"", "p1"}, []string{"", ""}},
		{"A3 missing hooks and repeated planner ID", []string{"dup", "dup", ""}, []string{"h0", "", ""},
			[]string{"", "", ""}, []string{"", "", ""}},
		{"A4 duplicate hooks still compete by name", []string{"dup", "dup", ""}, []string{"h0", "dup", "dup"},
			[]string{"", "", ""}, []string{"", "", ""}},
		{"A5 duplicate hook across unhooked slot", []string{"p0", "", ""}, []string{"p0", "", "p0"},
			[]string{"", "", ""}, []string{"", "", ""}},
		{"A6 conflicting hook claims later ID", []string{"", "", "unique"}, []string{"unique/other", "", ""},
			[]string{"", "", ""}, []string{"", "", ""}},
		{"A7 conflict invalidates positional planner IDs", []string{"a", "b", "c"}, []string{"b/x", "", ""},
			[]string{"a", "", "c"}, []string{"", "", ""}},
		{"A8 conflicting hook names", []string{"", ""}, []string{"h1/h1@run_command", ""},
			[]string{"", ""}, []string{"", ""}},
		{"A9 reordered exact match with missing hook", []string{"a", "b"}, []string{"b", ""},
			[]string{"a", "b"}, []string{"b", ""}},
		{"A10 reordered distinct name and exact ID", []string{"a", "@run_command"}, []string{"h1@run_command", "a"},
			[]string{"a", "h1"}, []string{"h1", "a"}},
		{"unmatched planned ID competes by name", []string{"", "p1"}, []string{"h1"},
			[]string{"", "p1"}, []string{""}},
		{"conflicting post name remains possible", []string{""}, []string{"h1", "h2@run_command/h2"},
			[]string{""}, []string{"", ""}},
		{"invalid hook ID invalidates order", []string{"", ""}, []string{"invalid id", ""},
			[]string{"", ""}, []string{"", ""}},
		{"duplicate hooks contradict first request", []string{"a", "", ""}, []string{"dup", "dup", "new"},
			[]string{"a", "", ""}, []string{"", "", ""}},
		{"post ID poisons exact match but spares independent pair", []string{"", "bad", "ok", ""}, []string{"x/bad", "bad", "", "ok"},
			[]string{"", "", "ok", ""}, []string{"", "", "", "ok"}},
		{"post ID claims fallback and pre ID claims later plan", []string{"", "", "bad", "ok"}, []string{"bad/1:1", "", "", "ok"},
			[]string{"", "", "", "ok"}, []string{"", "", "", "ok"}},
		{"exact match alongside duplicate hooks", []string{"dup", "", "ok"}, []string{"dup", "dup", "ok"},
			[]string{"", "", "ok"}, []string{"", "", "ok"}},
		{"exact match leaves one same-name pair", []string{"", "p1"}, []string{"p1", "h1"},
			[]string{"h1", "p1"}, []string{"p1", "h1"}},
		{"duplicate plans cannot authorize fallback", []string{"dup", "dup", ""}, []string{"", "", ""},
			[]string{"", "", ""}, []string{"", "", ""}},
		{"same-name repeated requests still compete", []string{"dup", "dup", ""}, []string{"h"},
			[]string{"", "", ""}, []string{""}},
		{"unknown name competes with named hook", []string{""}, []string{"h", "unknown@"},
			[]string{""}, []string{"", ""}},
		{"unknown planner name competes with named request", []string{"", "@"}, []string{"h"},
			[]string{"", ""}, []string{""}},
		{"distinct tool remains identifiable beside duplicate hooks", []string{"@run_command"}, []string{"h@run_command", "dup", "dup"},
			[]string{"h"}, []string{"h", "", ""}},
		{"duplicate hooks with matching name compete", []string{""}, []string{"h", "dup", "dup"},
			[]string{""}, []string{"", "", ""}},
		{"clean positional fallback", []string{"", "", "p2"}, []string{"", "h1", ""},
			[]string{"1:0", "h1", "p2"}, []string{"1:0", "h1", "p2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			var specs []toolSpec
			var wantParts []any
			requests := make(map[string]toolSpec)
			for i, raw := range tc.planned {
				spec := identity(raw)
				spec.Args = map[string]any{"Path": fmt.Sprintf("/fixture/%d", i)}
				if spec.Name == "run_command" {
					spec.Args = map[string]any{"CommandLine": fmt.Sprintf("echo %d", i)}
				}
				specs = append(specs, spec)
				if spec.Name == "" {
					continue
				}
				part := map[string]any{"type": "tool_call", "name": spec.Name, "arguments": spec.Args}
				if want := tc.requests[i]; want != "" {
					part["id"] = want
					requests[want] = spec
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
					pre, post, split := strings.Cut(id, "/")
					if !split {
						post = pre
					}
					h.hook(t, path, preToolUse, step*100, map[string]any{"stepIdx": step, "toolCall": identity(pre)})
					h.hook(t, path, postToolUse, step*100+50, map[string]any{"stepIdx": step, "toolCall": identity(post)})
				}
				if want := tc.executions[i]; want != "" {
					part := map[string]any{"type": "tool_call_response", "id": want, "response": result}
					wantInput = append(wantInput, map[string]any{"role": "tool", "name": requests[want].Name, "parts": []any{part}})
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
				spec := requests[id]
				if tool.Name != "tool:"+spec.Name || stringAttr(tool.Attributes, "gen_ai.tool.call.id") != id ||
					stringAttr(tool.Attributes, "gen_ai.tool.call.result") != result || args == nil ||
					stringAttr(tool.Attributes, "triggered_by.llm_span_id") != hex.EncodeToString(spans[1].SpanID) {
					t.Fatalf("wrong attribution for execution %d", i)
				}
				for key, value := range spec.Args.(map[string]any) {
					if stringAttr(args.Values, key) != value {
						t.Errorf("wrong %s for execution %d", key, i)
					}
				}
			}
		})
	}
}

func TestToolIDReuseAcrossPlanners(t *testing.T) {
	r := newReceiver(t)
	h := newHarness(t, r.URL, nil)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	request := func(path string) []toolSpec {
		return []toolSpec{{ID: "reused", Name: "read_file", Args: map[string]any{"Path": path}}}
	}
	writeSteps(t, path, baseUser("Read the files."),
		basePlanner(1, "DONE", map[string]any{"tool_calls": request("/first")}),
		map[string]any{"step_index": 2, "type": "GENERIC", "status": "ERROR", "error": "reason", "content": "stderr"},
		basePlanner(3, "DONE", map[string]any{"content": "Trying again.", "tool_calls": request("/second")}),
		map[string]any{"step_index": 4, "type": "GENERIC", "status": "DONE", "content": "second result"},
		basePlanner(5, "DONE", map[string]any{"content": "Done."}),
	)
	if err := processJob(h.store, h.config, h.stop(t, path, 1000, "NO_TOOL_CALL"), RunOptions{SkipWait: true}); err != nil {
		t.Fatal(err)
	}
	wire := r.snapshot()
	if len(wire) != 2 {
		t.Fatal("expected both signals")
	}
	spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 7 || spans[4].Status.Code != 2 || stringAttr(spans[4].Attributes, "reason") != "reason" {
		t.Fatal("expected three planners and two tools including the failed read")
	}
	for i, result := range []string{"stderr", "second result"} {
		attrs := spans[4+i].Attributes
		if stringAttr(attrs, "gen_ai.tool.call.id") != "reused" || stringAttr(attrs, "gen_ai.tool.call.result") != result ||
			stringAttr(attrs, "triggered_by.llm_span_id") != hex.EncodeToString(spans[1+i].SpanID) {
			t.Errorf("wrong tool attribution in batch %d", i)
		}
		want := fmt.Sprintf(`[{"name":"read_file","parts":[{"id":"reused","response":%q,"type":"tool_call_response"}],"role":"tool"}]`, result)
		for _, key := range []string{"gen_ai.input.messages", "input_preview", "gtrace.observation.input"} {
			if stringAttr(spans[2+i].Attributes, key) != want {
				t.Errorf("expected only batch %d content in %s", i, key)
			}
		}
	}
}
