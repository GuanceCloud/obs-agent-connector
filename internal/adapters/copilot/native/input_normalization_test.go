package native

import (
	"encoding/json"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

const normalizationTestSession = "00000000-0000-4000-8000-000000000001"
const normalizationTestDate = "<current_datetime>2026-12-11T14:23:48.755+08:00</current_datetime>\n\n"
const normalizationTestContext = "\n\n<system_reminder>\n<context_window>\nFirst context window id: " + normalizationTestSession + ":v2:0\nCurrent context window id: " + normalizationTestSession + ":v2:0\nContext window number: 1\n</context_window>\n</system_reminder>"

// This is an exact, observed runtime template, used only as fixture data.
const normalizationTestHarnessTitle = "\n\n<system_reminder>\nReminder: This chat currently has an auto-generated or placeholder title. If the user references an issue or PR, fetch it first. Please give the chat a short, descriptive title based on the user's intent by calling `rename_chat` with `automatic: true`, silently and without a preamble. Do not spend a separate step on renaming: make the `rename_chat` call in the same message as your reply or your other tool calls, never before them. The user must not know that you are renaming. Do not skip it.\n</system_reminder>"

func normalizationTestIntegrationsTitle(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("testdata/harness-integrations-title-reminder.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Reminder string `json:"reminder"`
	}
	if err := json.Unmarshal(body, &fixture); err != nil || fixture.Reminder == "" {
		t.Fatalf("invalid observed Harness reminder fixture: %v", err)
	}
	return fixture.Reminder
}

func normalizationTestMessage(value string) any {
	return []any{map[string]any{
		"role": "user",
		"parts": []any{map[string]any{
			"type": "text", "content": value,
		}},
	}}
}

func normalizationTestRecords(input any) []Record {
	root := record(rootID, "", "invoke_agent", 0, 1000)
	call := record(chatID, rootID, "chat", 100, 900)
	start, _ := time.Parse(time.RFC3339Nano, "2026-12-11T14:23:48.755+08:00")
	root.StartUnixNano, root.EndUnixNano = start.UnixNano(), start.Add(time.Second).UnixNano()
	call.StartUnixNano, call.EndUnixNano = start.Add(100*time.Millisecond).UnixNano(), start.Add(900*time.Millisecond).UnixNano()
	for _, r := range []*Record{&root, &call} {
		r.Attributes["gen_ai.conversation.id"] = normalizationTestSession
		r.Attributes["gen_ai.request.model"] = "synthetic-model"
		r.Attributes["gen_ai.response.model"] = "synthetic-model"
		r.Attributes["gen_ai.provider.name"] = "synthetic-provider"
		r.Attributes["gen_ai.output.messages"] = []any{map[string]any{"role": "assistant", "parts": []any{map[string]any{"type": "text", "content": "Synthetic answer"}}}}
	}
	root.Attributes["gen_ai.input.messages"] = input
	root.Attributes["github.copilot.turn_count"] = 1
	// The LLM input deliberately includes model context beyond the root input.
	call.Attributes["gen_ai.input.messages"] = []any{
		map[string]any{"role": "system", "content": "Synthetic model system context"},
		map[string]any{"role": "user", "content": normalizationTestDate + "Synthetic model request" + normalizationTestContext},
	}
	call.Attributes["gen_ai.usage.input_tokens"] = 19091
	call.Attributes["gen_ai.usage.output_tokens"] = 5
	call.Attributes["gen_ai.usage.cache_read.input_tokens"] = 17
	return []Record{root, call}
}

func normalizationTestTurn(t *testing.T, records []Record, options Options) model.Turn {
	t.Helper()
	turns, err := BuildTurns(records, options)
	if err != nil || len(turns) != 1 {
		t.Fatalf("expected one normalized turn: %v; got %d", err, len(turns))
	}
	return turns[0]
}

func TestCopilotRootInputKnownTemplates(t *testing.T) {
	const body = "Synthetic user message"
	integrationsTitle := normalizationTestIntegrationsTitle(t)
	const userXML = "Keep <current_datetime>literal</current_datetime>\n<system_reminder>\n<customer keep=\"true\">User XML</customer>\n</system_reminder>"
	for _, tc := range []struct {
		name, raw, want, template string
		input                     func(string) any
	}{
		{"cli-date", normalizationTestDate + body, body, "datetime", normalizationTestMessage},
		{"date-utc-z", "<current_datetime>2026-12-11T06:23:48Z</current_datetime>\n\n" + body, body, "datetime", normalizationTestMessage},
		{"date-zero-milliseconds", "<current_datetime>2026-12-11T14:23:48.000+08:00</current_datetime>\n\n" + body, body, "datetime", normalizationTestMessage},
		{"cli-context", normalizationTestDate + body + normalizationTestContext, body, "datetime_context_window", normalizationTestMessage},
		{"cli-second-context-window", normalizationTestDate + body + strings.Replace(strings.Replace(normalizationTestContext, "Current context window id: "+normalizationTestSession+":v2:0", "Current context window id: "+normalizationTestSession+":v2:1", 1), "Context window number: 1", "Context window number: 2", 1), body, "datetime_context_window", normalizationTestMessage},
		{"harness-title", normalizationTestDate + body + normalizationTestHarnessTitle, body, "datetime_harness_title", normalizationTestMessage},
		{"harness-integrations-title", normalizationTestDate + body + integrationsTitle, body, "datetime_harness_integrations_title", normalizationTestMessage},
		{"harness-integrations-user-xml", normalizationTestDate + userXML + integrationsTitle, userXML, "datetime_harness_integrations_title", normalizationTestMessage},
		{"harness-integrations-fenced-wrapper", normalizationTestDate + "Explain this example:\n```xml\n" + normalizationTestDate + body + integrationsTitle + "\n```" + integrationsTitle, "Explain this example:\n```xml\n" + normalizationTestDate + body + integrationsTitle + "\n```", "datetime_harness_integrations_title", normalizationTestMessage},
		{"harness-integrations-open-fenced-example", normalizationTestDate + "Keep this example:\n```xml" + integrationsTitle, "Keep this example:\n```xml" + integrationsTitle, "datetime", normalizationTestMessage},
		{"harness-integrations-strip-one-layer", normalizationTestDate + normalizationTestDate + body + integrationsTitle + integrationsTitle, normalizationTestDate + body + integrationsTitle, "datetime_harness_integrations_title", normalizationTestMessage},
		{"content-string", normalizationTestDate + body, body, "datetime", func(value string) any { return []any{map[string]any{"role": "user", "content": value}} }},
		{"part-text-field", normalizationTestDate + body, body, "datetime", func(value string) any {
			return []any{map[string]any{"role": "user", "synthetic_message_id": "keep", "parts": []any{map[string]any{"type": "text", "text": value, "synthetic_metadata": "keep"}}}}
		}},
		{"content-array", normalizationTestDate + body, body, "datetime", func(value string) any {
			return []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "content": value}}}}
		}},
		{"serialized-messages", normalizationTestDate + body + normalizationTestContext, body, "datetime_context_window", func(value string) any {
			encoded, _ := json.Marshal(normalizationTestMessage(value))
			return string(encoded)
		}},
		{"whitespace", normalizationTestDate + "  first line\n\n  second line  \n" + normalizationTestContext, "  first line\n\n  second line  \n", "datetime_context_window", normalizationTestMessage},
		{"xml-in-body", normalizationTestDate + "Keep <current_datetime>literal</current_datetime> and <node attr=\"keep\">value</node>." + normalizationTestContext, "Keep <current_datetime>literal</current_datetime> and <node attr=\"keep\">value</node>.", "datetime_context_window", normalizationTestMessage},
		{"fenced-xml-in-body", normalizationTestDate + "Explain this example:\n```xml\n<system_reminder>\n<example>user-authored</example>\n</system_reminder>\n```" + normalizationTestContext, "Explain this example:\n```xml\n<system_reminder>\n<example>user-authored</example>\n</system_reminder>\n```", "datetime_context_window", normalizationTestMessage},
		{"prefix-only-fenced-context-example", normalizationTestDate + "Explain this example:\n```xml" + normalizationTestContext + "\n```", "Explain this example:\n```xml" + normalizationTestContext + "\n```", "datetime", normalizationTestMessage},
		{"prefix-only-open-fenced-context-example", normalizationTestDate + "Explain this example:\n```xml" + normalizationTestContext, "Explain this example:\n```xml" + normalizationTestContext, "datetime", normalizationTestMessage},
		{"quoted-fence-does-not-close-user-code", normalizationTestDate + "Keep this unfinished XML example:\n```xml\n> ```\n\n" + normalizationTestContext, "Keep this unfinished XML example:\n```xml\n> ```\n\n" + normalizationTestContext, "datetime", normalizationTestMessage},
		{"strip-one-layer", normalizationTestDate + normalizationTestDate + body + normalizationTestContext + normalizationTestContext, normalizationTestDate + body + normalizationTestContext, "datetime_context_window", normalizationTestMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := normalizationTestRecords(tc.input(tc.raw))
			before, _ := json.Marshal(records)
			turn := normalizationTestTurn(t, records, Options{Target: target.CLI, CaptureContent: "full", MaxChars: 20000})
			if turn.ExtraAttributes["copilot.input.normalization"] != "extracted" || turn.ExtraAttributes["copilot.input.template"] != tc.template {
				t.Fatalf("known template was not identified: %v", turn.ExtraAttributes)
			}
			wantMessages := decodeContent(tc.input(tc.want))
			if !reflect.DeepEqual(turn.InputMessages, wantMessages) {
				t.Fatalf("normalized user message differs from the expected single-layer result: %#v", turn.InputMessages)
			}
			if turn.InputLength != utf8.RuneCountInString(tc.want) || turn.InputPreview != privacy.CapturePreview(tc.want, 20000) {
				t.Fatal("root preview or length did not derive from the extracted input")
			}
			spans := (semantic.Builder{ScopeName: "input-normalization-test"}).Build(turn)
			if len(spans) != 2 || spans[0].Attributes["gtrace.observation.input"] != turn.InputPreview || !reflect.DeepEqual(spans[0].Attributes["gen_ai.input.messages"], turn.InputMessages) {
				t.Fatal("GTrace root input and standard input messages diverged")
			}
			after, _ := json.Marshal(records)
			if string(before) != string(after) {
				t.Fatal("normalization mutated the original native records")
			}
		})
	}
}

func TestCopilotRootInputUnknownOrUserAuthoredXMLIsPreserved(t *testing.T) {
	unknownReminder := "\n\n<system_reminder>\n<unknown>customer text</unknown>\n</system_reminder>"
	integrationsTitle := normalizationTestIntegrationsTitle(t)
	for _, tc := range []struct {
		name  string
		input any
	}{
		{"plain-text", normalizationTestMessage("Synthetic plain text")},
		{"literal-xml", normalizationTestMessage("<current_datetime>literal</current_datetime>\n\nUser-authored XML")},
		{"fenced-wrapper", normalizationTestMessage("```xml\n" + normalizationTestDate + "User sample" + normalizationTestContext + "\n```")},
		{"invalid-date", normalizationTestMessage(strings.Replace(normalizationTestDate, "2026-12-11T14:23:48.755+08:00", "2026-99-99T25:99:99Z", 1) + "Synthetic user message")},
		{"date-comma-fraction", normalizationTestMessage(strings.Replace(normalizationTestDate, "48.755", "48,755", 1) + "Synthetic user message")},
		{"date-one-digit-hour", normalizationTestMessage(strings.Replace(normalizationTestDate, "T14:", "T4:", 1) + "Synthetic user message")},
		{"date-excessive-fraction", normalizationTestMessage(strings.Replace(normalizationTestDate, ".755", ".7551234567", 1) + "Synthetic user message")},
		{"date-offset-hour-24", normalizationTestMessage(strings.Replace(normalizationTestDate, "+08:00", "+24:00", 1) + "Synthetic user message")},
		{"date-leading-whitespace", normalizationTestMessage(" " + normalizationTestDate + "Synthetic user message")},
		{"date-no-separator", normalizationTestMessage(strings.TrimSuffix(normalizationTestDate, "\n\n") + "Synthetic user message")},
		{"date-crlf", normalizationTestMessage(strings.ReplaceAll(normalizationTestDate, "\n", "\r\n") + "Synthetic user message")},
		{"unknown-reminder", normalizationTestMessage(normalizationTestDate + "Synthetic user message" + unknownReminder)},
		{"partial-reminder", normalizationTestMessage(normalizationTestDate + "Synthetic user message\n\n<system_reminder>\n<context_window>")},
		{"partial-reminder-open-tag", normalizationTestMessage(normalizationTestDate + "Synthetic user message\n\n<system_reminder")},
		{"partial-date", normalizationTestMessage("<current_datetime>2026-12-11T14:23:48.755+08:00\n\nSynthetic user message")},
		{"mismatched-session", normalizationTestMessage(normalizationTestDate + "Synthetic user message" + strings.ReplaceAll(normalizationTestContext, normalizationTestSession, "00000000-0000-4000-8000-000000000002"))},
		{"invalid-context-number", normalizationTestMessage(normalizationTestDate + "Synthetic user message" + strings.Replace(normalizationTestContext, "Context window number: 1", "Context window number: -1", 1))},
		{"unknown-context-field", normalizationTestMessage(normalizationTestDate + "Synthetic user message" + strings.Replace(normalizationTestContext, "\n</context_window>", "\nUnknown field: keep\n</context_window>", 1))},
		{"changed-harness-reminder", normalizationTestMessage(normalizationTestDate + "Synthetic user message" + strings.Replace(normalizationTestHarnessTitle, "Do not skip it.", "Future runtime text.", 1))},
		{"changed-integrations-prose", normalizationTestMessage(normalizationTestDate + "Synthetic user message" + strings.Replace(integrationsTitle, "live status", "future status", 1))},
		{"changed-integrations-entry", normalizationTestMessage(normalizationTestDate + "Synthetic user message" + strings.Replace(integrationsTitle, "\"appliesTo\":", "\"futureField\":", 1))},
		{"changed-integrations-title", normalizationTestMessage(normalizationTestDate + "Synthetic user message" + strings.Replace(integrationsTitle, "Do not skip it.", "Future runtime text.", 1))},
		{"partial-integrations-title", normalizationTestMessage(normalizationTestDate + "Synthetic user message" + strings.TrimSuffix(integrationsTitle, "</system_reminder>"))},
		{"integrations-trailing-user-text", normalizationTestMessage(normalizationTestDate + "Synthetic user message" + integrationsTitle + "\nKeep this user text")},
		{"integrations-without-date", normalizationTestMessage("User-authored reminder example" + integrationsTitle)},
		{"ambiguous-copied-integrations-wrapper", normalizationTestMessage(normalizationTestDate + normalizationTestDate + "User-authored complete wrapper" + integrationsTitle)},
		{"ambiguous-copied-wrapper-without-runtime-tail", normalizationTestMessage(normalizationTestDate + normalizationTestDate + "User-authored complete wrapper" + normalizationTestContext)},
		{"non-user-role", []any{map[string]any{"role": "system", "content": normalizationTestDate + "User example"}}},
		{"multiple-messages", []any{map[string]any{"role": "user", "content": normalizationTestDate + "First"}, map[string]any{"role": "user", "content": "Second"}}},
		{"mixed-parts", []any{map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": normalizationTestDate + "First"}, map[string]any{"type": "image", "content": "synthetic-image-reference"}}}}},
		{"multiple-text-parts", []any{map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": normalizationTestDate + "First"}, map[string]any{"type": "text", "content": "Second"}}}}},
		{"ambiguous-message-content-and-parts", []any{map[string]any{"role": "user", "content": normalizationTestDate + "First", "parts": []any{map[string]any{"type": "text", "content": "Second"}}}}},
		{"ambiguous-part-content-and-text", []any{map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": normalizationTestDate + "First", "text": "Second"}}}}},
		{"bare-content-string", normalizationTestDate + "Synthetic user message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := normalizationTestRecords(tc.input)
			turn := normalizationTestTurn(t, records, Options{Target: target.CLI, CaptureContent: "full", MaxChars: 20000})
			reason, hasReason := turn.ExtraAttributes["copilot.input.reason"].(string)
			if turn.ExtraAttributes["copilot.input.normalization"] != "preserved" || !hasReason || reason == "" {
				t.Fatalf("unknown input was not preserved and marked: %v", turn.ExtraAttributes)
			}
			if turn.ExtraAttributes["copilot.input.template"] != nil {
				t.Fatal("an unknown format claimed a recognized template")
			}
			want := decodeContent(tc.input)
			if !reflect.DeepEqual(turn.InputMessages, want) || turn.InputLength != utf8.RuneCountInString(messageText(want)) || turn.InputPreview != privacy.CapturePreview(messageText(want), 20000) {
				t.Fatal("unknown or user-authored input was partially stripped")
			}
		})
	}
}

func TestCopilotMissingRootInputDoesNotCopyModelContext(t *testing.T) {
	turn := normalizationTestTurn(t, normalizationTestRecords(nil), Options{Target: target.CLI, CaptureContent: "full", MaxChars: 20000})
	if turn.InputMessages != nil || turn.InputPreview != "" || turn.InputLength != 0 || turn.ExtraAttributes["copilot.input.normalization"] != "missing" {
		t.Fatal("missing root input was filled from model context")
	}
	if len(turn.LLMCalls) != 1 || turn.LLMCalls[0].InputMessages == nil || turn.LLMCalls[0].Usage.InputTokens != 19091 {
		t.Fatal("missing root input suppressed valid model data")
	}
}

func TestCopilotRootExtractionPreservesLLMAndMetrics(t *testing.T) {
	for name, tail := range map[string]string{"cli": normalizationTestContext, "harness": normalizationTestIntegrationsTitle(t)} {
		t.Run(name, func(t *testing.T) {
			wrapped := normalizationTestDate + "Synthetic user message" + tail
			options := Options{Target: target.CLI, CaptureContent: "full", MaxChars: 20000}
			records := normalizationTestRecords(normalizationTestMessage(wrapped))
			controlRecords := normalizationTestRecords(normalizationTestMessage("Control root input"))
			for _, source := range [][]Record{records, controlRecords} {
				source[1].Attributes["gen_ai.input.messages"] = normalizationTestMessage(wrapped)
			}
			turn := normalizationTestTurn(t, records, options)
			control := normalizationTestTurn(t, controlRecords, options)
			if !reflect.DeepEqual(turn.LLMCalls, control.LLMCalls) || !reflect.DeepEqual(turn.Usage, control.Usage) {
				t.Fatal("root extraction changed model messages, model metadata, or usage")
			}
			if !reflect.DeepEqual(turn.LLMCalls[0].InputMessages, normalizationTestMessage(wrapped)) {
				t.Fatal("root extraction changed the original LLM input")
			}
			builder := semantic.Builder{ScopeName: "input-normalization-test"}
			spans, controlSpans := builder.Build(turn), builder.Build(control)
			if !reflect.DeepEqual(spans[1].Attributes, controlSpans[1].Attributes) || !reflect.DeepEqual(metrics.Build(spans), metrics.Build(controlSpans)) {
				t.Fatal("root extraction changed exported model attributes or derived metrics")
			}
			if spans[1].Attributes["copilot.input.normalization"] != nil {
				t.Fatal("root-only normalization marker leaked onto an LLM span")
			}
		})
	}
}

func TestCopilotRootExtractionRespectsContentCaptureAndPrivacy(t *testing.T) {
	const original = "Synthetic input password=synthetic-password-value \u4f60\u597d"
	for _, mode := range []string{"none", "preview", "full"} {
		for _, maxChars := range []int{12, 20000} {
			t.Run(mode+"/"+strconv.Itoa(maxChars), func(t *testing.T) {
				options := Options{Target: target.CLI, CaptureContent: mode, MaxChars: maxChars}
				turn := normalizationTestTurn(t, normalizationTestRecords(normalizationTestMessage(normalizationTestDate+original+normalizationTestContext)), options)
				if turn.ExtraAttributes["copilot.input.normalization"] != "extracted" || turn.InputLength != utf8.RuneCountInString(original) {
					t.Fatal("capture or truncation prevented extraction of the complete source input")
				}
				if mode == "none" {
					if turn.InputMessages != nil || turn.InputPreview != "" || turn.LLMCalls[0].InputMessages != nil || turn.LLMCalls[0].InputPreview != "" {
						t.Fatal("disabled capture retained content")
					}
					return
				}
				encoded, _ := json.Marshal(turn.InputMessages)
				if strings.Contains(string(encoded), "synthetic-password-value") || strings.Contains(turn.InputPreview, "synthetic-password-value") || strings.Contains(string(encoded), "<current_datetime>") {
					t.Fatal("extraction bypassed privacy filtering or occurred after truncation")
				}
				if !reflect.DeepEqual(turn.InputMessages, privacy.CaptureValue(normalizationTestMessage(original), maxChars)) {
					t.Fatal("extracted input differs from normal capture-policy output")
				}
			})
		}
	}
}
