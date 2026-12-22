package native

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

func segmentMessages(role, text string) []any {
	return []any{map[string]any{"role": role, "parts": []any{map[string]any{"type": "text", "content": text}}}}
}

func TestNativeSegmentsKeepTheirOwnTriggerAndOutput(t *testing.T) {
	// Both actual runtimes emit user-message parts for the initial input and
	// a literal system notification for a resumed invocation. All fixture
	// content and identifiers below are synthetic, with no model requests.
	const notification = "<system_notification>\nAgent \"synthetic-child\" (explore) has finished processing and is now idle.\n</system_notification>"
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		t.Run(installedTarget, func(t *testing.T) {
			first := record(rootID, "", "invoke_agent", 100, 500)
			first.Attributes["gen_ai.input.messages"] = segmentMessages("user", "Synthetic user question")
			first.Attributes["gen_ai.output.messages"] = []any{map[string]any{"role": "assistant", "parts": []any{
				map[string]any{"type": "tool_call", "id": "synthetic-task", "name": "task", "arguments": map[string]any{"count": json.Number("2")}},
			}}}
			firstCall := record(chatID, rootID, "chat", 150, 400)
			firstCall.Attributes["gen_ai.input.messages"] = segmentMessages("user", "Unchanged raw model context")
			firstCall.Attributes["gen_ai.output.messages"] = first.Attributes["gen_ai.output.messages"]
			firstCall.Attributes["gen_ai.usage.input_tokens"], firstCall.Attributes["gen_ai.usage.output_tokens"] = int64(13), int64(5)
			later := record("eeeeeeeeeeeeeeee", "", "invoke_agent", 600, 1000)
			later.TraceID = "22222222222222222222222222222222"
			later.Attributes["gen_ai.input.messages"] = segmentMessages("user", notification)
			later.Attributes["gen_ai.output.messages"] = segmentMessages("assistant", "Synthetic final answer")
			later.Events = []Event{{Name: "github.copilot.system.notification", Attributes: map[string]any{"github.copilot.message": notification}}}
			laterCall := record("ffffffffffffffff", later.SpanID, "chat", 650, 900)
			laterCall.TraceID = later.TraceID
			laterCall.Attributes["gen_ai.input.messages"] = segmentMessages("user", "Unchanged continuation model context")
			laterCall.Attributes["gen_ai.output.messages"] = later.Attributes["gen_ai.output.messages"]
			laterCall.Attributes["gen_ai.usage.input_tokens"], laterCall.Attributes["gen_ai.usage.output_tokens"] = int64(17), int64(7)
			records := []Record{laterCall, first, firstCall, later}
			before, _ := json.Marshal(records)
			turns, err := BuildTurns(records, Options{Target: installedTarget, CaptureContent: "full", MaxChars: privacy.RawContent})
			if err != nil || len(turns) != 2 {
				t.Fatalf("expected two separate native invocations: %#v %v", turns, err)
			}
			if turns[0].TraceID != first.TraceID || turns[1].TraceID != later.TraceID || turns[0].RootSpanID != first.SpanID || turns[1].RootSpanID != later.SpanID {
				t.Fatal("native Trace or invocation identity changed")
			}
			if turns[1].InputPreview != privacy.CapturePreview(notification, privacy.RawContent) || !reflect.DeepEqual(turns[1].InputMessages, later.Attributes["gen_ai.input.messages"]) || turns[1].ExtraAttributes["copilot.invocation.trigger"] != "system_notification" || turns[1].ExtraAttributes["copilot.input.source"] != "native_invocation" {
				t.Fatalf("actual resumed input was lost or replaced with the first question: %#v", turns[1])
			}
			if !strings.Contains(turns[0].OutputPreview, `"type":"tool_call"`) || strings.Contains(turns[0].OutputPreview, "Synthetic final answer") {
				t.Fatalf("first invocation's real tool-only output was hidden or replaced: %q", turns[0].OutputPreview)
			}
			if !reflect.DeepEqual(turns[0].LLMCalls[0].InputMessages, firstCall.Attributes["gen_ai.input.messages"]) || !reflect.DeepEqual(turns[1].LLMCalls[0].InputMessages, laterCall.Attributes["gen_ai.input.messages"]) {
				t.Fatal("root adaptation changed the model's original input messages")
			}
			var inputTokens, outputTokens int64
			for _, turn := range turns {
				collector := privacy.NewCollector(installedTarget, "full", 20000)
				collector.FilterTurn(&turn)
				spans := (semantic.Builder{}).Build(turn)
				if len(spans) != 2 || spans[0].Attributes["gtrace.observation.input"] == nil || spans[0].Attributes["gtrace.observation.output"] == nil {
					t.Fatalf("root I/O did not survive GTrace privacy and observation adaptation: %#v", spans)
				}
				if spans[0].Attributes["copilot.input.state"] != "present" || spans[0].Attributes["copilot.output.state"] != "present" {
					t.Fatal("available native I/O was incorrectly marked missing")
				}
				for _, point := range metrics.Build(spans) {
					if point.Name == "gen_ai.client.token.usage" {
						if point.Attributes["gen_ai.token.type"] == "input" {
							inputTokens += int64(point.Value)
						} else {
							outputTokens += int64(point.Value)
						}
					}
				}
			}
			if inputTokens != 30 || outputTokens != 12 {
				t.Fatalf("model Tokens were fabricated, dropped or counted on roots: %d/%d", inputTokens, outputTokens)
			}
			after, _ := json.Marshal(records)
			if string(before) != string(after) {
				t.Fatal("adaptation mutated native source records")
			}
		})
	}
}

func TestInvocationEventInputAndDirectModelOutputHaveExplicitProvenance(t *testing.T) {
	for _, installedTarget := range []string{target.CLI, target.VSCode} {
		t.Run(installedTarget, func(t *testing.T) {
			root := record(rootID, "", "invoke_agent", 100, 500)
			const text = "<system_notification>Actual synthetic completion notice</system_notification>"
			root.Events = []Event{{Name: "github.copilot.system.notification", Attributes: map[string]any{"github.copilot.message": text}}}
			call := record(chatID, rootID, "chat", 200, 400)
			call.Attributes["gen_ai.output.messages"] = segmentMessages("assistant", "Actual direct model result")
			turn := normalizationTestTurn(t, []Record{root, call}, Options{Target: installedTarget, CaptureContent: "full", MaxChars: privacy.RawContent})
			if turn.InputPreview != text || turn.ExtraAttributes["copilot.input.source"] != "native_event" || turn.ExtraAttributes["copilot.input.native_state"] != "missing" {
				t.Fatalf("event fallback was absent or claimed a native invocation body: %#v", turn)
			}
			if turn.OutputPreview != "Actual direct model result" || turn.ExtraAttributes["copilot.output.source"] != "last_model_call" || turn.ExtraAttributes["copilot.output.native_state"] != "missing" {
				t.Fatalf("same-invocation model fallback lacks provenance: %#v", turn)
			}
			// A user's XML is actual input, not evidence of a system trigger.
			root.Events = nil
			root.Attributes["gen_ai.input.messages"] = segmentMessages("user", text)
			turn = normalizationTestTurn(t, []Record{root, call}, Options{Target: installedTarget, CaptureContent: "full"})
			if turn.InputPreview != text || turn.ExtraAttributes["copilot.invocation.trigger"] != nil || turn.ExtraAttributes["copilot.input.source"] != "native_invocation" {
				t.Fatal("user XML was reclassified as a native system event")
			}
		})
	}
}

func TestMissingInvocationContentIsMarkedWithoutInventingReplies(t *testing.T) {
	for _, state := range []string{"missing", "empty", "disabled"} {
		for _, failed := range []string{"error", "cancelled"} {
			t.Run(state+"/"+failed, func(t *testing.T) {
				root := record(rootID, "", "invoke_agent", 100, 500)
				if failed == "error" {
					root.Status = model.SpanStatus{Code: "STATUS_CODE_ERROR"}
					root.Attributes["error.type"] = "SyntheticFailure"
				} else {
					root.Events = []Event{{Name: "github.copilot.session.abort"}}
				}
				options := Options{Target: target.CLI, CaptureContent: "full"}
				if state == "empty" {
					root.Attributes["gen_ai.input.messages"] = []any{}
					root.Attributes["gen_ai.output.messages"] = segmentMessages("assistant", "")
				} else if state == "disabled" {
					options.CaptureContent = "none"
					root.Attributes["gen_ai.input.messages"] = segmentMessages("user", "Private source input")
					root.Attributes["gen_ai.output.messages"] = segmentMessages("assistant", "Private source output")
				}
				turn := normalizationTestTurn(t, []Record{root}, options)
				for _, direction := range []string{"input", "output"} {
					if turn.ExtraAttributes["copilot."+direction+".state"] != state {
						t.Fatalf("wrong missing/empty/disabled marker: %v", turn.ExtraAttributes)
					}
					if state == "missing" && turn.ExtraAttributes["copilot."+direction+".missing_reason"] != "not_exported" {
						t.Fatal("source omission reason was not explicit")
					}
				}
				if turn.InputPreview != "" || turn.OutputPreview != "" || len(turn.LLMCalls) != 0 || turn.Usage != (model.Usage{}) {
					t.Fatal("unavailable content produced a fabricated reply, model call or Token")
				}
				if failed == "cancelled" && turn.FinalStatus != model.FinalStatusCancelled || failed == "error" && turn.ErrorType != "SyntheticFailure" {
					t.Fatal("missing content changed actual failure/cancellation evidence")
				}
			})
		}
	}
}

func TestToolOnlyInvocationPreviewUsesFilteredActualStructure(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 500)
	root.Attributes["gen_ai.input.messages"] = segmentMessages("user", "Synthetic question")
	root.Attributes["gen_ai.output.messages"] = []any{map[string]any{"role": "assistant", "parts": []any{
		map[string]any{"type": "tool_call", "id": "call-1", "name": "task", "arguments": map[string]any{"number": json.Number("2"), "password": "synthetic-password-value"}},
	}}}
	// A different direct model output must not overwrite the root's own
	// structured output just because that root has no textual answer.
	call := record(chatID, rootID, "chat", 200, 400)
	call.Attributes["gen_ai.output.messages"] = segmentMessages("assistant", "Do not replace the native root")
	for _, mode := range []string{"preview", "full", "none"} {
		t.Run(mode, func(t *testing.T) {
			turn := normalizationTestTurn(t, []Record{root, call}, Options{Target: target.CLI, CaptureContent: mode, MaxChars: privacy.RawContent})
			privacy.NewCollector(target.CLI, mode, 20000).FilterTurn(&turn)
			spans := (semantic.Builder{}).Build(turn)
			body, _ := json.Marshal(spans[0].Attributes)
			if strings.Contains(string(body), "synthetic-password-value") || strings.Contains(string(body), "Do not replace") {
				t.Fatal("root preview leaked a secret or replaced the actual native tool output")
			}
			if mode == "none" {
				if spans[0].Attributes["gen_ai.output.messages"] != nil || spans[0].Attributes["gtrace.observation.output"] != nil {
					t.Fatal("disabled output leaked through a derived structured preview")
				}
				return
			}
			if !strings.Contains(turn.OutputPreview, `"name":"task"`) || !strings.Contains(turn.OutputPreview, `"number":2`) || spans[0].Attributes["gen_ai.output.type"] != "tool_call" {
				t.Fatalf("structured output became empty or changed numeric argument types: %v", spans[0].Attributes)
			}
		})
	}
	// Deriving a preview from retained messages must not bypass a category
	// which disables tool arguments while allowing ordinary assistant text.
	configFile := filepath.Join(t.TempDir(), "connector.json")
	if err := os.WriteFile(configFile, []byte(`{"privacy":{"defaults":{"categories":{"toolArguments":false}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", configFile)
	turn := normalizationTestTurn(t, []Record{root, call}, Options{Target: target.CLI, CaptureContent: "full", MaxChars: privacy.RawContent})
	privacy.NewCollector(target.CLI, "full", 20000).FilterTurn(&turn)
	body, _ := json.Marshal(turn)
	if strings.Contains(string(body), "synthetic-password-value") || strings.Contains(turn.OutputPreview, `"number":2`) {
		t.Fatalf("disabled tool arguments survived in the derived preview: %s", body)
	}
}

func TestUnknownInvocationBodiesAreNotReplacedByFallbacks(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 500)
	input := []any{map[string]any{"role": "user", "future_payload": map[string]any{"actual": "Native future input"}}}
	output := []any{map[string]any{"role": "assistant", "refusal": "Actual native refusal"}}
	root.Attributes["gen_ai.input.messages"], root.Attributes["gen_ai.output.messages"] = input, output
	root.Events = []Event{{Name: "github.copilot.system.notification", Attributes: map[string]any{"github.copilot.message": "Do not replace native input"}}}
	call := record(chatID, rootID, "chat", 200, 400)
	call.Attributes["gen_ai.output.messages"] = segmentMessages("assistant", "Do not replace native output")
	turn := normalizationTestTurn(t, []Record{root, call}, Options{Target: target.CLI, CaptureContent: "full", MaxChars: privacy.RawContent})
	if !reflect.DeepEqual(turn.InputMessages, input) || !reflect.DeepEqual(turn.OutputMessages, output) || !strings.Contains(turn.OutputPreview, "Actual native refusal") {
		t.Fatal("unknown supplied native structure was treated as absent and overwritten")
	}
	if turn.ExtraAttributes["copilot.input.source"] != "native_invocation" || turn.ExtraAttributes["copilot.output.source"] != "native_invocation" {
		t.Fatal("fallback provenance replaced supplied unknown native bodies")
	}
}

func TestNativeCounterMismatchDoesNotLoseRealRetryUsage(t *testing.T) {
	root := record(rootID, "", "invoke_agent", 100, 500)
	root.Attributes["github.copilot.turn_count"] = int64(1)
	first := record(chatID, rootID, "chat", 150, 200)
	first.Status = model.SpanStatus{Code: "STATUS_CODE_ERROR"}
	first.Attributes["error.type"] = "SyntheticRetriedFailure"
	second := record("eeeeeeeeeeeeeeee", rootID, "chat", 250, 400)
	second.Attributes["gen_ai.usage.input_tokens"], second.Attributes["gen_ai.usage.output_tokens"] = int64(13), int64(5)
	second.Attributes["gen_ai.output.messages"] = segmentMessages("assistant", "Actual retry output")
	turn := normalizationTestTurn(t, []Record{root, first, second}, Options{Target: target.VSCode, CaptureContent: "full"})
	if len(turn.LLMCalls) != 2 || turn.ExtraAttributes["copilot.native.model_calls.state"] != "exceeds_counter" || turn.LLMCalls[0].ErrorType != "SyntheticRetriedFailure" {
		t.Fatal("native round counter discarded or collapsed a physical retry")
	}
	spans := (semantic.Builder{}).Build(turn)
	var usage float64
	for _, point := range metrics.Build(spans) {
		if point.Name == "gen_ai.client.token.usage" {
			usage += point.Value
		}
	}
	if usage != 18 || spans[1].Attributes["gen_ai.usage.input_tokens"] != nil || spans[1].Attributes["gen_ai.usage.output_tokens"] != nil {
		t.Fatal("failed retry's unknown usage was fabricated or supplied usage was changed")
	}
}
