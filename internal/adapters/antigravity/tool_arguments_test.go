package antigravity

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func TestToolArgumentCorrelation(t *testing.T) {
	// Each response contains its execution index, independent of the path
	// claimed by the Hook. Expected requests are always in planner order.
	type evidence struct {
		id, path, post, name string
	}
	plans := []evidence{{id: "plan-a", path: "a"}, {id: "plan-b", path: "b"}}
	reversed := []evidence{{path: "b"}, {path: "a"}}
	for _, tc := range []struct {
		name              string
		plans, hooks      []evidence
		requests, results []string
		variant           string
	}{
		{"reversed with planner IDs", plans, reversed, []string{"plan-a", "plan-b"}, []string{"plan-b", "plan-a"}, ""},
		{"reversed with hook IDs", []evidence{{path: "a"}, {path: "b"}}, []evidence{{id: "hb", path: "b"}, {id: "ha", path: "a"}}, []string{"ha", "hb"}, []string{"hb", "ha"}, ""},
		{"aligned", plans, []evidence{{path: "a"}, {path: "b"}}, []string{"plan-a", "plan-b"}, []string{"plan-a", "plan-b"}, ""},
		{"no argument evidence", plans, []evidence{{}, {}}, []string{"plan-a", "plan-b"}, []string{"plan-a", "plan-b"}, ""},
		{"incomplete reversal", plans, []evidence{{path: "b"}, {}}, []string{"plan-a", "plan-b"}, nil, ""},
		{"one missing planner argument", []evidence{{id: "plan-a"}, {id: "plan-b", path: "b"}}, reversed, []string{"plan-a", "plan-b"}, nil, ""},
		{"nameless hook cannot borrow planned name", []evidence{{id: "plan-a"}, {id: "plan-b", name: "other", path: "b"}}, []evidence{{name: "-", path: "b"}, {}}, []string{"plan-a", "plan-b"}, nil, ""},
		{"partial argument object", plans, []evidence{{path: "a"}, {path: "b"}}, []string{"plan-a", "plan-b"}, nil, "partial"},
		{"malformed planner arguments", plans, []evidence{{}, {}}, []string{"plan-a", "plan-b"}, nil, "malformed"},
		{"repeated hook ID", []evidence{{path: "a"}, {path: "b"}}, []evidence{{id: "dup", path: "b"}, {id: "dup", path: "a"}}, []string{"", ""}, nil, ""},
		{"reversal with missing neighbor", append(plans, evidence{id: "other", path: "c"}), append(reversed, evidence{}), []string{"plan-a", "plan-b", "other"}, []string{"plan-b", "plan-a", ""}, ""},
		{"truncated planner with independent ID", plans, []evidence{{path: "a"}, {id: "plan-b", path: "b"}}, []string{"plan-a", "plan-b"}, []string{"", "plan-b"}, "truncated"},
		{"distinct large integers", plans, []evidence{{path: "a"}, {path: "b"}}, []string{"plan-a", "plan-b"}, nil, "integer"},
		{"distinct large integers in JSON string", plans, []evidence{{path: "a"}, {path: "b"}}, []string{"plan-a", "plan-b"}, nil, "encoded"},
		{"repeated execution arguments", plans, []evidence{{path: "b"}, {path: "b"}}, []string{"plan-a", "plan-b"}, nil, ""},
		{"identical arguments", []evidence{{id: "x", path: "a"}, {id: "y", path: "a"}}, []evidence{{path: "a"}, {path: "a"}}, []string{"x", "y"}, nil, ""},
		{"contradictory pre and post", plans, []evidence{{path: "a", post: "b"}, {path: "b"}}, []string{"plan-a", "plan-b"}, nil, ""},
		{"unrelated hook arguments", plans, []evidence{{path: "c"}, {path: "d"}}, []string{"plan-a", "plan-b"}, nil, ""},
		{"repeated planner ID", []evidence{{id: "dup", path: "a"}, {id: "dup", path: "b"}}, reversed, []string{"", ""}, nil, ""},
		{"conflicting IDs", plans, []evidence{{id: "x", path: "b"}, {id: "y", path: "a"}}, []string{"plan-a", "plan-b"}, nil, ""},
		{"independent ID beside contradiction", append(plans, evidence{id: "ok", path: "c"}), []evidence{{path: "a", post: "b"}, {path: "b"}, {id: "ok", path: "c"}}, []string{"plan-a", "plan-b", "ok"}, []string{"", "", "ok"}, ""},
		{"shared ID preserves separate planner arguments", plans, []evidence{{id: "plan-b", path: "c"}, {id: "plan-a", path: "a"}}, []string{"plan-a", "plan-b"}, []string{"plan-b", "plan-a"}, ""},
		// A filtered Hook cannot establish the permutation. A hidden input
		// fingerprint must not recover the former positional associations.
		{"masked hook and unobserved neighbor", []evidence{{path: "a"}, {path: "b"}}, []evidence{{id: "native", path: "a"}, {}}, []string{"", ""}, nil, "masked"},
		{"masked aligned shared IDs", plans, []evidence{{id: "plan-a", path: "a"}, {id: "plan-b", path: "b"}}, []string{"plan-a", "plan-b"}, []string{"plan-a", "plan-b"}, "masked"},
		{"hidden arguments", plans, reversed, []string{"plan-a", "plan-b"}, nil, "disabled"},
		{"masked arguments", plans, reversed, []string{"plan-a", "plan-b"}, nil, "masked"},
		{"legacy journal without original evidence", plans, reversed, []string{"plan-a", "plan-b"}, nil, "legacy"},
		{"both lists lack IDs", []evidence{{path: "a"}, {path: "b"}}, reversed, []string{"1:0", "1:1"}, []string{"1:1", "1:0"}, ""},
		{"masked conflict", plans, []evidence{{path: "a"}, {path: "c"}}, []string{"plan-a", "plan-b"}, nil, "masked"},
		{"clipped conflict", plans, []evidence{{path: "a"}, {path: "c"}}, []string{"plan-a", "plan-b"}, nil, "clipped"},
		{"clipped journal", plans, reversed, []string{"plan-a", "plan-b"}, nil, "clipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			cfgPath := filepath.Join(h.home, agentfiles.RootDirectoryName, "config.json")
			prefix := "/sample/"
			switch tc.variant {
			case "disabled":
				writeFixture(t, cfgPath, []byte(`{"privacy":{"defaults":{"categories":{"toolArguments":false}}}}`))
			case "masked":
				writeFixture(t, cfgPath, []byte(`{"privacy":{"defaults":{"rules":[{"id":"hide-path","fieldPath":"gen_ai.tool.call.arguments.Path","action":"mask"}]}}}`))
			case "clipped":
				prefix += strings.Repeat("x", maxJournalText)
			}
			var specs []toolSpec
			var wantParts []any
			for i, p := range tc.plans {
				spec := toolSpec{ID: p.id, Name: firstText(p.name, "read_file")}
				part := map[string]any{"type": "tool_call", "name": spec.Name}
				if p.path != "" {
					args := map[string]any{"Path": prefix + p.path}
					if i == 0 {
						switch tc.variant {
						case "partial":
							args["limit"] = "10"
						case "integer", "encoded":
							args["offset"] = json.Number("9007199254740993")
						}
					}
					spec.Args, part["arguments"] = args, args
					if i == 0 && tc.variant == "encoded" {
						b, _ := json.Marshal(args)
						spec.Args = string(b)
					}
					if i == 0 && tc.variant == "malformed" {
						spec.Args = "{"
						delete(part, "arguments")
					}
				}
				specs = append(specs, spec)
				if tc.variant == "masked" {
					part["arguments"] = map[string]any{"Path": "[REDACTED]"}
				}
				if tc.requests[i] != "" {
					part["id"] = tc.requests[i]
				}
				wantParts = append(wantParts, part)
			}
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			steps := []map[string]any{baseUser("Read the fixtures."), basePlanner(1, "DONE", map[string]any{"tool_calls": specs})}
			if tc.variant == "truncated" {
				steps[1]["truncated_fields"] = []string{"tool_calls[0].args"}
			}
			var wantInput []any
			for i, hk := range tc.hooks {
				step := i + 2
				result := fmt.Sprintf("execution-%d", i)
				steps = append(steps, map[string]any{"step_index": step, "status": "DONE", "type": "GENERIC", "content": result})
				for _, e := range []struct {
					event, label string
					offset       int
				}{{preToolUse, hk.path, 0}, {postToolUse, hk.post, 50}} {
					if e.label == "" {
						continue
					}
					args := map[string]any{"Path": prefix + e.label}
					if i == 0 && (tc.variant == "integer" || tc.variant == "encoded") {
						args["offset"] = json.Number("9007199254740992")
					}
					name := firstText(hk.name, "read_file")
					if name == "-" {
						name = ""
					}
					h.hook(t, path, e.event, step*100+e.offset, map[string]any{"stepIdx": step, "toolCall": toolSpec{ID: hk.id, Name: name, Args: args}})
				}
				if tc.results != nil && tc.results[i] != "" {
					part := map[string]any{"type": "tool_call_response", "id": tc.results[i], "response": result}
					wantInput = append(wantInput, map[string]any{"role": "tool", "name": "read_file", "parts": []any{part}})
				}
			}
			if tc.variant == "legacy" {
				// Recreate an older journal with only filtered arguments.
				events, err := h.store.events(fixtureSession, path)
				if err != nil || len(events) != 2 {
					t.Fatal("expected two journal entries")
				}
				var legacy bytes.Buffer
				for _, event := range events {
					body, err := json.Marshal(event)
					var fields map[string]json.RawMessage
					if err != nil || json.Unmarshal(body, &fields) != nil {
						t.Fatal("invalid journal entry")
					}
					delete(fields, "tool_args_exact")
					delete(fields, "tool_args_digest")
					if err := json.NewEncoder(&legacy).Encode(fields); err != nil {
						t.Fatal(err)
					}
				}
				writeFixture(t, h.store.journalPath(fixtureSession), legacy.Bytes())
			}
			writeSteps(t, path, append(steps, basePlanner(len(steps), "DONE", map[string]any{"content": "Done."}))...)
			if err := processJob(h.store, h.config, h.stop(t, path, 1000, "NO_TOOL_CALL"), RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			wire := r.snapshot()
			if len(wire) != 2 {
				t.Fatal("expected two signals")
			}
			spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
			if len(spans) < 4 || spans[1].Name != "llm" || spans[2].Name != "llm" {
				t.Fatal("expected two LLM spans")
			}
			wantOutput := []any{map[string]any{"role": "assistant", "parts": wantParts}}
			if tc.variant == "disabled" {
				wantOutput = nil
			}
			for _, check := range []struct {
				index int
				side  string
				want  []any
			}{{1, "output", wantOutput}, {2, "input", wantInput}} {
				attrs := spans[check.index].Attributes
				for _, key := range []string{"gen_ai." + check.side + ".messages", check.side + "_preview", "gtrace.observation." + check.side} {
					raw := stringAttr(attrs, key)
					var got []any
					decoder := json.NewDecoder(strings.NewReader(raw))
					decoder.UseNumber()
					if raw != "" && decoder.Decode(&got) != nil || !reflect.DeepEqual(got, check.want) {
						t.Errorf("incorrect order, arguments or identity in %s", key)
					}
				}
			}
			for _, body := range [][]byte{wire[0].body, wire[1].body} {
				if bytes.Contains(body, []byte("tool_args_digest")) {
					t.Error("local correlation metadata reached OTLP")
				}
			}
			if tc.variant == "masked" || tc.variant == "disabled" {
				journal, err := os.ReadFile(h.store.journalPath(fixtureSession))
				if err != nil {
					t.Fatal(err)
				}
				for _, data := range [][]byte{journal, wire[0].body, wire[1].body} {
					if bytes.Contains(data, []byte(prefix)) {
						t.Error("private path reached journal or upload")
					}
				}
			}
			if len(spans) != 4+len(wantInput) {
				t.Fatalf("got %d tool spans, want %d", len(spans)-4, len(wantInput))
			}
			next := 3
			for i, id := range tc.results {
				if id == "" {
					continue
				}
				attrs := spans[next].Attributes
				next++
				if stringAttr(attrs, "gen_ai.tool.call.id") != id || stringAttr(attrs, "gen_ai.tool.call.result") != fmt.Sprintf("execution-%d", i) ||
					stringAttr(attrs, "triggered_by.llm_span_id") != hex.EncodeToString(spans[1].SpanID) {
					t.Errorf("incorrect tool attribution at step %d", i+2)
				}
				if tc.variant == "" {
					wantPath := tc.hooks[i].path
					if wantPath == "" {
						wantPath = tc.plans[i].path
					}
					args := attribute(attrs, "gen_ai.tool.call.arguments").KVListValue
					if args == nil || stringAttr(args.Values, "Path") != prefix+wantPath {
						t.Errorf("incorrect executed arguments at step %d", i+2)
					}
				}
			}
		})
	}
}
