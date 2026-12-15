package antigravity

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func TestLLMPreviewFieldPolicy(t *testing.T) {
	// Independently vary all four content categories and both preview rules.
	for mask := 0; mask < 64; mask++ {
		user, assistant := mask&1 != 0, mask&2 != 0
		args, results := mask&4 != 0, mask&8 != 0
		dropIn, dropOut := mask&16 != 0, mask&32 != 0
		name := fmt.Sprintf("user=%t/assistant=%t/args=%t/results=%t/dropInput=%t/dropOutput=%t",
			user, assistant, args, results, dropIn, dropOut)
		t.Run(name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			rules := []map[string]string{}
			for field, drop := range map[string]bool{"input_preview": dropIn, "output_preview": dropOut} {
				if drop {
					rules = append(rules, map[string]string{"id": "drop-" + field, "fieldPath": field, "action": "drop"})
				}
			}
			categories := map[string]bool{"userInput": user, "assistantOutput": assistant, "toolArguments": args, "toolResults": results}
			writeJSONFixture(t, filepath.Join(h.home, agentfiles.RootDirectoryName, "config.json"),
				map[string]any{"privacy": map[string]any{"defaults": map[string]any{"categories": categories, "rules": rules}}})
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			request := func(id string) []toolSpec {
				return []toolSpec{{ID: id, Name: "read_file", Args: map[string]any{"Path": "/sample/" + id}}}
			}
			writeSteps(t, path, baseUser("Read the pair."),
				basePlanner(1, "DONE", map[string]any{"tool_calls": request("a")}),
				map[string]any{"step_index": 2, "type": "GENERIC", "status": "DONE", "content": "result-a"},
				basePlanner(3, "DONE", map[string]any{"content": "Next file.", "tool_calls": request("b")}),
				map[string]any{"step_index": 4, "type": "GENERIC", "status": "DONE", "content": "result-b"},
				basePlanner(5, "DONE", map[string]any{"content": "Finished."}),
			)
			if err := processJob(h.store, h.config, h.stop(t, path, 1000, "NO_TOOL_CALL"), RunOptions{SkipWait: true}); err != nil {
				t.Fatal(err)
			}
			wire := r.snapshot()
			if len(wire) != 2 {
				t.Fatal("expected both signals")
			}
			spans := traceRequest(t, wire[0]).ResourceSpans[0].ScopeSpans[0].Spans
			if len(spans) != 7 || spans[1].Name != "llm" || spans[2].Name != "llm" || spans[3].Name != "llm" {
				t.Fatal("expected three LLMs and two tools")
			}
			for marker, enabled := range map[string]bool{"Read the pair.": user, "Next file.": assistant, "/sample/": args, "result-a": results} {
				if bytes.Contains(wire[0].body, []byte(marker)) != enabled || bytes.Contains(wire[1].body, []byte(marker)) {
					t.Error("unexpected category visibility in OTLP")
				}
			}
			check := func(index int, side string, drop bool, messages string) {
				t.Helper()
				attrs := spans[index].Attributes
				if stringAttr(attrs, "gen_ai."+side+".messages") != messages {
					t.Errorf("unexpected structured LLM %d %s", index, side)
				}
				for _, key := range []string{side + "_preview", "gtrace.observation." + side} {
					if drop || messages == "" {
						for _, pair := range attrs {
							if pair.Key == key {
								t.Errorf("LLM %d retained forbidden %s", index, key)
							}
						}
					} else if stringAttr(attrs, key) != messages {
						t.Errorf("LLM %d %s must preserve allowed parts", index, key)
					}
				}
			}
			for i, id := range []string{"a", "b"} {
				var parts []string
				if i == 1 && assistant {
					parts = append(parts, `{"content":"Next file.","type":"text"}`)
				}
				if args {
					parts = append(parts, fmt.Sprintf(`{"arguments":{"Path":"/sample/%s"},"id":"%s","name":"read_file","type":"tool_call"}`, id, id))
				}
				var output, input string
				if len(parts) != 0 {
					output = `[{"parts":[` + strings.Join(parts, ",") + `],"role":"assistant"}]`
				}
				if results {
					input = fmt.Sprintf(`[{"name":"read_file","parts":[{"id":"%s","response":"result-%s","type":"tool_call_response"}],"role":"tool"}]`, id, id)
				}
				check(i+1, "output", dropOut, output)
				check(i+2, "input", dropIn, input)
			}
		})
	}
}
