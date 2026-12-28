package native

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

func upstreamPrivacyRecords(layout string) []Record {
	root, call := record(rootID, "", "invoke_agent", 100, 500), record(chatID, rootID, "chat", 200, 400)
	container, textKey := "parts", "content"
	if layout != "parts" {
		container, textKey = "content", "text"
	}
	text := func() any { return map[string]any{"type": "text", textKey: "hidden-text"} }
	result := map[string]any{"type": "tool_call_response", "response": map[string]any{
		"value": "fixture result-marker", "count": json.Number("2"), "enabled": false, "password": "private-result-credential",
	}}
	arguments := map[string]any{"type": "tool_call", "arguments": map[string]any{
		"value": "fixture argument-marker", "count": json.Number("9007199254740993"), "enabled": false, "password": "private-argument-credential",
	}}
	input := []any{
		map[string]any{"role": "user", container: []any{text()}},
		map[string]any{"role": "tool", container: []any{result}},
		map[string]any{"role": "assistant", container: []any{arguments}},
	}
	output := []any{map[string]any{"role": "assistant", container: []any{text(), arguments}}}
	if layout == "mixed" {
		input = append(input, map[string]any{"role": "tool", "parts": []any{result}})
		output = append(output, map[string]any{"role": "assistant", "parts": []any{arguments}})
	}
	call.Attributes[privacy.InputMessages], call.Attributes[privacy.OutputMessages] = input, output
	call.Attributes["gen_ai.usage.input_tokens"], call.Attributes["gen_ai.usage.output_tokens"] = int64(101), int64(17)
	return []Record{root, call}
}

func TestCopilotUpstreamStructuredPreviewPolicies(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		for _, layout := range []string{"parts", "legacy", "mixed"} {
			for _, action := range []string{"mask", "drop"} {
				t.Run(installedTarget+"/"+layout+"/"+action, func(t *testing.T) {
					config := `{"privacy":{"defaults":{"categories":{"userInput":false,"assistantOutput":false},"rules":[
						{"id":"source","pattern":"fixture","action":"replace","replacement":"fixture-safe"},
						{"id":"preview-result","fieldPath":"input_preview","pattern":"result-marker","action":"` + action + `","riskType":"custom"},
						{"id":"preview-history","fieldPath":"input_preview","pattern":"argument-marker","action":"` + action + `","riskType":"custom"},
						{"id":"preview-arguments","fieldPath":"output_preview","pattern":"argument-marker","action":"` + action + `","riskType":"custom"},
						{"id":"hidden","pattern":"hidden-text","action":"keep","riskType":"custom"}
					]}}}`
					collector := nativePrivacyCollector(t, config)
					collector.Policy, _ = privacy.LoadPolicy("", installedTarget)
					records := upstreamPrivacyRecords(layout)
					turn := normalizationTestTurn(t, records, Options{Target: installedTarget, CaptureContent: "full", MaxChars: privacy.RawContent})
					found := FilterTurn(collector, &turn)
					call := turn.LLMCalls[0]
					input, _ := json.Marshal(call.InputMessages)
					output, _ := json.Marshal(call.OutputMessages)
					if !strings.Contains(string(input), "fixture-safe result-marker") || !strings.Contains(string(output), "fixture-safe argument-marker") {
						t.Fatal("independently enabled tool sources were dropped or global edits were repeated")
					}
					for _, body := range []string{string(input), string(output)} {
						if strings.Contains(body, "hidden-text") || strings.Contains(body, "private-") || strings.Contains(body, "fixture-safe-safe") || !strings.Contains(body, `"enabled":false`) {
							t.Fatalf("raw tool source privacy or scalar types changed: %s", body)
						}
					}
					if !strings.Contains(string(input), `"count":2`) || !strings.Contains(string(output), `"count":9007199254740993`) {
						t.Fatal("native numeric values changed while applying structured preview rules")
					}
					for _, preview := range []string{call.InputPreview, call.OutputPreview} {
						if action == "drop" {
							if preview != "" {
								t.Error("preview drop did not omit its derived field")
							}
						} else if !strings.Contains(preview, "[REDACTED]") || strings.Contains(preview, "-marker") || !strings.Contains(preview, "fixture-safe") {
							t.Errorf("allowed tool preview lost or preview-path rule skipped: %q", preview)
						}
					}
					got := map[string]privacy.Finding{}
					for _, finding := range found[1] {
						if finding.RuleID == "hidden" {
							t.Error("a disabled source category produced a risk finding")
						}
						if strings.HasPrefix(finding.RuleID, "preview-") {
							got[finding.RuleID] = finding
						}
					}
					want := map[string]privacy.Finding{
						"preview-result":    {RuleID: "preview-result", FieldPath: "input_preview", RiskType: "custom", Category: privacy.ToolResults},
						"preview-history":   {RuleID: "preview-history", FieldPath: "input_preview", RiskType: "custom", Category: privacy.ToolArguments},
						"preview-arguments": {RuleID: "preview-arguments", FieldPath: "output_preview", RiskType: "custom", Category: privacy.ToolArguments},
					}
					if !reflect.DeepEqual(got, want) {
						t.Errorf("preview risk category/path attribution = %#v, want %#v", got, want)
					}
					spans := (semantic.Builder{}).Build(turn)
					found.Attach(spans)
					decoded, err := wire.DecodeExportTraceServiceRequest(wire.EncodeExportTraceServiceRequest(otlp.SpansToProtoRequest(spans)))
					if err != nil {
						t.Fatal(err)
					}
					attrs := previewWireAttributes(decoded.ResourceSpans[0].ScopeSpans[0].Spans[1])
					if attrs["gtrace.risk.findings"].StringValue == nil || !strings.Contains(*attrs["gtrace.risk.findings"].StringValue, "preview-arguments") {
						t.Error("preview risk findings did not reach OTLP")
					}
					if turn.TraceID != records[0].TraceID || turn.RootSpanID != rootID || call.CallID != chatID || call.Usage != (model.Usage{InputTokens: 101, OutputTokens: 17}) {
						t.Fatal("privacy adaptation changed native IDs or actual model usage")
					}
				})
			}
		}
	}
}

func TestCopilotUpstreamStructuredPreviewRequiresCapturedSource(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		for _, layout := range []string{"parts", "legacy", "mixed"} {
			for _, absent := range []bool{false, true} {
				t.Run(installedTarget+"/"+layout+"/absent="+strconvBool(absent), func(t *testing.T) {
					categories := `"userInput":false,"assistantOutput":false`
					if !absent {
						categories += `,"toolArguments":false,"toolResults":false`
					}
					collector := nativePrivacyCollector(t, `{"privacy":{"defaults":{"categories":{`+categories+`},"rules":[
						{"id":"preview-in","fieldPath":"input_preview","pattern":"-marker","action":"keep","riskType":"custom"},
						{"id":"preview-out","fieldPath":"output_preview","pattern":"-marker","action":"keep","riskType":"custom"}
					]}}}`)
					collector.Policy, _ = privacy.LoadPolicy("", installedTarget)
					turn := normalizationTestTurn(t, upstreamPrivacyRecords(layout), Options{Target: installedTarget, CaptureContent: "full", MaxChars: privacy.RawContent})
					if absent {
						turn.LLMCalls[0].InputPreview, turn.LLMCalls[0].OutputPreview = "", ""
					}
					found := FilterTurn(collector, &turn)
					call := turn.LLMCalls[0]
					if call.InputPreview != "" || call.OutputPreview != "" {
						t.Error("an absent or capture-disabled preview was synthesized")
					}
					for _, finding := range found[1] {
						if strings.HasPrefix(finding.RuleID, "preview-") {
							t.Error("an absent or capture-disabled preview produced a risk finding")
						}
					}
				})
			}
		}
	}
}

func TestCopilotUpstreamLegacyScalarAndFunctionCallPreviewRisks(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		for _, key := range []string{"tool_calls", "function_call"} {
			t.Run(installedTarget+"/"+key, func(t *testing.T) {
				collector := nativePrivacyCollector(t, `{"privacy":{"defaults":{"categories":{"userInput":false,"assistantOutput":false},"rules":[
					{"id":"result","fieldPath":"input_preview","pattern":"result-marker","action":"mask","riskType":"custom"},
					{"id":"arguments","fieldPath":"output_preview","pattern":"argument-marker","action":"mask","riskType":"custom"}
				]}}}`)
				collector.Policy, _ = privacy.LoadPolicy("", installedTarget)
				call := record(chatID, rootID, "chat", 200, 400)
				call.Attributes[privacy.InputMessages] = []any{map[string]any{"role": "tool", "content": `result-marker "quoted"`}}
				function := map[string]any{"name": "fixture", "arguments": map[string]any{"value": "argument-marker", "count": json.Number("2")}}
				var value any = function
				if key == "tool_calls" {
					value = []any{map[string]any{"type": "function", "function": function}}
				}
				call.Attributes[privacy.OutputMessages] = []any{map[string]any{"role": "assistant", key: value}}
				turn := normalizationTestTurn(t, []Record{record(rootID, "", "invoke_agent", 100, 500), call}, Options{Target: installedTarget, CaptureContent: "full", MaxChars: privacy.RawContent})
				turn.LLMCalls[0].InputPreview = privacy.FormatPreview(turn.LLMCalls[0].InputMessages, 0)
				turn.LLMCalls[0].OutputPreview = privacy.FormatPreview(turn.LLMCalls[0].OutputMessages, 0)
				found := FilterTurn(collector, &turn)
				for _, preview := range []string{turn.LLMCalls[0].InputPreview, turn.LLMCalls[0].OutputPreview} {
					if !strings.Contains(preview, "[REDACTED]") || strings.Contains(preview, "-marker") {
						t.Fatalf("legacy scalar/function preview rule was skipped: %q", preview)
					}
				}
				want := map[string]privacy.Category{"result": privacy.ToolResults, "arguments": privacy.ToolArguments}
				got := map[string]privacy.Category{}
				for _, finding := range found[1] {
					if _, ok := want[finding.RuleID]; ok {
						got[finding.RuleID] = finding.Category
					}
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("legacy scalar/function risk categories = %#v, want %#v", got, want)
				}
			})
		}
	}
}

func TestCopilotToolRoleAttachmentsRequireToolResults(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		for _, layout := range []string{"parts", "legacy", "mixed"} {
			t.Run(installedTarget+"/"+layout, func(t *testing.T) {
				collector := nativePrivacyCollector(t, `{"privacy":{"defaults":{"categories":{"userInput":false,"assistantOutput":false,"toolResults":false,"attachments":true},"rules":[
					{"id":"image","pattern":"attachment-marker","action":"keep","riskType":"custom"}
				]}}}`)
				collector.Policy, _ = privacy.LoadPolicy("", installedTarget)
				container := "parts"
				if layout != "parts" {
					container = "content"
				}
				input := []any{
					map[string]any{"role": "tool", container: []any{map[string]any{"type": "image", "content": "attachment-marker"}}},
					map[string]any{"role": "assistant", container: []any{map[string]any{"type": "tool_call", "arguments": map[string]any{"value": "allowed-argument", "count": json.Number("2")}}}},
				}
				if layout == "mixed" {
					input = append(input, map[string]any{"role": "tool", "parts": []any{map[string]any{"type": "image", "content": "attachment-marker"}}})
				}
				before, _ := json.Marshal(input)
				turn := model.Turn{AgentRuntime: installedTarget, InputMessages: input, InputPreview: privacy.FormatPreview(input, 0), LLMCalls: []model.LLMCall{{
					InputMessages: input, InputPreview: privacy.FormatPreview(input, 0), Usage: model.Usage{InputTokens: 101, OutputTokens: 17},
				}}}
				found := FilterTurn(collector, &turn)
				body, _ := json.Marshal(turn)
				if strings.Contains(string(body), "attachment-marker") || !strings.Contains(string(body), "allowed-argument") || !strings.Contains(string(body), `"count":2`) {
					t.Fatal("disabled tool-result attachment escaped, or independently allowed arguments changed")
				}
				for _, findings := range found {
					for _, finding := range findings {
						if finding.RuleID == "image" {
							t.Fatal("a disabled tool-result attachment produced a risk finding")
						}
					}
				}
				after, _ := json.Marshal(input)
				if string(before) != string(after) || turn.LLMCalls[0].Usage != (model.Usage{InputTokens: 101, OutputTokens: 17}) {
					t.Fatal("tool-result gating mutated its source or Token usage")
				}
			})
		}
	}
}

func TestCopilotPreviewCategoryIsolation(t *testing.T) {
	for _, layout := range []string{"parts", "legacy", "mixed"} {
		t.Run(layout, func(t *testing.T) {
			collector := nativePrivacyCollector(t, `{"privacy":{"defaults":{"rules":[
				{"id":"result-only","category":"toolResults","fieldPath":"input_preview","pattern":"fixture","action":"mask","riskType":"custom"}
			]}}}`)
			turn := normalizationTestTurn(t, upstreamPrivacyRecords(layout), Options{Target: target.CLI, CaptureContent: "full", MaxChars: privacy.RawContent})
			call := &turn.LLMCalls[0]
			call.InputPreview = privacy.FormatPreview(call.InputMessages, 0)
			found := FilterTurn(collector, &turn)
			preview := turn.LLMCalls[0].InputPreview
			if !strings.Contains(preview, "[REDACTED] result-marker") || strings.Contains(preview, "fixture result-marker") || !strings.Contains(preview, "fixture argument-marker") {
				t.Fatalf("result-only rule changed the wrong content: %s", preview)
			}
			for _, f := range found[1] {
				if f.RuleID == "result-only" && f.Category == privacy.ToolResults {
					return
				}
			}
			t.Fatalf("missing tool result finding: %+v", found[1])
		})
	}
}
