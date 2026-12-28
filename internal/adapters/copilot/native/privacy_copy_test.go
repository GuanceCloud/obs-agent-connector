package native

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

func privacyCopyTurn(installedTarget string, mixed bool) model.Turn {
	messages := func(role, text string) []any {
		result := []any{map[string]any{
			"role": role, "content": text,
			"future_payload": map[string]any{"number": json.Number("9007199254740993"), "flag": false},
		}}
		if mixed {
			result = append(result, map[string]any{"role": role, "parts": []any{
				map[string]any{"type": "text", "content": text + " parts"},
			}})
		}
		return result
	}
	input, output := messages("user", "Root task"), messages("assistant", "Root reply")
	turn := model.Turn{
		AgentRuntime: installedTarget, TraceID: "11111111111111111111111111111111", RootSpanID: "bbbbbbbbbbbbbbbb",
		InputMessages: input, OutputMessages: output,
		InputPreview: privacy.FormatPreview(input, 0), OutputPreview: privacy.FormatPreview(output, 0),
		Usage: model.Usage{InputTokens: 101, OutputTokens: 17},
		// Tool and skill findings sit between the LLM and assistant slots.
		ToolCalls: []model.ToolCall{{Name: "read"}, {Name: "skill", Skill: &model.SkillUse{Name: "fixture"}}},
	}
	for _, name := range []string{"First", "Second"} {
		input, output := messages("user", name+" model input"), messages("assistant", name+" model output")
		turn.LLMCalls = append(turn.LLMCalls, model.LLMCall{
			InputMessages: input, OutputMessages: output,
			InputPreview: privacy.FormatPreview(input, 0), OutputPreview: privacy.FormatPreview(output, 0),
			Usage: model.Usage{InputTokens: 101, OutputTokens: 17},
		})
		turn.AssistantOutputs = append(turn.AssistantOutputs, model.AssistantOutput{
			OutputMessages: output, OutputPreview: privacy.FormatPreview(output, 0),
		})
	}
	return turn
}

func assertPrivacyCopyBodies(t *testing.T, got, want model.Turn) {
	t.Helper()
	assert := func(label string, got, want any, preview, wantPreview string) {
		t.Helper()
		if !reflect.DeepEqual(got, want) || preview != wantPreview {
			t.Fatalf("%s body or preview changed: got %#v / %q, want %#v / %q", label, got, preview, want, wantPreview)
		}
	}
	assert("root input", got.InputMessages, want.InputMessages, got.InputPreview, want.InputPreview)
	assert("root output", got.OutputMessages, want.OutputMessages, got.OutputPreview, want.OutputPreview)
	for i := range want.LLMCalls {
		call, original := got.LLMCalls[i], want.LLMCalls[i]
		assert("LLM input", call.InputMessages, original.InputMessages, call.InputPreview, original.InputPreview)
		assert("LLM output", call.OutputMessages, original.OutputMessages, call.OutputPreview, original.OutputPreview)
		if call.Usage != original.Usage {
			t.Fatal("model usage changed during privacy filtering")
		}
	}
	for i := range want.AssistantOutputs {
		output, original := got.AssistantOutputs[i], want.AssistantOutputs[i]
		assert("assistant output", output.OutputMessages, original.OutputMessages, output.OutputPreview, original.OutputPreview)
	}
	if got.TraceID != want.TraceID || got.RootSpanID != want.RootSpanID || got.Usage != want.Usage {
		t.Fatal("native identity or actual usage changed during privacy filtering")
	}
	body, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "_obs_copilot_message_index") || strings.Contains(string(body), legacyJSONPlaceholder) {
		t.Fatal("temporary privacy scaffolding escaped into a body or preview")
	}
}

func TestCopilotPrivacyRestoresStableLLMAndAssistantSlots(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		for _, mixed := range []bool{false, true} {
			t.Run(installedTarget+"/mixed="+strconvBool(mixed), func(t *testing.T) {
				turn, want := privacyCopyTurn(installedTarget, mixed), privacyCopyTurn(installedTarget, mixed)
				FilterTurn(privacy.NewCollector(installedTarget, "full", 20000), &turn)
				assertPrivacyCopyBodies(t, turn, want)
			})
		}
	}
}

func TestCopilotPrivacyValueCopiesKeepTheirSourceUnchanged(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		t.Run(installedTarget, func(t *testing.T) {
			source, original := privacyCopyTurn(installedTarget, true), privacyCopyTurn(installedTarget, true)
			collectors := []privacy.Collector{
				privacy.NewCollector(installedTarget, "full", 20000),
				privacy.NewCollector(installedTarget, "none", 20000),
			}
			var outputs [8]model.Turn
			var group sync.WaitGroup
			for i := range outputs {
				group.Add(1)
				go func(index int) {
					defer group.Done()
					turn := source
					FilterTurn(collectors[index%len(collectors)], &turn)
					outputs[index] = turn
				}(i)
			}
			group.Wait()
			if !reflect.DeepEqual(source, original) {
				t.Fatal("filtering value copies mutated the normalized source turn")
			}
			for i, output := range outputs {
				if i%len(collectors) == 0 {
					assertPrivacyCopyBodies(t, output, original)
					continue
				}
				if output.InputMessages != nil || output.OutputMessages != nil || output.InputPreview != "" || output.OutputPreview != "" {
					t.Fatal("a capture-disabled copy regained root content from another exporter")
				}
				for _, call := range output.LLMCalls {
					if call.InputMessages != nil || call.OutputMessages != nil || call.InputPreview != "" || call.OutputPreview != "" {
						t.Fatal("a capture-disabled copy regained LLM content from another exporter")
					}
				}
				for _, assistant := range output.AssistantOutputs {
					if assistant.OutputMessages != nil || assistant.OutputPreview != "" {
						t.Fatal("a capture-disabled copy regained assistant content from another exporter")
					}
				}
			}
		})
	}
}
