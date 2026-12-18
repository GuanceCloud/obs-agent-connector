package native

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

func nativePrivacyCollector(t *testing.T, config string) privacy.Collector {
	t.Helper()
	path := filepath.Join(t.TempDir(), "connector.json")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", path)
	return privacy.NewCollector(target.CLI, "full", 20000)
}

func TestLegacyMessageBodiesSurviveCopilotPrivacy(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		for _, unknown := range []bool{false, true} {
			t.Run(installedTarget+"/unknown="+strconvBool(unknown), func(t *testing.T) {
				input := []any{map[string]any{"role": "user", "content": "Actual original model input"}}
				output := []any{map[string]any{"role": "assistant", "content": "Actual original model output"}}
				if unknown {
					input = []any{map[string]any{"role": "user", "future_payload": map[string]any{"data": "Keep actual input"}}}
					output = []any{map[string]any{"role": "assistant", "refusal": "Keep actual refusal"}}
				}
				root := record(rootID, "", "invoke_agent", 100, 500)
				call := record(chatID, rootID, "chat", 200, 400)
				for _, r := range []*Record{&root, &call} {
					r.Attributes["gen_ai.input.messages"], r.Attributes["gen_ai.output.messages"] = input, output
				}
				call.Attributes["gen_ai.usage.input_tokens"], call.Attributes["gen_ai.usage.output_tokens"] = int64(13), int64(5)
				turn := normalizationTestTurn(t, []Record{root, call}, Options{Target: installedTarget, CaptureContent: "full", MaxChars: privacy.RawContent})
				FilterTurn(privacy.NewCollector(installedTarget, "full", 20000), &turn)
				if !reflect.DeepEqual(turn.InputMessages, input) || !reflect.DeepEqual(turn.OutputMessages, output) || !reflect.DeepEqual(turn.LLMCalls[0].InputMessages, input) || !reflect.DeepEqual(turn.LLMCalls[0].OutputMessages, output) {
					t.Fatalf("actual role/content or unknown body was dropped or reformatted: %#v", turn)
				}
				spans := (semantic.Builder{}).Build(turn)
				if spans[0].Attributes["gtrace.observation.input"] == nil || spans[0].Attributes["gtrace.observation.output"] == nil || turn.LLMCalls[0].Usage != (model.Usage{InputTokens: 13, OutputTokens: 5}) {
					t.Fatal("legacy adaptation lost root observations or changed actual model usage")
				}
			})
		}
	}
}

func strconvBool(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func legacyPrivacyTurn() model.Turn {
	return model.Turn{InputMessages: []any{
		map[string]any{"role": "user", "content": "forbidden-input"},
		map[string]any{"role": "system", "content": "forbidden-system"},
		map[string]any{"role": "tool", "content": "forbidden-results"},
	}, OutputMessages: []any{map[string]any{"role": "assistant", "content": []any{
		map[string]any{"type": "text", "text": "forbidden-assistant"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "forbidden-image"}},
		map[string]any{"type": "tool_call_response", "response": "forbidden-results"},
	}, "tool_calls": []any{map[string]any{"id": "call-1", "type": "function", "function": map[string]any{"name": "task", "arguments": map[string]any{"data": "forbidden-arguments"}}}}}},
		InputPreview: "source", OutputPreview: "source"}
}

func TestLegacyPrivacyHonorsIndependentCategories(t *testing.T) {
	for _, tc := range []struct{ category, forbidden string }{
		{"userInput", "forbidden-input"}, {"assistantOutput", "forbidden-assistant"},
		{"systemInstructions", "forbidden-system"}, {"toolArguments", "forbidden-arguments"},
		{"toolResults", "forbidden-results"}, {"attachments", "forbidden-image"},
	} {
		t.Run(tc.category, func(t *testing.T) {
			collector := nativePrivacyCollector(t, `{"privacy":{"defaults":{"categories":{"`+tc.category+`":false}}}}`)
			turn := legacyPrivacyTurn()
			FilterTurn(collector, &turn)
			body, _ := json.Marshal(turn)
			if strings.Contains(string(body), tc.forbidden) {
				t.Fatalf("disabled %s content escaped through a legacy body or preview: %s", tc.category, body)
			}
			if tc.category == "assistantOutput" && !strings.Contains(string(body), "forbidden-arguments") {
				t.Fatal("disabling ordinary assistant text incorrectly discarded independently enabled tool arguments")
			}
		})
	}
}

func TestLegacyPrivacyAppliesOriginalAndCanonicalPathsOnce(t *testing.T) {
	collector := nativePrivacyCollector(t, `{"privacy":{"defaults":{"rules":[
		{"id":"input","fieldPath":"gen_ai.input.messages.0.content","pattern":"secret-input","action":"replace","replacement":"[INPUT]"},
		{"id":"source-args","fieldPath":"gen_ai.output.messages.0.tool_calls.0.function.arguments.private","action":"drop"},
		{"id":"canonical-args","fieldPath":"gen_ai.tool.call.arguments.canonical","action":"drop"},
		{"id":"canonical-result","fieldPath":"gen_ai.tool.call.result","pattern":"sensitive-result","action":"replace","replacement":"[RESULT]"},
		{"id":"preview","fieldPath":"output_preview","pattern":"visible","action":"replace","replacement":"preview-only"},
		{"id":"once","pattern":"once","action":"replace","replacement":"once-safe"}
	]}}}`)
	turn := model.Turn{InputMessages: []any{map[string]any{"role": "user", "content": "secret-input once"}},
		OutputMessages: []any{
			map[string]any{"role": "assistant", "content": "visible once", "tool_calls": []any{map[string]any{"function": map[string]any{"name": "task", "arguments": map[string]any{"private": "drop-source", "canonical": "drop-alias", "number": json.Number("2")}}}}},
			map[string]any{"role": "tool", "content": "sensitive-result"},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_call_response", "response": "sensitive-result"}}},
		}, InputPreview: "secret-input once", OutputPreview: "source"}
	FilterTurn(collector, &turn)
	body, _ := json.Marshal(turn)
	for _, forbidden := range []string{"secret-input", "drop-source", "drop-alias", "sensitive-result", "once-safe-safe"} {
		if strings.Contains(string(body), forbidden) {
			t.Fatalf("source/alias rule was skipped or redaction repeated for %q: %s", forbidden, body)
		}
	}
	if !strings.Contains(string(body), `"number":2`) || !strings.Contains(turn.OutputPreview, "preview-only") || !strings.Contains(string(body), "[RESULT]") {
		t.Fatalf("argument types, result alias or preview-specific rule lost: %s", body)
	}
}

func TestMixedLegacyAndPartsPreserveCollidingSourceMetadata(t *testing.T) {
	const marker = "_obs_copilot_message_index"
	messages := []any{
		map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": "parts input"}}, marker + "_": "original suffix"},
		map[string]any{"role": "user", "content": "legacy input", marker: nil},
	}
	before, _ := json.Marshal(messages)
	turn := model.Turn{InputMessages: messages, InputPreview: "source"}
	FilterTurn(privacy.NewCollector(target.CLI, "full", 20000), &turn)
	if !reflect.DeepEqual(turn.InputMessages, messages) {
		t.Fatalf("temporary message identity changed source metadata or ordering: %#v", turn.InputMessages)
	}
	after, _ := json.Marshal(messages)
	if string(before) != string(after) {
		t.Fatal("privacy bridge mutated the native source")
	}
}

func TestLegacyPrivacyRedactsAcrossTextParts(t *testing.T) {
	const secret = "aaaaaaaaaaaa-bbbbbbbbbbbbbbbbbbbb"
	turn := model.Turn{InputMessages: []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "Bearer"}, map[string]any{"type": "text", "text": secret},
	}}}, InputPreview: "source"}
	FilterTurn(privacy.NewCollector(target.CLI, "full", 20000), &turn)
	body, _ := json.Marshal(turn)
	if strings.Contains(string(body), secret) || !strings.Contains(string(body), "[REDACTED]") {
		t.Fatalf("credential split across text parts escaped: %s", body)
	}
}

func TestNativePartsPrivacyRemainsUnchanged(t *testing.T) {
	records := normalizationTestRecords(normalizationTestMessage("Synthetic input"))
	records[1].Attributes["gen_ai.input.messages"] = normalizationTestMessage("Synthetic original model input")
	first := normalizationTestTurn(t, records, Options{Target: target.CLI, CaptureContent: "full", MaxChars: privacy.RawContent})
	second := normalizationTestTurn(t, records, Options{Target: target.CLI, CaptureContent: "full", MaxChars: privacy.RawContent})
	collector := privacy.NewCollector(target.CLI, "full", 20000)
	found := FilterTurn(collector, &first)
	control := collector.FilterTurn(&second)
	if !reflect.DeepEqual(first, second) || !reflect.DeepEqual(found, control) {
		t.Fatal("native parts messages changed their shared privacy behavior")
	}
}

func TestLegacyPrivacyPreservesActualNullsAndEmptyContainers(t *testing.T) {
	message := []any{map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
		"id": "call-1", "function": map[string]any{"name": "task", "arguments": map[string]any{
			"number": json.Number("9007199254740993"), "flag": false, "optional": nil,
			"items": []any{json.Number("1"), nil, map[string]any{}, []any{}},
		}},
	}}}}
	turn := model.Turn{OutputMessages: message, OutputPreview: "source", LLMCalls: []model.LLMCall{{OutputMessages: message, OutputPreview: "source"}}}
	FilterTurn(privacy.NewCollector(target.CLI, "full", 20000), &turn)
	if !reflect.DeepEqual(turn.OutputMessages, message) || !reflect.DeepEqual(turn.LLMCalls[0].OutputMessages, message) {
		t.Fatalf("actual null, boolean, number or empty container changed under default privacy: %#v", turn)
	}
}

func TestLegacyJSONArgumentsAndResultsUseTheirOwnPrivacyCategory(t *testing.T) {
	collector := nativePrivacyCollector(t, `{"privacy":{"defaults":{"rules":[{"id":"once","pattern":"once","action":"replace","replacement":"once-safe"}]}}}`)
	turn := model.Turn{OutputMessages: []any{
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"function": map[string]any{"name": "task", "arguments": `{"password":"synthetic-private-value","label":"once","count":2}`}}}},
		map[string]any{"role": "tool", "content": `{"password":"synthetic-result-value","label":"once","count":2}`},
	}, OutputPreview: "source"}
	FilterTurn(collector, &turn)
	body, _ := json.Marshal(turn)
	if strings.Contains(string(body), "synthetic-private-value") || strings.Contains(string(body), "synthetic-result-value") || strings.Contains(string(body), "once-safe-safe") || strings.Contains(string(body), legacyJSONPlaceholder) {
		t.Fatalf("JSON category privacy leaked content, repeated edits or exposed a placeholder: %s", body)
	}
	if !strings.Contains(string(body), "once-safe") || !strings.Contains(string(body), "[REDACTED]") {
		t.Fatalf("JSON source was discarded rather than safely filtered: %s", body)
	}
	// An ancestor drop must not restore even a safely filtered child.
	collector = nativePrivacyCollector(t, `{"privacy":{"defaults":{"rules":[{"id":"drop","fieldPath":"gen_ai.output.messages.0.tool_calls","action":"drop"}]}}}`)
	turn = model.Turn{OutputMessages: []any{map[string]any{"role": "assistant", "content": "allowed", "tool_calls": []any{map[string]any{"function": map[string]any{"name": "task", "arguments": `{"label":"must-stay-dropped"}`}}}}}, OutputPreview: "source"}
	FilterTurn(collector, &turn)
	body, _ = json.Marshal(turn)
	if strings.Contains(string(body), "must-stay-dropped") || strings.Contains(string(body), legacyJSONPlaceholder) {
		t.Fatalf("a censored ancestor was restored by JSON handling: %s", body)
	}
	// Rules addressing argument children can alter the temporary placeholder.
	// That still must not expose internal keys or restore a censored subtree.
	collector = nativePrivacyCollector(t, `{"privacy":{"defaults":{"rules":[{"id":"mask","fieldPath":"gen_ai.output.messages.0.tool_calls.0.function.arguments.*","action":"mask"}]}}}`)
	turn = model.Turn{OutputMessages: []any{map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"function": map[string]any{"name": "task", "arguments": `{"label":"hidden"}`}}}}}, OutputPreview: "source"}
	FilterTurn(collector, &turn)
	body, _ = json.Marshal(turn)
	if strings.Contains(string(body), "hidden") || strings.Contains(string(body), legacyJSONPlaceholder) {
		t.Fatalf("partially censored JSON protection exposed a source or marker: %s", body)
	}
}

func TestLegacyJSONCredentialsAreMaskedWithoutConfiguredRules(t *testing.T) {
	collector := privacy.Collector{Policy: privacy.Policy{}, Mode: "full", MaxChars: 20000}
	turn := model.Turn{OutputMessages: []any{
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"function": map[string]any{"name": "task", "arguments": `{"password":"default-private-argument","count":2}`}}}},
		map[string]any{"role": "tool", "content": `{"password":"default-private-result","count":2}`},
	}, OutputPreview: "source"}
	FilterTurn(collector, &turn)
	body, _ := json.Marshal(turn)
	if strings.Contains(string(body), "default-private") || strings.Contains(string(body), legacyJSONPlaceholder) || !strings.Contains(string(body), "[REDACTED]") {
		t.Fatalf("built-in credential rules did not filter decoded legacy JSON: %s", body)
	}
}

func TestLegacyJSONPrivacyKeepsUntouchedTextRepresentation(t *testing.T) {
	const source = " { \"items\": [ 1, null, false, {}, [] ], \"count\": 9007199254740993 } "
	message := []any{map[string]any{"role": "assistant", "content": nil,
		"future_payload": map[string]any{legacyJSONPlaceholder: true},
		"tool_calls":     []any{map[string]any{"function": map[string]any{"name": "task", "arguments": source}}},
	}}
	turn := model.Turn{OutputMessages: message, OutputPreview: "source"}
	FilterTurn(privacy.NewCollector(target.CLI, "full", 20000), &turn)
	if !reflect.DeepEqual(turn.OutputMessages, message) {
		t.Fatalf("untouched JSON text, nulls or a legitimate marker-like source property changed: %#v", turn.OutputMessages)
	}
}
