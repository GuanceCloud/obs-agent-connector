package receiver

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

func upstreamPrivacyPolicy(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", path)
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func upstreamPrivacyPacket(t *testing.T, name, input, output string) []byte {
	t.Helper()
	question := interactionMessages("User task")
	packet, spans := processorJSON(t, interactionPacket(t, name, testTrace, "session-1", interactionID, &question, true))
	chat := spans[1].(map[string]any)
	for key, value := range map[string]string{privacy.InputMessages: input, privacy.OutputMessages: output} {
		if value == "" {
			continue
		}
		var attrs []any
		for _, attr := range chat["attributes"].([]any) {
			if attr.(map[string]any)["key"] != key {
				attrs = append(attrs, attr)
			}
		}
		chat["attributes"] = attrs
		addProcessorAttr(chat, key, value)
	}
	return encoded(packet)
}

func upstreamPrivacyLLM(t *testing.T, p *Processor) otlp.Span {
	t.Helper()
	for _, span := range batchSpans(t, p.engine) {
		if span.Name == "llm" {
			if hex.EncodeToString(span.TraceID) != testTrace || hex.EncodeToString(span.SpanID) != ancestryMain.chat {
				t.Fatal("privacy processing changed native IDs")
			}
			for key, want := range map[string]int64{"gen_ai.usage.input_tokens": 11, "gen_ai.usage.output_tokens": 7} {
				if got, ok := retryIntAttribute(span, key); !ok || got != want {
					t.Fatalf("privacy processing changed %s: %d, %v", key, got, ok)
				}
			}
			return span
		}
	}
	t.Fatal("privacy processing omitted the model span")
	return otlp.Span{}
}

func TestUpstreamPrivacyKeepsIndependentMessageCategories(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			for _, test := range []struct {
				name, category, input, output, field string
				want                                 []string
			}{
				{
					name: "mixed input", category: "userInput", field: privacy.InputMessages,
					input: `[{"role":"user","parts":[{"type":"text","content":"PRIVATE_USER"}]},{"role":"assistant","parts":[{"type":"text","content":"PUBLIC_ASSISTANT"}]},{"role":"tool","parts":[{"type":"text","content":"PUBLIC_TOOL"}]},{"role":"system","parts":[{"type":"text","content":"PUBLIC_SYSTEM"}]}]`,
					want:  []string{"PUBLIC_ASSISTANT", "PUBLIC_TOOL", "PUBLIC_SYSTEM"},
				},
				{
					name: "tool call output", category: "assistantOutput", field: privacy.OutputMessages,
					input:  interactionMessages("Allowed user"),
					output: `[{"role":"assistant","parts":[{"type":"text","content":"PRIVATE_ASSISTANT"},{"type":"tool_call","id":"call-7","name":"lookup","arguments":{"query":"PUBLIC_ARGUMENTS"}}]}]`,
					want:   []string{"PUBLIC_ARGUMENTS"},
				},
				{
					name: "map tool result", category: "userInput", field: privacy.InputMessages,
					input: `[{"role":"tool","content":{"value":"PUBLIC_TOOL_MAP","count":2}}]`,
					want:  []string{"PUBLIC_TOOL_MAP"},
				},
				{
					name: "future role fields", category: "userInput", field: privacy.InputMessages,
					input: `[{"role":"assistant","refusal":"PUBLIC_REFUSAL","future_payload":{"value":"PUBLIC_ASSISTANT_FUTURE"}},{"role":"system","future_payload":{"value":"PUBLIC_SYSTEM_FUTURE"}}]`,
					want:  []string{"PUBLIC_REFUSAL", "PUBLIC_ASSISTANT_FUTURE", "PUBLIC_SYSTEM_FUTURE"},
				},
			} {
				t.Run(name+"/"+media+"/"+test.name, func(t *testing.T) {
					upstreamPrivacyPolicy(t, fmt.Sprintf(`{"privacy":{"defaults":{"categories":{%q:false},"rules":[{"id":"private-risk","pattern":"PRIVATE_[A-Z_]+","action":"mask","riskType":"private-test"}]}}}`, test.category))
					now := time.Unix(1800000000, 0)
					p := interactionProcessor(t, interactionConfig(name), &now, nil)
					ancestryProcess(t, p, media, upstreamPrivacyPacket(t, name, test.input, test.output))
					ancestryPrepare(t, p, 4)
					span := upstreamPrivacyLLM(t, p)
					body := stringAttr(span, test.field)
					for _, want := range test.want {
						if !strings.Contains(body, want) {
							t.Fatalf("independently enabled category was omitted: %s", body)
						}
					}
					if test.name == "map tool result" {
						var messages []map[string]any
						if err := json.Unmarshal([]byte(body), &messages); err != nil {
							t.Fatal(err)
						}
						result, ok := messages[0]["content"].(map[string]any)
						if !ok || result["count"] != float64(2) {
							t.Fatal("privacy changed an actual tool-result number into a string")
						}
					}
					if strings.Contains(body, "PRIVATE_") || stringAttr(span, "gtrace.risk.findings") != "" {
						t.Fatal("disabled content or its risk findings reached the model span")
					}
					if stringAttr(span, "copilot."+strings.Split(test.field, ".")[1]+".state") == "disabled" {
						t.Fatal("a retained mixed-category body was marked entirely disabled")
					}
				})
			}
		}
	}
}

func TestUpstreamPrivacyTargetOverridesKeepIndexedPaths(t *testing.T) {
	upstreamPrivacyPolicy(t, `{"privacy":{"defaults":{"categories":{"userInput":false},"rules":[{"id":"indexed-tool","fieldPath":"gen_ai.input.messages.1.parts.0.content","pattern":"PUBLIC_TOOL","action":"replace","replacement":"DEFAULT_SAFE"}]},"agents":{"copilot-cli":{"rules":[{"id":"indexed-tool","replacement":"CLI_SAFE"}]}}}}`)
	input := `[{"role":"user","parts":[{"type":"text","content":"PRIVATE_USER"}]},{"role":"tool","parts":[{"type":"text","content":"PUBLIC_TOOL"}]}]`
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			p := interactionProcessor(t, interactionConfig(name), &now, nil)
			ancestryProcess(t, p, "application/json", upstreamPrivacyPacket(t, name, input, ""))
			pending := p.engine.traces[testTrace].Records[testTrace+"/"+ancestryMain.chat].Record.Attributes[privacy.InputMessages]
			var expected any
			if err := json.Unmarshal([]byte(input), &expected); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(pending, expected) {
				t.Fatalf("ingress rewrote structured history before indexed policy evaluation: %s", encoded(pending))
			}
			ancestryPrepare(t, p, 4)
			span := upstreamPrivacyLLM(t, p)
			want := "DEFAULT_SAFE"
			if name == target.CLI {
				want = "CLI_SAFE"
			}
			body := stringAttr(span, privacy.InputMessages)
			if !strings.Contains(body, want) || strings.Contains(body, "PRIVATE_USER") || strings.Contains(body, "PUBLIC_TOOL") {
				t.Fatalf("shared/target policy or original array indices changed: %s", body)
			}
		})
	}
}

func TestUpstreamPrivacyClosedPolicyAndMalformedDisabledMessages(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			upstreamPrivacyPolicy(t, `{"privacy":{"defaults":{"categories":{"unknownCategory":true}}}}`)
			now := time.Unix(1800000000, 0)
			p := interactionProcessor(t, interactionConfig(name), &now, nil)
			ancestryProcess(t, p, "application/json", upstreamPrivacyPacket(t, name, interactionMessages("PRIVATE_USER"), interactionMessages("PRIVATE_OUTPUT")))
			if bytes.Contains(encoded(p.engine.traces), []byte("PRIVATE_")) {
				t.Fatal("closed policy retained content in its pending trace")
			}
			ancestryPrepare(t, p, 4)
			span := upstreamPrivacyLLM(t, p)
			if stringAttr(span, privacy.InputMessages) != "" || stringAttr(span, privacy.OutputMessages) != "" || stringAttr(span, "input_preview") != "" || stringAttr(span, "output_preview") != "" {
				t.Fatal("invalid public privacy policy did not fail closed")
			}
			collector := privacy.NewCollector(name, "full", 1000)
			for _, input := range []any{"plain disabled", `[{"role":"tool"`, `{"unknown":"private"}`, nil} {
				attrs := map[string]any{privacy.InputMessages: input}
				suppressDisabledCategories(attrs, collector)
				if attrs[privacy.InputMessages] != nil {
					t.Fatal("malformed, unstructured, or entirely disabled content survived ingress")
				}
			}
		})
	}
}

func TestUpstreamPrivacyEntirelyDisabledContentIsNotBuffered(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, mode := range []string{"all-categories", "capture-none"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				policy := `{"privacy":{"defaults":{"categories":{"userInput":false,"assistantOutput":false,"toolArguments":false,"toolResults":false,"systemInstructions":false,"attachments":false}}}}`
				cfg := interactionConfig(name)
				if mode == "capture-none" {
					policy, cfg.CaptureContent = `{}`, "none"
				}
				upstreamPrivacyPolicy(t, policy)
				now := time.Unix(1800000000, 0)
				p := interactionProcessor(t, cfg, &now, nil)
				ancestryProcess(t, p, "application/json", upstreamPrivacyPacket(t, name, interactionMessages("PRIVATE_USER"), interactionMessages("PRIVATE_OUTPUT")))
				if bytes.Contains(encoded(p.engine.traces), []byte("PRIVATE_")) {
					t.Fatal("entirely disabled message body was retained in a pending trace")
				}
				ancestryPrepare(t, p, 4)
				span := upstreamPrivacyLLM(t, p)
				if stringAttr(span, privacy.InputMessages) != "" || stringAttr(span, privacy.OutputMessages) != "" || len(p.engine.interactionInputs) != 0 {
					t.Fatal("disabled content entered an exported span or interaction cache")
				}
			})
		}
	}
}

func TestUpstreamPrivacySystemNotificationsUseInstructionCategory(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			for _, enabled := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/system=%t", name, media, enabled), func(t *testing.T) {
					upstreamPrivacyPolicy(t, fmt.Sprintf(`{"privacy":{"defaults":{"categories":{"userInput":false,"systemInstructions":%t}}}}`, enabled))
					now := time.Unix(1800000000, 0)
					p := interactionProcessor(t, interactionConfig(name), &now, nil)
					ancestryProcess(t, p, media, notificationPacket(t))
					ancestryPrepare(t, p, 4)
					root := interactionRoot(t, p, testTrace)
					if got := strings.Contains(stringAttr(root, privacy.InputMessages), "Child finished"); got != enabled {
						t.Fatal("system notification followed userInput instead of systemInstructions")
					}
					if len(p.engine.interactionInputs) != 0 {
						t.Fatal("system notification was retained as an original user task")
					}
				})
			}
		}
	}
}

func TestUpstreamPrivacyFilteredNotificationKeepsProvenance(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			for _, invocationInput := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/invocation=%t", name, media, invocationInput), func(t *testing.T) {
					upstreamPrivacyPolicy(t, `{"privacy":{"defaults":{"categories":{"systemInstructions":false},"rules":[{"id":"notification-risk","pattern":"Child finished","action":"mask","riskType":"notification-test"}]}}}`)
					now := time.Unix(1800000000, 0)
					p := interactionProcessor(t, interactionConfig(name), &now, nil)
					body := notificationPacket(t)
					if invocationInput {
						packet, spans := processorJSON(t, body)
						addProcessorAttr(spans[0].(map[string]any), privacy.InputMessages, interactionMessages("PUBLIC_INVOCATION"))
						body = encoded(packet)
					}
					ancestryProcess(t, p, media, body)
					if bytes.Contains(encoded(p.engine.traces), []byte("Child finished")) {
						t.Fatal("disabled notification body remained in the pending trace")
					}
					ancestryPrepare(t, p, 4)
					root := interactionRoot(t, p, testTrace)
					state, source := "filtered", "native_event"
					if invocationInput {
						state, source = "present", "native_invocation"
					}
					if stringAttr(root, "copilot.input.state") != state || stringAttr(root, "copilot.input.source") != source || stringAttr(root, "copilot.input.missing_reason") != "" {
						t.Fatal("filtered notification lost provenance or overrode actual invocation input")
					}
					if !invocationInput && stringAttr(root, privacy.InputMessages) != "" {
						t.Fatal("filtered notification content reached the invocation")
					}
					for _, batch := range p.engine.batches {
						for _, forbidden := range []string{"Child finished", filteredNotificationBody, "notification-test"} {
							if bytes.Contains(batch.TracePayload, []byte(forbidden)) {
								t.Fatal("filtered notification body, internal metadata, or finding was exported")
							}
						}
					}
				})
			}
		}
	}
}

func TestUpstreamPrivacyRetryRejectsChangedRules(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			path := upstreamPrivacyPolicy(t, `{}`)
			now := time.Unix(1800000000, 0)
			p := interactionProcessor(t, interactionConfig(name), &now, nil)
			traces, metrics := 0, 0
			p.engine.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				response := workflowOK()
				if strings.HasSuffix(req.URL.Path, "traces") {
					traces++
					response.StatusCode = http.StatusServiceUnavailable
				} else {
					metrics++
				}
				return response, nil
			})}
			ancestryProcess(t, p, "application/json", upstreamPrivacyPacket(t, name, interactionMessages("PRIVATE_USER"), ""))
			ancestryPrepare(t, p, 4)
			if _, err := p.engine.uploadOne(); err != nil {
				t.Fatal(err)
			}
			if traces != 1 || metrics != 1 || len(p.engine.batches) != 1 {
				t.Fatal("fixture did not retain only the failed trace upload")
			}
			if err := os.WriteFile(path, []byte(`{"privacy":{"defaults":{"rules":[{"id":"new-rule","pattern":"PRIVATE_USER","action":"mask"}]}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			now = now.Add(2 * time.Second)
			if _, err := p.engine.uploadOne(); err != nil {
				t.Fatal(err)
			}
			if traces != 1 || metrics != 1 || len(p.engine.batches) != 0 || p.engine.stats.DroppedMetricBatches.Load() != 0 {
				t.Fatal("old-policy trace was retried or completed metrics were resent")
			}
		})
	}
}

func TestUpstreamPrivacySnapshotGuardsBatchesAndInteractionCache(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			path := upstreamPrivacyPolicy(t, `{}`)
			now := time.Unix(1800000000, 0)
			p := interactionProcessor(t, interactionConfig(name), &now, nil)
			calls := 0
			p.engine.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				return workflowOK(), nil
			})}
			input := interactionMessages(interactionQuestion)
			ancestryProcess(t, p, "application/json", interactionPacket(t, name, testTrace, "session-1", interactionID, &input, true))
			ancestryPrepare(t, p, 4)
			oldRevision := privacyKey(p.engine.cfg)
			if len(p.engine.interactionInputs) == 0 {
				t.Fatal("fixture did not retain a filtered interaction input")
			}
			ancestryProcess(t, p, "application/json", interactionPacket(t, name, interactionTrace, "session-1", interactionID, nil, false))
			nowCalls := 0
			p.engine.o.Now = func() time.Time {
				nowCalls++
				if nowCalls == 2 {
					// The expiry check is after the filtering collector was loaded.
					// Model a policy edit in the middle of normalization.
					if err := os.WriteFile(path, []byte(`{"privacy":{"defaults":{"categories":{"userInput":false}}}}`), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return now
			}
			if _, err := p.engine.prepareOne(); err != nil {
				t.Fatal(err)
			}
			p.engine.o.Now = func() time.Time { return now }
			if privacyKey(p.engine.cfg) == oldRevision {
				t.Fatal("fixture did not change the policy during normalization")
			}
			for _, batch := range p.engine.batches {
				if batch.Privacy != oldRevision {
					t.Fatal("old-policy payload was labeled with a later policy revision")
				}
			}
			for len(p.engine.batches) != 0 {
				if _, err := p.engine.uploadOne(); err != nil {
					t.Fatal(err)
				}
			}
			if calls != 0 {
				t.Fatal("old-policy payload was uploaded after the policy changed")
			}
			ancestryProcess(t, p, "application/json", interactionPacket(t, name, "33333333333333333333333333333333", "session-1", interactionID, nil, false))
			ancestryPrepare(t, p, 4)
			root := interactionRoot(t, p, "33333333333333333333333333333333")
			if len(p.engine.interactionInputs) != 0 || stringAttr(root, "copilot.input.source") == "interaction_user_input" || stringAttr(root, privacy.InputMessages) != "" {
				t.Fatal("old-policy cached input was reused after the policy changed")
			}
		})
	}
}
