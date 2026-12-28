package native

import (
	"encoding/hex"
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

func structuredLLMRecords(layout string, mixed bool) []Record {
	root := record(rootID, "", "invoke_agent", 100, 500)
	root.Attributes["gen_ai.input.messages"] = segmentMessages("user", "Synthetic question")
	root.Attributes["gen_ai.output.messages"] = segmentMessages("assistant", "Synthetic final reply")
	call := record(chatID, rootID, "chat", 200, 400)
	result := map[string]any{"count": json.Number("2"), "ok": true, "optional": nil, "items": []any{json.Number("1"), false, nil}}
	args := map[string]any{"count": json.Number("9007199254740993"), "enabled": false, "optional": nil, "items": []any{json.Number("2"), nil, map[string]any{}, []any{}}}
	inputParts := []any{map[string]any{"type": "tool_call_response", "id": "synthetic-call", "response": result}}
	outputParts := []any{map[string]any{"type": "reasoning", "content": "Actual synthetic reasoning"}}
	if mixed {
		inputParts = append(inputParts, map[string]any{"type": "text", "content": "Result context"})
		outputParts = append(outputParts, map[string]any{"type": "text", "content": "Calling a tool"})
	}
	if layout == "parts" {
		// A call without an ID must still retain its structured preview.
		outputParts = append(outputParts, map[string]any{"type": "tool_call", "name": "synthetic_task", "arguments": args})
		call.Attributes["gen_ai.input.messages"] = []any{map[string]any{"role": "tool", "parts": inputParts}}
		call.Attributes["gen_ai.output.messages"] = []any{map[string]any{"role": "assistant", "parts": outputParts}}
	} else {
		for _, parts := range [][]any{inputParts, outputParts} {
			for _, value := range parts {
				part := value.(map[string]any)
				if text, ok := part["content"]; ok {
					part["text"] = text
					delete(part, "content")
				}
			}
		}
		call.Attributes["gen_ai.input.messages"] = []any{map[string]any{"role": "tool", "content": inputParts}}
		call.Attributes["gen_ai.output.messages"] = []any{map[string]any{"role": "assistant", "content": outputParts, "tool_calls": []any{
			map[string]any{"id": "synthetic-call", "type": "function", "function": map[string]any{"name": "synthetic_task", "arguments": args}},
		}}}
	}
	call.Attributes["gen_ai.usage.input_tokens"] = int64(101)
	call.Attributes["gen_ai.usage.output_tokens"] = int64(17)
	call.Attributes["gen_ai.usage.cache_read.input_tokens"] = int64(23)
	call.Attributes["gen_ai.usage.reasoning.output_tokens"] = int64(7)
	return []Record{root, call}
}

func structuredLLMSpan(t *testing.T, records []Record, installedTarget, mode string, collector privacy.Collector) (model.Turn, model.Span, otlp.Span) {
	t.Helper()
	turn := normalizationTestTurn(t, records, Options{Target: installedTarget, CaptureContent: mode, MaxChars: privacy.RawContent})
	FilterTurn(collector, &turn)
	spans := (semantic.Builder{}).Build(turn)
	if len(spans) != 2 || spans[1].Name != "llm" {
		t.Fatalf("expected an invocation and actual LLM span: %#v", spans)
	}
	request := otlp.SpansToProtoRequest(spans)
	decoded, err := wire.DecodeExportTraceServiceRequest(wire.EncodeExportTraceServiceRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	wireSpans := decoded.ResourceSpans[0].ScopeSpans[0].Spans
	if len(wireSpans) != 2 {
		t.Fatalf("OTLP lost a span: %#v", decoded)
	}
	for index, span := range spans {
		if hex.EncodeToString(wireSpans[index].TraceID) != span.TraceID || hex.EncodeToString(wireSpans[index].SpanID) != span.SpanID || hex.EncodeToString(wireSpans[index].ParentSpanID) != span.ParentID {
			t.Fatal("preview adaptation changed Trace, Span or parent identity during OTLP export")
		}
	}
	if spans[0].TraceID != records[0].TraceID || spans[0].SpanID != records[0].SpanID || spans[1].Attributes["copilot.native.span_id"] != records[1].SpanID {
		t.Fatal("preview adaptation changed native Trace or Span identity")
	}
	return turn, spans[1], wireSpans[1]
}

func previewWireAttributes(span otlp.Span) map[string]otlp.AnyValue {
	attributes := map[string]otlp.AnyValue{}
	for _, attribute := range span.Attributes {
		attributes[attribute.Key] = attribute.Value
	}
	return attributes
}

func TestStructuredLLMPreviewsReachGTraceAndOTLPWithoutChangingNativeBodies(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		for _, layout := range []string{"parts", "legacy"} {
			for _, mixed := range []bool{false, true} {
				for _, mode := range []string{"full", "preview"} {
					t.Run(installedTarget+"/"+layout+"/mixed="+strconvBool(mixed)+"/"+mode, func(t *testing.T) {
						records := structuredLLMRecords(layout, mixed)
						before, _ := json.Marshal(records)
						turn, span, exported := structuredLLMSpan(t, records, installedTarget, mode, privacy.Collector{Mode: mode, MaxChars: 20000})
						call := turn.LLMCalls[0]
						if !reflect.DeepEqual(call.InputMessages, records[1].Attributes[privacy.InputMessages]) || !reflect.DeepEqual(call.OutputMessages, records[1].Attributes[privacy.OutputMessages]) {
							t.Fatal("derived preview changed the model's original structured messages or numeric types")
						}
						if call.Usage != (model.Usage{InputTokens: 101, OutputTokens: 17, CacheReadTokens: 23, ReasoningTokens: 7}) {
							t.Fatalf("preview adaptation changed actual model usage: %#v", call.Usage)
						}
						attrs := previewWireAttributes(exported)
						for direction, required := range map[string]string{"input": `"response":`, "output": `"arguments":`} {
							preview := span.Attributes[direction+"_preview"]
							text, ok := preview.(string)
							if !ok || !strings.Contains(text, required) || !strings.Contains(text, `"count":`) || span.Attributes["gtrace.observation."+direction] != text {
								t.Fatalf("structured %s preview or GTrace observation is incomplete: %#v", direction, span.Attributes)
							}
							for _, key := range []string{direction + "_preview", "gtrace.observation." + direction} {
								if attrs[key].StringValue == nil || *attrs[key].StringValue != text {
									t.Fatalf("%s did not survive OTLP encoding: %#v", key, attrs[key])
								}
							}
							raw, _ := json.Marshal(records[1].Attributes["gen_ai."+direction+".messages"])
							if attrs["gen_ai."+direction+".messages"].StringValue == nil || *attrs["gen_ai."+direction+".messages"].StringValue != string(raw) {
								t.Fatalf("OTLP changed actual raw %s messages", direction)
							}
						}
						if attrs["gen_ai.usage.input_tokens"].IntValue == nil || *attrs["gen_ai.usage.input_tokens"].IntValue != 101 || attrs["gen_ai.usage.output_tokens"].IntValue == nil || *attrs["gen_ai.usage.output_tokens"].IntValue != 17 {
							t.Fatal("OTLP changed actual Token values or their numeric types")
						}
						after, _ := json.Marshal(records)
						if string(after) != string(before) {
							t.Fatal("preview adaptation mutated native source records")
						}
					})
				}
			}
		}
	}
}

func TestLLMPlainPreviewsAndNativeBodyOmissionsRemainUnchanged(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		for _, state := range []string{"text", "missing", "none"} {
			t.Run(installedTarget+"/"+state, func(t *testing.T) {
				records := structuredLLMRecords("parts", false)
				mode := "full"
				switch state {
				case "text":
					records[1].Attributes[privacy.InputMessages] = segmentMessages("user", "<user_xml>Original model input</user_xml>")
					records[1].Attributes[privacy.OutputMessages] = segmentMessages("assistant", "Actual model reply")
				case "missing":
					delete(records[1].Attributes, privacy.InputMessages)
					delete(records[1].Attributes, privacy.OutputMessages)
				case "none":
					mode = "none"
				}
				_, span, exported := structuredLLMSpan(t, records, installedTarget, mode, privacy.Collector{Mode: mode, MaxChars: 20000})
				attrs := previewWireAttributes(exported)
				if state == "text" {
					if span.Attributes["input_preview"] != "<user_xml>Original model input</user_xml>" || span.Attributes["output_preview"] != "Actual model reply" {
						t.Fatal("plain text or the original model XML was rewritten as a structured preview")
					}
					return
				}
				for _, key := range []string{privacy.InputMessages, privacy.OutputMessages, "input_preview", "output_preview", "gtrace.observation.input", "gtrace.observation.output"} {
					if _, present := attrs[key]; present {
						t.Fatalf("unavailable model body was fabricated through %s: %#v", key, attrs[key])
					}
				}
				wantState := "missing"
				if state == "none" {
					wantState = "disabled"
				}
				if span.Attributes["copilot.input.state"] != wantState || span.Attributes["copilot.output.state"] != wantState {
					t.Fatal("missing or disabled native model bodies lost their explicit state")
				}
			})
		}
	}
}

func privateStructuredLLMRecords(layout string) []Record {
	records := structuredLLMRecords(layout, true)
	container, textKey := "parts", "content"
	if layout == "legacy" {
		container, textKey = "content", "text"
	}
	textPart := func(text string) any {
		return map[string]any{"type": "text", textKey: text}
	}
	records[1].Attributes[privacy.InputMessages] = []any{
		map[string]any{"role": "system", container: []any{textPart("forbidden-system")}},
		map[string]any{"role": "user", container: []any{textPart("forbidden-user Bearer"), textPart("aaaaaaaaaaaa-bbbbbbbbbbbbbbbbbbbb")}},
		map[string]any{"role": "tool", container: []any{map[string]any{"type": "tool_call_response", "response": map[string]any{
			"visible": "forbidden-results", "password": "private-result-credential", "private": "path-private-result", "count": json.Number("2"),
		}}}},
	}
	records[1].Attributes[privacy.OutputMessages] = []any{map[string]any{"role": "assistant", container: []any{
		textPart("forbidden-assistant"),
		map[string]any{"type": "reasoning", textKey: "forbidden-reasoning"},
		map[string]any{"type": "tool_call", "name": "synthetic_task", "arguments": map[string]any{
			"visible": "forbidden-arguments", "password": "private-argument-credential", "source_private": "path-private-source", "alias_private": "path-private-alias", "count": json.Number("2"),
		}},
		map[string]any{"type": "image", "content": "forbidden-attachment"},
	}}}
	return records
}

func TestStructuredLLMPreviewsHonorEveryContentCategoryBeforeObservationExport(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		for _, layout := range []string{"parts", "legacy"} {
			for _, tc := range []struct{ category, forbidden string }{
				{"userInput", "forbidden-user"}, {"assistantOutput", "forbidden-assistant"},
				{"systemInstructions", "forbidden-system"}, {"toolArguments", "forbidden-arguments"},
				{"toolResults", "forbidden-results"}, {"attachments", "forbidden-attachment"},
			} {
				t.Run(installedTarget+"/"+layout+"/"+tc.category, func(t *testing.T) {
					collector := nativePrivacyCollector(t, `{"privacy":{"defaults":{"categories":{"`+tc.category+`":false}}}}`)
					turn, span, exported := structuredLLMSpan(t, privateStructuredLLMRecords(layout), installedTarget, "full", collector)
					body, _ := json.Marshal([]any{turn, span, exported})
					for _, forbidden := range []string{tc.forbidden, "aaaaaaaaaaaa-bbbbbbbbbbbbbbbbbbbb", "private-result-credential", "private-argument-credential"} {
						if strings.Contains(string(body), forbidden) {
							t.Fatalf("disabled content or a credential escaped through structured messages/previews/observations: %s", body)
						}
					}
					if tc.category == "assistantOutput" {
						if strings.Contains(string(body), "forbidden-reasoning") || !strings.Contains(string(body), "forbidden-arguments") {
							t.Fatal("assistant text/reasoning was retained, or independently enabled tool arguments were discarded")
						}
					}
				})
			}
		}
	}
}

func TestStructuredLLMPreviewRedactionUsesSourceCanonicalAndPreviewPaths(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		for _, layout := range []string{"parts", "legacy"} {
			t.Run(installedTarget+"/"+layout, func(t *testing.T) {
				container := "parts"
				if layout == "legacy" {
					container = "content"
				}
				collector := nativePrivacyCollector(t, `{"privacy":{"defaults":{"rules":[
					{"id":"source","fieldPath":"gen_ai.output.messages.0.`+container+`.2.arguments.source_private","action":"drop"},
					{"id":"args","fieldPath":"gen_ai.tool.call.arguments.alias_private","action":"drop"},
					{"id":"results","fieldPath":"gen_ai.tool.call.result.private","action":"drop"},
					{"id":"preview","fieldPath":"output_preview","pattern":"forbidden-arguments","action":"replace","replacement":"preview-visible"}
				]}}}`)
				turn, span, exported := structuredLLMSpan(t, privateStructuredLLMRecords(layout), installedTarget, "full", collector)
				body, _ := json.Marshal([]any{turn, span, exported})
				for _, forbidden := range []string{"path-private-source", "path-private-alias", "path-private-result", "aaaaaaaaaaaa-bbbbbbbbbbbbbbbbbbbb", "private-result-credential", "private-argument-credential"} {
					if strings.Contains(string(body), forbidden) {
						t.Fatalf("a redacted source was restored while constructing its structured preview: %s", body)
					}
				}
				output, _ := span.Attributes["output_preview"].(string)
				if !strings.Contains(output, "preview-visible") || strings.Contains(output, "forbidden-arguments") || !strings.Contains(output, `"count":2`) || span.Attributes["gtrace.observation.output"] != output {
					t.Fatalf("preview-path rules, argument types or observation adaptation lost: %#v", span.Attributes)
				}
				if turn.LLMCalls[0].Usage.InputTokens != 101 || turn.LLMCalls[0].Usage.OutputTokens != 17 {
					t.Fatal("privacy or structured preview adaptation changed Token counts")
				}
			})
		}
	}
}
