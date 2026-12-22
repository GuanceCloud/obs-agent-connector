package receiver

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

const (
	interactionQuestion = "Keep <customer id=\"7\">original XML</customer>.\nList files only."
	interactionID       = "01234567-89ab-4cde-8f01-23456789abcd"
	interactionTrace    = "22222222222222222222222222222222"
	interactionLLMInput = `[{"role":"user","parts":[{"type":"text","content":"Native model <xml/> context"}]}]`
)

func interactionConfig(name string) config.Config {
	cfg := fakeConfig()
	cfg.Target, cfg.Enabled, cfg.CaptureContent, cfg.MaxChars = name, true, "full", 20000
	cfg.ResourceAttributes = map[string]any{"agent_id": "synthetic-agent"}
	return cfg
}

func interactionProcessor(t *testing.T, cfg config.Config, now *time.Time, store *workflowStore) *Processor {
	t.Helper()
	o := processorOptions{Config: cfg, Now: func() time.Time { return *now }, SettleDelay: -1}
	if store != nil {
		o.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			store.receive(t, req)
			return workflowOK(), nil
		})}
	}
	p := newProcessor(o, false)
	t.Cleanup(p.engine.cancel)
	return p
}

func interactionMessages(text string) string {
	return string(encoded([]any{map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": text}}}}))
}

func interactionWrappedQuestion() string {
	return "<current_datetime>2026-12-18T13:40:42.950+08:00</current_datetime>\n\n" + interactionQuestion +
		"\n\n<system_reminder>\n<context_window>\nFirst context window id: session-1:v2:0\nCurrent context window id: session-1:v2:0\nContext window number: 1\n</context_window>\n</system_reminder>"
}

// Each packet is one real native invocation and one model operation. Harness
// packets include their native Host anchor; source and continuation keep their
// own original Trace/Span identities throughout adaptation.
func interactionPacket(t *testing.T, name, trace, session, interaction string, input *string, user bool) []byte {
	t.Helper()
	packet, spans := processorJSON(t, ancestrySubset(t, nativeRequest(true), 0, 1))
	root, chat := spans[0].(map[string]any), spans[1].(map[string]any)
	for _, value := range spans {
		value.(map[string]any)["traceId"] = trace
	}
	root["attributes"] = []any{retryAttribute("gen_ai.operation.name", "invoke_agent"), retryAttribute("gen_ai.conversation.id", session), retryAttribute("github.copilot.turn_count", int64(1))}
	if interaction != "" {
		addProcessorAttr(root, "github.copilot.interaction_id", interaction)
	}
	if input != nil {
		addProcessorAttr(root, "gen_ai.input.messages", *input)
	}
	addProcessorAttr(root, "gen_ai.output.messages", `[{"role":"assistant","parts":[{"type":"text","content":"Native final response"}]}]`)
	addProcessorAttr(chat, "gen_ai.input.messages", interactionLLMInput)
	addProcessorAttr(chat, "gen_ai.output.messages", `[{"role":"assistant","parts":[{"type":"text","content":"Native model response"}]}]`)
	if user {
		root["events"] = []any{map[string]any{"name": "github.copilot.user.message", "timeUnixNano": root["startTimeUnixNano"], "attributes": []any{
			retryAttribute("github.copilot.user.message.interaction_id", interaction), retryAttribute("github.copilot.user.message.source", "user"),
		}}}
	}
	if name == target.VSCode {
		root["parentSpanId"] = "aaaaaaaaaaaaaaaa"
		scope := packet["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)
		scope["spans"] = append(spans, map[string]any{"traceId": trace, "spanId": "aaaaaaaaaaaaaaaa", "name": "vscode.agent_host.session", "startTimeUnixNano": "1700000000000000000", "endTimeUnixNano": "1700000000000002000"})
	}
	return encoded(packet)
}

func interactionRoot(t *testing.T, p *Processor, trace string) otlp.Span {
	t.Helper()
	for _, s := range batchSpans(t, p.engine) {
		if hex.EncodeToString(s.TraceID) == trace && s.Name == "invoke_agent" && hex.EncodeToString(s.SpanID) == ancestryMain.root {
			return s
		}
	}
	t.Fatalf("missing native root for %s", trace)
	return otlp.Span{}
}

func interactionNativeFields(t *testing.T, p *Processor, trace string) (otlp.Span, []byte) {
	t.Helper()
	for _, b := range p.engine.batches {
		for _, span := range batchSpansIn(t, b) {
			if hex.EncodeToString(span.TraceID) == trace && span.Name == "llm" {
				return span, append([]byte(nil), b.MetricsPayload...)
			}
		}
	}
	t.Fatal("missing continuation model/batch")
	return otlp.Span{}, nil
}

func batchSpansIn(t *testing.T, b *batch) []otlp.Span {
	t.Helper()
	request, err := wire.DecodeExportTraceServiceRequest(b.TracePayload)
	if err != nil {
		t.Fatal(err)
	}
	var spans []otlp.Span
	for _, rs := range request.ResourceSpans {
		for _, scope := range rs.ScopeSpans {
			spans = append(spans, scope.Spans...)
		}
	}
	return spans
}

func TestInteractionInputEnrichmentAcrossTargetsAndTransports(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			t.Run(name+"/"+media, func(t *testing.T) {
				now := time.Unix(1800000000, 0)
				store := &workflowStore{}
				cfg := interactionConfig(name)
				p := interactionProcessor(t, cfg, &now, store)
				input := interactionMessages(interactionWrappedQuestion())
				source := interactionPacket(t, name, testTrace, "session-1", interactionID, &input, true)
				continuation := interactionPacket(t, name, interactionTrace, "session-1", interactionID, nil, false)
				ancestryProcess(t, p, media, source)
				ancestryPrepare(t, p, 4)
				sourceRoot := interactionRoot(t, p, testTrace)
				ancestryProcess(t, p, media, continuation)
				ancestryPrepare(t, p, 4)
				root := interactionRoot(t, p, interactionTrace)
				for key, want := range map[string]string{
					"copilot.input.source": "interaction_user_input", "copilot.input.native_state": "missing", "copilot.input.state": "present",
					"copilot.input.source_trace_id": testTrace, "copilot.input.source_span_id": ancestryMain.root,
					"gen_ai.input.messages": stringAttr(sourceRoot, "gen_ai.input.messages"),
					"input_preview":         stringAttr(sourceRoot, "input_preview"), "gtrace.observation.input": stringAttr(sourceRoot, "gtrace.observation.input"),
				} {
					if got := stringAttr(root, key); got != want || want == "" {
						t.Fatalf("associated root %s = %q, expected %q", key, got, want)
					}
				}
				if stringAttr(root, "copilot.input.missing_reason") != "" || !strings.Contains(stringAttr(root, "input_preview"), "<customer") {
					t.Fatal("association lost provenance consistency or user XML")
				}
				if got, _ := protoIntAttribute(root, "input_length"); got != int64(utf8.RuneCountInString(interactionQuestion)) {
					t.Fatal("associated input length was not derived with its content", got)
				}
				control := interactionProcessor(t, cfg, &now, nil)
				ancestryProcess(t, control, media, continuation)
				ancestryPrepare(t, control, 4)
				gotModel, gotMetrics := interactionNativeFields(t, p, interactionTrace)
				wantModel, wantMetrics := interactionNativeFields(t, control, interactionTrace)
				var gotInput, wantInput any
				_ = json.Unmarshal([]byte(stringAttr(gotModel, "gen_ai.input.messages")), &gotInput)
				_ = json.Unmarshal([]byte(interactionLLMInput), &wantInput)
				if !reflect.DeepEqual(gotModel, wantModel) || !bytes.Equal(gotMetrics, wantMetrics) || !reflect.DeepEqual(gotInput, wantInput) {
					t.Fatal("root enrichment changed the actual LLM or derived metrics")
				}
				if !bytes.Equal(root.TraceID, wantModel.TraceID) || hex.EncodeToString(root.SpanID) != ancestryMain.root || len(root.ParentSpanID) != 0 {
					t.Fatal("associated input changed native root identity or ancestry")
				}
				for i := 0; i < 8 && len(p.engine.batches) > 0; i++ {
					_, _ = p.engine.uploadOne()
					now = now.Add(time.Millisecond)
				}
				if len(store.traces) != 4 || len(p.engine.batches) != 0 || store.tokens != 36 || len(store.points) != 2 {
					t.Fatal("local OTLP transport changed identities, true Token or operation count")
				}
				before := len(store.traces)
				ancestryProcess(t, p, media, source)
				ancestryProcess(t, p, media, continuation)
				ancestryPrepare(t, p, 4)
				_, _ = p.engine.uploadOne()
				if len(store.traces) != before || len(p.engine.batches) != 0 || p.engine.used > p.engine.o.MemoryMaxBytes {
					t.Fatal("association replay resent a root or exceeded the shared memory bound")
				}
			})
		}
	}
}

func TestInteractionInputEnrichmentUsesObservedRetryFixtures(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		prefix := "cli"
		if name == target.VSCode {
			prefix = "harness"
		}
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			t.Run(name+"/"+media, func(t *testing.T) {
				now := time.Unix(1800000000, 0)
				body := requestFixture(t, prefix+"-subagent-retry")
				p := interactionProcessor(t, interactionConfig(name), &now, nil)
				ancestryProcess(t, p, media, body)
				ancestryPrepare(t, p, 20)
				var associated, source, child otlp.Span
				for _, span := range batchSpans(t, p.engine) {
					if span.Name != "invoke_agent" {
						continue
					}
					if len(span.ParentSpanID) != 0 {
						child = span
					} else if stringAttr(span, "copilot.invocation.trigger") == "user" {
						source = span
					} else {
						associated = span
					}
				}
				if stringAttr(associated, "copilot.input.source") != "interaction_user_input" || stringAttr(associated, "gen_ai.input.messages") != stringAttr(source, "gen_ai.input.messages") || stringAttr(associated, "copilot.input.source_trace_id") != hex.EncodeToString(source.TraceID) {
					t.Fatal("observed root retry did not receive its explicitly associated user question")
				}
				if stringAttr(child, "copilot.input.source") == "interaction_user_input" || stringAttr(child, "copilot.input.state") != "missing" {
					t.Fatal("main question was copied onto the actual child Agent invocation")
				}
				// The control has no configured Agent identity, so it cannot seed
				// associations. Every native operation other than the main retry
				// root must be byte-for-byte identical to that control.
				cfg := interactionConfig(name)
				cfg.ResourceAttributes = nil
				control := interactionProcessor(t, cfg, &now, nil)
				ancestryProcess(t, control, media, body)
				ancestryPrepare(t, control, 20)
				got, want := map[string]otlp.Span{}, map[string]otlp.Span{}
				for _, span := range batchSpans(t, p.engine) {
					got[hex.EncodeToString(span.TraceID)+"/"+hex.EncodeToString(span.SpanID)] = span
				}
				for _, span := range batchSpans(t, control.engine) {
					want[hex.EncodeToString(span.TraceID)+"/"+hex.EncodeToString(span.SpanID)] = span
				}
				if len(got) != len(want) || len(got) == 0 {
					t.Fatal("association changed the native operation set")
				}
				for id, span := range got {
					if id == hex.EncodeToString(associated.TraceID)+"/"+hex.EncodeToString(associated.SpanID) {
						continue
					}
					if !reflect.DeepEqual(span, want[id]) {
						t.Fatal("association changed a model, child or original user root", id)
					}
				}
			})
		}
	}
}

func TestInteractionInputAssociationRequiresExactIdentityAndSource(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, scenario := range []string{"different-session", "different-interaction", "different-agent", "different-target", "missing-agent", "missing-interaction", "invalid-interaction", "conflicting-interaction", "no-user-trigger", "source-is-system"} {
			t.Run(name+"/"+scenario, func(t *testing.T) {
				now := time.Unix(1800000000, 0)
				cfg := interactionConfig(name)
				if scenario == "missing-agent" {
					cfg.ResourceAttributes = nil
				}
				p := interactionProcessor(t, cfg, &now, nil)
				input := interactionMessages(interactionQuestion)
				user := scenario != "no-user-trigger"
				if scenario == "source-is-system" {
					input = strings.Replace(input, `"role":"user"`, `"role":"system"`, 1)
				}
				ancestryProcess(t, p, "application/json", interactionPacket(t, name, testTrace, "session-1", interactionID, &input, user))
				ancestryPrepare(t, p, 4)
				session, interaction := "session-1", interactionID
				switch scenario {
				case "different-session":
					session = "independent-session"
				case "different-interaction":
					interaction = "fedcba98-7654-4321-8abc-987654321012"
				case "different-agent":
					p.engine.cfg.ResourceAttributes = map[string]any{"agent_id": "another-agent"}
				case "different-target":
					if name == target.CLI {
						p.engine.cfg.Target = target.VSCode
					} else {
						p.engine.cfg.Target = target.CLI
					}
				case "missing-interaction":
					interaction = ""
				case "invalid-interaction":
					interaction = "not-a-valid-interaction"
				}
				body := interactionPacket(t, name, interactionTrace, session, interaction, nil, false)
				if scenario == "conflicting-interaction" {
					packet, spans := processorJSON(t, body)
					addProcessorAttr(spans[1].(map[string]any), "github.copilot.interaction_id", "fedcba98-7654-4321-8abc-987654321012")
					body = encoded(packet)
				}
				ancestryProcess(t, p, "application/json", body)
				ancestryPrepare(t, p, 4)
				root := interactionRoot(t, p, interactionTrace)
				if stringAttr(root, "copilot.input.source") == "interaction_user_input" || stringAttr(root, "input_preview") != "" || stringAttr(root, "copilot.input.state") != "missing" {
					t.Fatal("an unproven association supplied a question", scenario, stringAttr(root, "input_preview"))
				}
			})
		}
	}
}

func TestInteractionInputPreservesActualEmptyAndNotificationInputs(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, scenario := range []string{"actual-input", "explicit-empty", "system-notification", "empty-system-notification", "filtered-actual-input"} {
			t.Run(name+"/"+scenario, func(t *testing.T) {
				if scenario == "filtered-actual-input" {
					policy := filepath.Join(t.TempDir(), "policy.json")
					if err := os.WriteFile(policy, []byte(`{"privacy":{"defaults":{"rules":[{"id":"target-only","fieldPath":"gen_ai.input.messages.0.parts.0.content","pattern":"drop-me","action":"drop"}]}}}`), 0600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policy)
				}
				now := time.Unix(1800000000, 0)
				p := interactionProcessor(t, interactionConfig(name), &now, nil)
				input := interactionMessages(interactionQuestion)
				ancestryProcess(t, p, "application/json", interactionPacket(t, name, testTrace, "session-1", interactionID, &input, true))
				ancestryPrepare(t, p, 4)
				var nativeInput *string
				value := interactionMessages("An actual continuation input")
				if scenario == "explicit-empty" {
					value = "[]"
				}
				if scenario == "filtered-actual-input" {
					value = interactionMessages("drop-me")
				}
				if !strings.Contains(scenario, "system-notification") {
					nativeInput = &value
				}
				body := interactionPacket(t, name, interactionTrace, "session-1", interactionID, nativeInput, false)
				if strings.Contains(scenario, "system-notification") {
					packet, spans := processorJSON(t, body)
					root := spans[0].(map[string]any)
					text := "<system_notification>Actual completion trigger</system_notification>"
					if scenario == "empty-system-notification" {
						text = ""
					}
					root["events"] = []any{map[string]any{"name": "github.copilot.system.notification", "timeUnixNano": root["startTimeUnixNano"], "attributes": []any{retryAttribute("github.copilot.message", text)}}}
					body = encoded(packet)
				}
				ancestryProcess(t, p, "application/json", body)
				ancestryPrepare(t, p, 4)
				root := interactionRoot(t, p, interactionTrace)
				if stringAttr(root, "copilot.input.source") == "interaction_user_input" || strings.Contains(stringAttr(root, "input_preview"), "customer") {
					t.Fatal("an actual/empty/system input was replaced by the original question")
				}
				if scenario == "actual-input" && stringAttr(root, "input_preview") != "An actual continuation input" || scenario == "system-notification" && !strings.Contains(stringAttr(root, "input_preview"), "Actual completion trigger") || scenario == "explicit-empty" && stringAttr(root, "copilot.input.state") != "empty" {
					t.Fatal("the actual native input semantics changed", scenario)
				}
			})
		}
	}
}

func TestInteractionInputDoesNotWaitRewriteOrCrossExpiredSources(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, scenario := range []string{"continuation-before-source", "expired-source", "conflicting-user-questions", "masked-conflicting-user-questions", "restarted-processor"} {
			t.Run(name+"/"+scenario, func(t *testing.T) {
				if scenario == "masked-conflicting-user-questions" {
					policy := filepath.Join(t.TempDir(), "policy.json")
					if err := os.WriteFile(policy, []byte(`{"privacy":{"defaults":{"rules":[{"id":"mask","pattern":"alpha|beta","action":"replace","replacement":"masked"}]}}}`), 0600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policy)
				}
				now := time.Unix(1800000000, 0)
				cfg := interactionConfig(name)
				p := interactionProcessor(t, cfg, &now, nil)
				input := interactionMessages(interactionQuestion)
				if scenario == "masked-conflicting-user-questions" {
					input = interactionMessages("Secret alpha")
				}
				source := interactionPacket(t, name, testTrace, "session-1", interactionID, &input, true)
				continuation := interactionPacket(t, name, interactionTrace, "session-1", interactionID, nil, false)
				if scenario == "continuation-before-source" {
					ancestryProcess(t, p, "application/json", continuation)
					ancestryPrepare(t, p, 4)
					if stringAttr(interactionRoot(t, p, interactionTrace), "copilot.input.state") != "missing" {
						t.Fatal("source-free continuation was blocked or invented an input")
					}
				}
				ancestryProcess(t, p, "application/json", source)
				ancestryPrepare(t, p, 4)
				switch scenario {
				case "expired-source":
					now = now.Add(29 * time.Minute)
					hit := interactionPacket(t, name, "33333333333333333333333333333333", "session-1", interactionID, nil, false)
					ancestryProcess(t, p, "application/json", hit)
					ancestryPrepare(t, p, 4)
					if stringAttr(interactionRoot(t, p, "33333333333333333333333333333333"), "copilot.input.source") != "interaction_user_input" {
						t.Fatal("source expired before its thirty-minute lifetime")
					}
					now = now.Add(2 * time.Minute)
				case "conflicting-user-questions", "masked-conflicting-user-questions":
					other := interactionMessages("A different actual user question")
					if scenario == "masked-conflicting-user-questions" {
						other = interactionMessages("Secret beta")
					}
					ancestryProcess(t, p, "application/json", interactionPacket(t, name, "33333333333333333333333333333333", "session-1", interactionID, &other, true))
					ancestryPrepare(t, p, 4)
				case "restarted-processor":
					p = interactionProcessor(t, cfg, &now, nil)
				}
				ancestryProcess(t, p, "application/json", continuation)
				ancestryPrepare(t, p, 4)
				root := interactionRoot(t, p, interactionTrace)
				if stringAttr(root, "copilot.input.state") != "missing" || stringAttr(root, "copilot.input.source") == "interaction_user_input" {
					t.Fatal("an unavailable or conflicting source was used, or an earlier continuation was rewritten", scenario)
				}
				if p.engine.used > p.engine.o.MemoryMaxBytes {
					t.Fatal("interaction cache escaped the existing memory budget")
				}
			})
		}
	}
}

func TestInteractionInputCacheHonorsContentPrivacyAndRevision(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, scenario := range []string{"none", "user-disabled", "source-path-drop", "preview-path-drop", "redaction-once", "changed-policy"} {
			t.Run(name+"/"+scenario, func(t *testing.T) {
				policyPath := filepath.Join(t.TempDir(), "privacy.json")
				t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policyPath)
				policy := `{}`
				switch scenario {
				case "user-disabled":
					policy = `{"privacy":{"defaults":{"categories":{"userInput":false}}}}`
				case "source-path-drop":
					policy = `{"privacy":{"defaults":{"rules":[{"id":"drop-body","fieldPath":"gen_ai.input.messages.0.parts.0.content","action":"drop"}]}}}`
				case "preview-path-drop":
					policy = `{"privacy":{"defaults":{"rules":[{"id":"drop-preview","fieldPath":"input_preview","action":"drop"}]}}}`
				case "redaction-once":
					policy = `{"privacy":{"defaults":{"rules":[{"id":"safe","pattern":"List","action":"replace","replacement":"List safe"}]}}}`
				}
				if err := os.WriteFile(policyPath, []byte(policy), 0600); err != nil {
					t.Fatal(err)
				}
				now := time.Unix(1800000000, 0)
				cfg := interactionConfig(name)
				if scenario == "none" {
					cfg.CaptureContent = "none"
				}
				p := interactionProcessor(t, cfg, &now, nil)
				input := interactionMessages(interactionQuestion)
				ancestryProcess(t, p, "application/json", interactionPacket(t, name, testTrace, "session-1", interactionID, &input, true))
				ancestryPrepare(t, p, 4)
				source := interactionRoot(t, p, testTrace)
				if scenario == "changed-policy" {
					if err := os.WriteFile(policyPath, []byte(`{"privacy":{"defaults":{"rules":[{"id":"new","pattern":"customer","action":"replace","replacement":"anonymous"}]}}}`), 0600); err != nil {
						t.Fatal(err)
					}
				}
				ancestryProcess(t, p, "application/json", interactionPacket(t, name, interactionTrace, "session-1", interactionID, nil, false))
				ancestryPrepare(t, p, 4)
				root := interactionRoot(t, p, interactionTrace)
				if scenario == "redaction-once" {
					if stringAttr(root, "copilot.input.source") != "interaction_user_input" || stringAttr(root, "gen_ai.input.messages") != stringAttr(source, "gen_ai.input.messages") || stringAttr(root, "input_preview") != stringAttr(source, "input_preview") || !strings.Contains(stringAttr(root, "input_preview"), "List safe") || strings.Contains(stringAttr(root, "input_preview"), "List safe safe") {
						t.Fatal("cached question bypassed privacy or applied a non-idempotent replacement twice")
					}
				} else if scenario == "preview-path-drop" {
					if stringAttr(root, "input_preview") != "" || stringAttr(root, "gtrace.observation.input") != "" {
						t.Fatal("a dropped preview reappeared through interaction association")
					}
				} else if stringAttr(root, "copilot.input.source") == "interaction_user_input" || stringAttr(root, "gen_ai.input.messages") != "" || stringAttr(root, "input_preview") != "" {
					t.Fatalf("disabled, filtered or stale-policy content was restored (%s): source=%q, associated=%q, preview=%q", scenario, stringAttr(source, "gen_ai.input.messages"), stringAttr(root, "gen_ai.input.messages"), stringAttr(root, "input_preview"))
				}
			})
		}
	}
}
