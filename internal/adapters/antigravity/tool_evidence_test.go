package antigravity

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

// The original inputs of each pair are distinguishable. The policy may make the
// journal entries indistinguishable. Neither that equality nor a stale policy
// is evidence for attaching an execution to a request.
func TestProtectedToolArgumentEvidence(t *testing.T) {
	const (
		off     = `{"categories":{"toolArguments":false}}`
		drop    = `{"rules":[{"id":"omit","fieldPath":"gen_ai.tool.call.arguments","action":"drop"}]}`
		nested  = `{"rules":[{"id":"omit","fieldPath":"gen_ai.tool.call.arguments.options.pin","action":"drop"}]}`
		mask    = `{"rules":[{"id":"mask","fieldPath":"gen_ai.tool.call.arguments.path","action":"mask"}]}`
		replace = `{"rules":[{"id":"edit","fieldPath":"gen_ai.tool.call.arguments.path","action":"replace","replacement":"fixed"}]}`
	)
	for _, tc := range []struct {
		name, mode, initial, replay, kind string
		shared, match                     bool
	}{
		{"none", "none", "", "", "", false, false},
		{"disabled", "preview", off, "", "", false, false},
		{"disabled boolean", "preview", off, "", "boolean", false, false},
		{"whole drop", "preview", drop, "", "", false, false},
		{"nested drop", "preview", nested, "", "pin", false, false},
		{"credential key", "preview", "", "", "key", false, false},
		{"mask", "preview", mask, "", "", false, false},
		{"replace", "full", replace, "", "", false, false},
		{"replace including literal replacement", "preview", replace, "", "literal", false, false},
		{"journal clipping", "full", "", "", "long", false, false},
		{"oversized journal entry", "full", "", "", "oversized", false, false},
		{"malformed disabled", "preview", off, "", "broken", false, false},
		{"policy tightened", "preview", "", mask, "", false, false},
		{"policy relaxed", "preview", mask, "{}", "", false, false},
		{"different revision still allows paths", "preview", "", `{"categories":{"assistantOutput":false}}`, "", false, false},
		{"allowed", "preview", "", "", "", false, true},
		{"allowed boolean", "full", "", "", "boolean", false, true},
		{"one independent pair", "preview", mask, "", "", true, false},
		{"changed policy with independent pair", "preview", "", off, "", true, false},
		{"legacy digest ignored", "preview", "", "", "legacy", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, map[string]any{"captureContent": tc.mode})
			configure := func(policy string) {
				if policy != "" {
					writeFixture(t, filepath.Join(h.home, agentfiles.RootDirectoryName, "config.json"), []byte(`{"privacy":{"defaults":`+policy+`}}`))
				}
			}
			configure(tc.initial)
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			args := func(label string) any {
				value := "fixture-private-" + label
				switch tc.kind {
				case "boolean":
					return map[string]any{"confirm": label == "b"}
				case "pin":
					return map[string]any{"options": map[string]any{"pin": value}}
				case "key":
					return map[string]any{"api_key": value}
				case "literal":
					if label == "a" {
						value = "fixed"
					}
				case "long":
					value = strings.Repeat("x", maxJournalText) + value
				case "oversized":
					return map[string]any{"path": value, "blocks": strings.Split(strings.Repeat(strings.Repeat("z", 1800)+" ", 20), " ")}
				case "broken":
					return "{" + value
				}
				return map[string]any{"path": value}
			}
			a, b := toolSpec{Name: "read_file", ID: "pa", Args: args("a")}, toolSpec{Name: "read_file", ID: "pb", Args: args("b")}
			writeSteps(t, path, baseUser("Run two checks."), basePlanner(1, "DONE", map[string]any{"tool_calls": []toolSpec{a, b}}),
				map[string]any{"type": "GENERIC", "status": "DONE", "step_index": 2, "content": "execution-b"},
				map[string]any{"type": "GENERIC", "status": "DONE", "step_index": 3, "content": "execution-a"},
				basePlanner(4, "DONE", map[string]any{"content": "Done."}))
			for i, hook := range []toolSpec{b, a} {
				if !tc.shared || i != 0 {
					hook.ID = ""
				}
				for j, event := range []string{preToolUse, postToolUse} {
					h.hook(t, path, event, 200+i*100+j*25, map[string]any{"stepIdx": i + 2, "toolCall": hook})
				}
			}
			journalPath := h.store.journalPath(fixtureSession)
			journal, err := os.ReadFile(journalPath)
			if err != nil {
				t.Fatal(err)
			}
			var entries []map[string]any
			for _, line := range bytes.Split(journal, []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				var e map[string]any
				if json.Unmarshal(line, &e) != nil {
					t.Fatal("invalid journal entry")
				}
				delete(e, "at")
				delete(e, "step")
				entries = append(entries, e)
			}
			if len(entries) != 4 {
				t.Fatal("expected both hooks for both steps")
			}
			allowed := tc.initial == "" && tc.mode != "none" && tc.kind != "key" && tc.kind != "long" && tc.kind != "oversized"
			if !allowed {
				if bytes.Contains(journal, []byte("fixture-private-")) || bytes.Contains(journal, []byte("confirm")) || bytes.Contains(journal, []byte("tool_args_exact")) {
					t.Error("journal retained disallowed input or marked it exact")
				}
				if !tc.shared && (!reflect.DeepEqual(entries[0], entries[2]) || !reflect.DeepEqual(entries[1], entries[3])) {
					t.Error("protected journal entries still distinguish the two hidden values")
				}
			}
			if tc.kind == "legacy" {
				// Model an older file with a correct pre-filter digest and no
				// evidence that the stored arguments were unmodified.
				var old bytes.Buffer
				for i, e := range entries {
					e["step"], e["at"] = 2+i/2, fixtureTime.UnixNano()+int64(200+i*25)*1000000
					delete(e, "tool_args_exact")
					body, _ := json.Marshal([]toolSpec{b, a}[i/2].Args)
					e["tool_args_digest"] = digest(fixtureSession + "\x00" + string(body))
					if err := json.NewEncoder(&old).Encode(e); err != nil {
						t.Fatal(err)
					}
				}
				writeFixture(t, journalPath, old.Bytes())
			}
			configure(tc.replay)
			id := h.stop(t, path, 1000, "NO_TOOL_CALL")
			if err := processJob(h.store, h.config, id, RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			wire := r.snapshot()
			if len(wire) != 2 {
				t.Fatal("expected trace and metrics")
			}
			_ = metricRequest(t, wire[1])
			log, err := os.ReadFile(h.config.LogFile)
			if err != nil {
				t.Fatal(err)
			}
			for _, data := range [][]byte{journal, log, wire[0].body, wire[1].body} {
				if bytes.Contains(data, []byte("tool_args_digest")) {
					t.Error("pre-filter argument digest retained")
				}
				for _, spec := range []toolSpec{a, b} {
					raw, _ := json.Marshal(spec.Args)
					if bytes.Contains(data, []byte(digest(fixtureSession+"\x00"+string(raw)))) {
						t.Error("raw-argument fingerprint retained")
					}
				}
			}
			if bytes.Contains(log, []byte("fixture-private-")) || bytes.Contains(wire[1].body, []byte("fixture-private-")) {
				t.Error("private marker escaped to diagnostics or metrics")
			}
			if (!allowed && tc.replay != "{}" && tc.kind != "long" && tc.kind != "oversized" || tc.replay == off || tc.replay == mask) &&
				(bytes.Contains(wire[0].body, []byte("fixture-private-")) || bytes.Contains(wire[0].body, []byte("confirm"))) {
				t.Error("forbidden input exported")
			}
			spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
			var ids []string
			var replies []any
			for _, s := range spans {
				if s.Name == "tool:read_file" {
					id := stringAttr(s.Attributes, "gen_ai.tool.call.id")
					ids = append(ids, id)
					if stringAttr(s.Attributes, "gen_ai.tool.call.result") != "execution-"+strings.TrimPrefix(id, "p") {
						t.Error("wrong tool response")
					}
				}
			}
			var want []string
			if tc.match {
				want = []string{"pb", "pa"}
			} else if tc.shared {
				want = []string{"pb"}
			}
			if !reflect.DeepEqual(ids, want) {
				t.Errorf("got tool IDs %v, want %v", ids, want)
			}
			for _, id := range want {
				replies = append(replies, map[string]any{"role": "tool", "name": "read_file", "parts": []any{map[string]any{"type": "tool_call_response", "id": id, "response": "execution-" + strings.TrimPrefix(id, "p")}}})
			}
			for _, key := range []string{"gen_ai.input.messages", "input_preview", "gtrace.observation.input"} {
				v := attribute(spans[2].Attributes, key).StringValue
				var got []any
				if v != nil && json.Unmarshal([]byte(*v), &got) != nil || !reflect.DeepEqual(got, replies) || replies == nil && v != nil {
					t.Errorf("incorrect response evidence in %s", key)
				}
			}
			if tc.kind == "pin" || tc.kind == "key" || tc.initial == mask || tc.initial == replace || tc.match {
				output := stringAttr(spans[1].Attributes, "gen_ai.output.messages")
				if strings.Index(output, `"id":"pa"`) < 0 || strings.Index(output, `"id":"pb"`) < strings.Index(output, `"id":"pa"`) {
					t.Error("lost planner request order or IDs")
				}
			}
		})
	}
}
