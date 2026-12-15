package privacy

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

func TestQueuedStructuredPreviewFieldRules(t *testing.T) {
	// DCode uses full history for input and only the assistant parts for output.
	input := []any{
		map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": "hidden prompt"}}},
		map[string]any{"role": "tool", "parts": []any{map[string]any{"type": "tool_call_response", "response": "fixture result"}}},
	}
	parts := []any{
		map[string]any{"type": "text", "content": "hidden answer"},
		map[string]any{"type": "tool_call", "arguments": map[string]any{"cmd": "fixture command"}},
	}
	wantInput := []any{map[string]any{"role": "tool", "parts": []any{
		map[string]any{"type": "tool_call_response", "response": "fixture-safe result"},
	}}}
	wantOutput := []any{map[string]any{"role": "assistant", "parts": []any{
		map[string]any{"type": "tool_call", "arguments": map[string]any{"cmd": "fixture-safe command"}},
	}}}
	for _, tc := range []struct {
		name, rules, inputPreview, outputPreview string
	}{
		{"drop", `{"id":"in","fieldPath":"input_preview","action":"drop"},
			{"id":"out","fieldPath":"output_preview","action":"drop"}`, "", ""},
		{"edit after filtering", `{"id":"in","fieldPath":"input_preview","pattern":"result","action":"mask"},
			{"id":"out","fieldPath":"output_preview","pattern":"command","action":"replace","replacement":"edited"}`,
			`[{"parts":[{"response":"fixture-safe [REDACTED]","type":"tool_call_response"}],"role":"tool"}]`,
			`[{"arguments":{"cmd":"fixture-safe edited"},"type":"tool_call"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testCollector(t, `{"privacy":{"defaults":{"categories":{"userInput":false,"assistantOutput":false},
				"rules":[{"id":"source","pattern":"fixture","action":"replace","replacement":"fixture-safe"},`+tc.rules+`]}}}`)
			turn := model.Turn{LLMCalls: []model.LLMCall{{
				InputMessages: input, InputPreview: CapturePreview(input, RawContent),
				OutputMessages: []any{map[string]any{"role": "assistant", "parts": parts}},
				OutputPreview:  CapturePreview(parts, RawContent),
			}}}
			var queue QueuedTurn
			queue.Protect(c, &turn)
			data, err := json.Marshal(queue)
			if err != nil {
				t.Fatal(err)
			}
			var retry QueuedTurn
			if err := json.Unmarshal(data, &retry); err != nil {
				t.Fatal(err)
			}
			retry.Current(c, &turn)
			call := turn.LLMCalls[0]
			if !reflect.DeepEqual(call.InputMessages, wantInput) || !reflect.DeepEqual(call.OutputMessages, wantOutput) {
				t.Error("expected only tool content with the source rule applied once")
			}
			if call.InputPreview != tc.inputPreview || call.OutputPreview != tc.outputPreview {
				t.Error("derived previews did not honor their field rules")
			}
		})
	}
}

func TestLegacyQueuedPreviewRules(t *testing.T) {
	const (
		bothOff = `{"userInput":false,"assistantOutput":false}`
		dropIn  = `{"id":"in","fieldPath":"input_preview","action":"drop"}`
		dropOut = `{"id":"out","fieldPath":"output_preview","action":"drop"}`
	)
	snapshot := func(input, output string) model.Turn {
		return model.Turn{
			InputPreview: input, OutputPreview: output,
			LLMCalls: []model.LLMCall{{
				InputPreview: input, OutputPreview: output,
				InputMessages: "allowed history", OutputMessages: "allowed requests",
				ExtraAttributes: map[string]any{"dcode.input.messages": "allowed structured history"},
			}},
			AssistantOutputs: []model.AssistantOutput{{OutputPreview: output}},
			ToolCalls:        []model.ToolCall{{Arguments: "args", Result: "result", InputPreview: "tool in", OutputPreview: "tool out"}},
		}
	}
	for _, tc := range []struct {
		name, categories, rules, input, output string
	}{
		{"input", bothOff, dropIn, "", "out"},
		{"output", bothOff, dropOut, "in", ""},
		{"both", bothOff, dropIn + "," + dropOut, "", ""},
		{"no rules", bothOff, "", "in", "out"},
		{"other selectors", bothOff, `{"id":"global","pattern":"fixture","action":"mask"},
			{"id":"disabled","fieldPath":"input_preview","enabled":false,"action":"drop"},
			{"id":"explicit","fieldPath":"output_preview","action":"keep"}`, "in", "out"},
		{"original shape unavailable", bothOff, `{"id":"in","fieldPath":"input_preview","pattern":"tool_call","action":"mask"}`, "", "out"},
		{"already filtered input", `{"assistantOutput":false}`, `{"id":"any","fieldPath":"*","action":"replace","replacement":"safe"}`, "in", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testCollector(t, `{"privacy":{"defaults":{"categories":`+tc.categories+`,"rules":[`+tc.rules+`]}}}`)
			findings := TurnFindings{{{RuleID: "retained", Category: ToolResults, FieldPath: Result}}}
			legacy := QueuedTurn{PrivacyRevision: c.Revision(), PrivacyFindings: findings}
			turn := snapshot("in", "out")
			for attempt := 0; attempt < 2; attempt++ {
				if !reflect.DeepEqual(legacy.Current(c, &turn), findings) || !reflect.DeepEqual(turn, snapshot(tc.input, tc.output)) {
					t.Fatalf("unexpected legacy preview, content or findings on attempt %d", attempt)
				}
			}
		})
	}
}
