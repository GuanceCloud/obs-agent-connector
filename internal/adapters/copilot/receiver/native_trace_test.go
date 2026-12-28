package receiver

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

func TestNativeTraceIdentityAndPerCallUsageAcrossRuntimeFixtures(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		prefix := "cli"
		if name == target.VSCode {
			prefix = "harness"
		}
		for _, scenario := range []string{"success", "tool", "provider-retry", "final-error", "cancel", "subagent-retry"} {
			if prefix == "cli" && scenario == "provider-retry" {
				continue // The CLI retry fixture is combined with subagent retry.
			}
			for _, media := range []string{"application/json", "application/x-protobuf"} {
				t.Run(fmt.Sprintf("%s/%s/%s", name, scenario, media), func(t *testing.T) {
					body := requestFixture(t, prefix+"-"+scenario)
					_, source := processorJSON(t, body)
					original := map[string]map[string]any{}
					for _, item := range source {
						s := item.(map[string]any)
						original[s["traceId"].(string)+"/"+s["spanId"].(string)] = s
					}
					now := time.Unix(1800000000, 0)
					p := waitCapacityProcessor(t, name, &now)
					ancestryProcess(t, p, media, body)
					ancestryPrepare(t, p, 32)
					spans := batchSpans(t, p.engine)
					seen := map[string]bool{}
					for _, span := range spans {
						id := hex.EncodeToString(span.TraceID) + "/" + hex.EncodeToString(span.SpanID)
						raw, exists := original[id]
						if !exists || seen[id] || stringAttr(span, "copilot.interaction.role") != "" {
							t.Fatal("native identity was synthesized, merged or emitted twice", id)
						}
						seen[id] = true
						if span.Name != "llm" {
							continue
						}
						for _, key := range []string{"gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens"} {
							want, supplied := requestAttr(raw, key).(int64)
							got, present := protoIntAttribute(span, key)
							if supplied != present || supplied && want != got {
								t.Fatal("model usage was invented, removed or changed", key, want, got)
							}
						}
						if rawInput, ok := requestAttr(raw, "gen_ai.input.messages").(string); ok {
							var want, got any
							if json.Unmarshal([]byte(rawInput), &want) != nil || json.Unmarshal([]byte(stringAttr(span, "gen_ai.input.messages")), &got) != nil || !bytes.Equal(encoded(want), encoded(got)) {
								t.Fatal("LLM original input changed")
							}
						}
						if raw["status"].(map[string]any)["code"] == float64(2) && stringAttr(span, "status") != "error" {
							t.Fatal("failed model retry was discarded")
						}
					}
					if len(spans) == 0 || len(p.engine.traces) != 0 {
						t.Fatal("completed native fixture was withheld awaiting a whole interaction", len(spans), len(p.engine.traces))
					}
					before := len(spans)
					ancestryProcess(t, p, media, body)
					ancestryPrepare(t, p, 8)
					if len(batchSpans(t, p.engine)) != before {
						t.Fatal("duplicate native fixture was re-emitted")
					}
				})
			}
		}
	}
}

func protoIntAttribute(span otlp.Span, name string) (int64, bool) {
	for _, attribute := range span.Attributes {
		if attribute.Key == name && attribute.Value.IntValue != nil {
			return *attribute.Value.IntValue, true
		}
	}
	return 0, false
}

func TestNativeLateOperationsAppendWithoutRootOrMetricReplay(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			t.Run(name+"/"+media, func(t *testing.T) {
				now := time.Unix(1800000000, 0)
				p := waitCapacityProcessor(t, name, &now)
				body := nativeRequest(true)
				ancestryProcess(t, p, media, ancestrySubset(t, body, 0))
				ancestryPrepare(t, p, 2)
				first := ancestryByID(t, p)
				if len(first) != 1 || stringAttr(first[ancestryMain.root], "copilot.native.model_calls.state") != "incomplete" {
					t.Fatal("native omission withheld the root or was not marked")
				}
				now = now.Add(time.Second)
				ancestryProcess(t, p, media, ancestrySubset(t, body, 1, 2))
				ancestryPrepare(t, p, 4)
				if len(ancestryByID(t, p)) != 3 || len(p.engine.batches) != 2 {
					t.Fatal("late model/tool was dropped, repeated the root, or overwrote the root batch")
				}
				ancestryUsage(t, p, 1)
				var workflow uint64
				for _, batch := range p.engine.batches {
					packet, err := wire.DecodeExportMetricsServiceRequest(batch.MetricsPayload)
					if err != nil {
						t.Fatal(err)
					}
					for _, resource := range packet.ResourceMetrics {
						for _, scope := range resource.ScopeMetrics {
							for _, metric := range scope.Metrics {
								if metric.Name == "gen_ai.workflow.duration" {
									for _, point := range metric.Histogram.DataPoints {
										workflow += point.Count
									}
								}
							}
						}
					}
				}
				if workflow != 1 || p.engine.used > p.engine.o.MemoryMaxBytes {
					t.Fatal("root workflow metric was duplicated or memory exceeded its bound", workflow)
				}
				for _, prior := range p.engine.seen {
					if prior.RecordContext != nil && strings.Contains(string(encoded(prior.RecordContext)), "hello") {
						t.Fatal("late-operation cache retained model messages")
					}
				}
			})
		}
	}
}

func notificationPacket(t *testing.T) []byte {
	t.Helper()
	packet, spans := processorJSON(t, nativeRequest(true))
	root := spans[0].(map[string]any)
	root["events"] = []any{map[string]any{"name": "github.copilot.system.notification", "timeUnixNano": "1700000000000000000", "attributes": []any{
		map[string]any{"key": "github.copilot.system.notification.type", "value": map[string]any{"stringValue": "agent_idle"}},
		map[string]any{"key": "github.copilot.message", "value": map[string]any{"stringValue": "<system_notification>Child finished.</system_notification>"}},
	}}}
	addProcessorAttr(spans[1].(map[string]any), "gen_ai.output.messages", `[{"role":"assistant","parts":[{"type":"tool_call","id":"call-1","name":"read_file","arguments":{"limit":2}}]}]`)
	return encoded(packet)
}

func TestNativeContinuationEventAndStructuredOutputAcrossEncodings(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			t.Run(name+"/"+media, func(t *testing.T) {
				now := time.Unix(1800000000, 0)
				p := waitCapacityProcessor(t, name, &now)
				ancestryProcess(t, p, media, notificationPacket(t))
				ancestryPrepare(t, p, 4)
				root := ancestryByID(t, p)[ancestryMain.root]
				if stringAttr(root, "copilot.invocation.trigger") != "system_notification" || stringAttr(root, "copilot.input.source") != "native_event" || !strings.Contains(stringAttr(root, "input_preview"), "Child finished") {
					t.Fatal("actual continuation notification was dropped or treated as missing", stringAttr(root, "copilot.invocation.trigger"), stringAttr(root, "copilot.input.source"))
				}
				if stringAttr(root, "copilot.output.state") != "present" || !strings.Contains(stringAttr(root, "output_preview"), "tool_call") || strings.Contains(stringAttr(root, "output_preview"), "final answer") {
					t.Fatal("structured tool output became empty or a fabricated final reply")
				}
			})
		}
	}
}

func TestNativePolicyDisabledInputDoesNotRecoverNotificationBody(t *testing.T) {
	policy := filepath.Join(t.TempDir(), "privacy.json")
	if err := os.WriteFile(policy, []byte(`{"privacy":{"agents":{"copilot-cli":{"categories":{"userInput":false,"systemInstructions":false}}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policy)
	for _, media := range []string{"application/json", "application/x-protobuf"} {
		t.Run(media, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			p := waitCapacityProcessor(t, target.CLI, &now)
			ancestryProcess(t, p, media, notificationPacket(t))
			ancestryPrepare(t, p, 4)
			for _, span := range batchSpans(t, p.engine) {
				if span.Name == "invoke_agent" || span.Name == "llm" {
					if stringAttr(span, "copilot.input.state") != "disabled" || stringAttr(span, "copilot.input.missing_reason") != "" || stringAttr(span, "gen_ai.input.messages") != "" {
						t.Fatal("disabled input was recovered or mislabeled as producer omission")
					}
				}
			}
			for _, batch := range p.engine.batches {
				if bytes.Contains(batch.TracePayload, []byte("Child finished")) || bytes.Contains(batch.TracePayload, []byte("hello")) {
					t.Fatal("notification fallback bypassed input privacy")
				}
			}
		})
	}
}

func TestNativeInvalidContextAncestryExpiresWithoutBusyLoop(t *testing.T) {
	for _, longChain := range []bool{false, true} {
		t.Run(fmt.Sprintf("long-chain=%t", longChain), func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			p := processorForTest(t, processorOptions{Config: fakeConfig(), Now: func() time.Time { return now }, AncestryWait: time.Second, IncompleteTTL: time.Hour})
			packet, spans := processorJSON(t, ancestrySubset(t, nativeRequest(true), 0))
			spans[0].(map[string]any)["parentSpanId"] = "0000000000000001"
			count := 2
			if longChain {
				count = 130
			}
			for i := 1; i <= count; i++ {
				parent := fmt.Sprintf("%016x", i+1)
				if i == count {
					parent = "0000000000000001"
				}
				spans = append(spans, map[string]any{"traceId": testTrace, "spanId": fmt.Sprintf("%016x", i), "parentSpanId": parent, "name": "plan", "startTimeUnixNano": "1700000000000000000", "endTimeUnixNano": "1700000000000001000", "attributes": []any{
					map[string]any{"key": "gen_ai.operation.name", "value": map[string]any{"stringValue": "plan"}},
				}})
			}
			packet["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"] = spans
			ancestryProcess(t, p, "application/json", encoded(packet))
			ancestryPrepare(t, p, 1)
			if len(p.engine.batches) != 0 {
				t.Fatal("cyclic or excessive context ancestry was fabricated as a parent")
			}
			now = now.Add(2 * time.Second)
			ancestryPrepare(t, p, 2)
			if len(p.engine.traces) != 0 || p.Stats().IncompleteSpans != uint64(count+1) {
				t.Fatal("invalid ancestry did not expire")
			}
			if work, err := p.engine.prepareOne(); err != nil || work {
				t.Fatal("expired invalid ancestry caused a busy processing loop", work, err)
			}
		})
	}
}

func TestNativeLateOperationPrivacyFindingsKeepTheirSpanIdentity(t *testing.T) {
	policy := filepath.Join(t.TempDir(), "privacy.json")
	if err := os.WriteFile(policy, []byte(`{"privacy":{"defaults":{"rules":[{"id":"late-model-only","pattern":"LATE-MODEL-ONLY","action":"keep","riskType":"test_evidence"}]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policy)
	now := time.Unix(1800000000, 0)
	p := waitCapacityProcessor(t, target.CLI, &now)
	body := nativeRequest(true)
	ancestryProcess(t, p, "application/json", ancestrySubset(t, body, 0))
	ancestryPrepare(t, p, 1)
	late := bytes.ReplaceAll(ancestrySubset(t, body, 1, 2), []byte("hello"), []byte("LATE-MODEL-ONLY"))
	ancestryProcess(t, p, "application/json", late)
	ancestryPrepare(t, p, 3)
	spans := ancestryByID(t, p)
	for id, span := range spans {
		finding := stringAttr(span, "gtrace.risk.findings")
		if id == ancestryMain.chat {
			if !strings.Contains(finding, "late-model-only") || !strings.Contains(finding, `"span_id":"`+ancestryMain.chat+`"`) {
				t.Fatal("late model finding was lost or attached with another Span ID", finding)
			}
		} else if strings.Contains(finding, "late-model-only") {
			t.Fatal("late model finding was shifted onto another Span", id, finding)
		}
	}
}

func TestNativeInteractionAssociationDoesNotMergeTracesOrGuessConflicts(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprintf("conflict=%t", conflict), func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			p := waitCapacityProcessor(t, target.CLI, &now)
			for _, trace := range []string{testTrace, "22222222222222222222222222222222"} {
				packet, spans := processorJSON(t, bytes.ReplaceAll(nativeRequest(true), []byte(testTrace), []byte(trace)))
				addProcessorAttr(spans[1].(map[string]any), "github.copilot.interaction_id", "12345678-1234-1234-1234-123456789abc")
				if conflict {
					addProcessorAttr(spans[0].(map[string]any), "github.copilot.interaction_id", "87654321-4321-4321-4321-cba987654321")
				}
				ancestryProcess(t, p, "application/json", encoded(packet))
			}
			ancestryPrepare(t, p, 8)
			roots := 0
			traces := map[string]bool{}
			for _, span := range batchSpans(t, p.engine) {
				traces[hex.EncodeToString(span.TraceID)] = true
				if span.Name != "invoke_agent" {
					continue
				}
				roots++
				if conflict {
					if stringAttr(span, "github.copilot.interaction_id") != "" || stringAttr(span, "copilot.interaction.association") != "conflict" {
						t.Fatal("conflicting native IDs were silently selected")
					}
				} else if stringAttr(span, "github.copilot.interaction_id") != "12345678-1234-1234-1234-123456789abc" || stringAttr(span, "copilot.interaction.association") != "explicit" {
					t.Fatal("consistent native interaction metadata was lost")
				}
			}
			if roots != 2 || len(traces) != 2 || !traces[testTrace] || !traces["22222222222222222222222222222222"] {
				t.Fatal("association metadata merged or rewrote native traces")
			}
		})
	}
}

func TestNativeFilteredNotificationIsNotMarkedMissingAtSource(t *testing.T) {
	policy := filepath.Join(t.TempDir(), "privacy.json")
	if err := os.WriteFile(policy, []byte(`{"privacy":{"defaults":{"categories":{"systemInstructions":false}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policy)
	for _, media := range []string{"application/json", "application/x-protobuf"} {
		t.Run(media, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			p := waitCapacityProcessor(t, target.CLI, &now)
			ancestryProcess(t, p, media, notificationPacket(t))
			ancestryPrepare(t, p, 4)
			root := ancestryByID(t, p)[ancestryMain.root]
			if stringAttr(root, "copilot.input.state") != "filtered" || stringAttr(root, "copilot.input.source") != "native_event" || stringAttr(root, "copilot.input.missing_reason") != "" || stringAttr(root, "gen_ai.input.messages") != "" {
				t.Fatal("policy-filtered event body was claimed missing or retained")
			}
		})
	}
}
