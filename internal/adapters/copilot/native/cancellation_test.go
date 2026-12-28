package native

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

func TestCancellationStatusPreservesCompletedCallsAndNativeEvidence(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, evidence := range []string{"root_abort", "model_abort", "model_finish_reason"} {
			for _, mode := range []string{"full", "none"} {
				t.Run(name+"/"+evidence+"/"+mode, func(t *testing.T) {
					root := record(rootID, "", "invoke_agent", 100, 900)
					completed := record(chatID, rootID, "chat", 200, 400)
					completed.Attributes["gen_ai.usage.input_tokens"] = int64(17)
					completed.Attributes["gen_ai.usage.output_tokens"] = int64(9)
					last := record("eeeeeeeeeeeeeeee", rootID, "chat", 500, 800)
					messages := []any{map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": `<user_document kind="fixture">keep XML</user_document>`}}}}
					last.Attributes["gen_ai.input.messages"] = messages
					switch evidence {
					case "root_abort":
						root.Events = []Event{{Name: "github.copilot.session.abort"}}
					case "model_abort":
						last.Events = []Event{{Name: "github.copilot.session.abort"}}
					case "model_finish_reason":
						last.Attributes["gen_ai.response.finish_reasons"] = []any{"interrupted"}
					}
					records := []Record{root, completed, last}
					before, _ := json.Marshal(records)
					turns, err := BuildTurns(records, Options{Target: name, CaptureContent: mode, MaxChars: 4096})
					if err != nil || len(turns) != 1 {
						t.Fatal("cancelled native invocation was lost", err)
					}
					FilterTurn(privacy.Collector{Mode: mode, MaxChars: 4096}, &turns[0])
					spans := (semantic.Builder{}).Build(turns[0])
					if len(spans) != 3 || spans[0].TraceID != traceID || spans[0].SpanID != rootID {
						t.Fatal("cancelled invocation changed identity or lost calls")
					}
					if spans[0].Attributes["final_status"] != "cancelled" {
						t.Fatal("cancellation terminal evidence was lost")
					}
					for i, span := range spans {
						cancelled := i == 0 || i == 2 && evidence != "root_abort"
						if cancelled {
							if span.Attributes["status"] != "error" || span.Status.Code != "STATUS_CODE_ERROR" || span.Attributes[CancelledOperationAttribute] != true {
								t.Fatalf("cancelled status fields disagree: %#v", span)
							}
							if _, exists := span.Attributes["error.type"]; exists || span.Status.Message != "" {
								t.Fatal("cancellation invented an exception")
							}
						} else if span.Attributes["status"] != "ok" || span.Status.Code != "STATUS_CODE_OK" || span.Attributes[CancelledOperationAttribute] != nil {
							t.Fatal("invocation cancellation relabeled a completed model call")
						}
					}
					if spans[1].Attributes["gen_ai.usage.input_tokens"] != int64(17) || spans[1].Attributes["gen_ai.usage.output_tokens"] != int64(9) {
						t.Fatal("known usage was changed by cancellation")
					}
					if _, known := spans[2].Attributes["gen_ai.usage.input_tokens"]; known {
						t.Fatal("missing cancellation usage was fabricated")
					}
					if mode == "full" && !reflect.DeepEqual(spans[2].Attributes["gen_ai.input.messages"], messages) {
						t.Fatal("LLM input was changed by cancellation mapping")
					}
					if mode == "none" && spans[2].Attributes["gen_ai.input.messages"] != nil {
						t.Fatal("cancellation annotation restored disabled content")
					}
					after, _ := json.Marshal(records)
					if string(before) != string(after) {
						t.Fatal("cancellation mapping mutated the native source records")
					}
				})
			}
		}
	}
}
