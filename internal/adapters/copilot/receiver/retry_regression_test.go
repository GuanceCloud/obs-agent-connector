package receiver

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

const retryInteraction = "synthetic-user-interaction"
const retryRawInput = `[{"role":"user","parts":[{"type":"text","content":"<current_datetime>2026-12-16T17:07:47+08:00</current_datetime>\n\nsynthetic question\n\n<system_reminder><synthetic /></system_reminder>"}]}]`

type retryAttempt struct {
	body, early []byte
	root, child string
	usage       map[string][2]int64
	unknown     map[string]bool
}

func retryAttribute(key string, value any) map[string]any {
	kind := "stringValue"
	switch value.(type) {
	case int64:
		kind = "intValue"
		value = fmt.Sprint(value)
	}
	return map[string]any{"key": key, "value": map[string]any{kind: value}}
}

// Reproduce the observed call counts and token values without retaining user
// prompts, paths, model identifiers, native IDs or credentials from the sample.
func retryFixture(name string, attempt int) retryAttempt {
	trace := fmt.Sprintf("%032x", attempt+0x100)
	nextID := attempt*1000 + 1
	id := func() string { nextID++; return fmt.Sprintf("%016x", nextID) }
	start := int64(attempt-1) * int64(20*time.Second)
	end := start + int64(15*time.Second)
	rootID, childID, taskID := id(), id(), id()
	result := retryAttempt{root: rootID, child: childID, usage: map[string][2]int64{}, unknown: map[string]bool{}}
	span := func(spanID, parent, operation string, from, to int64, attributes map[string]any, failed bool) map[string]any {
		attrs := []any{retryAttribute("gen_ai.operation.name", operation), retryAttribute("gen_ai.conversation.id", "synthetic-retry-session")}
		for key, value := range attributes {
			attrs = append(attrs, retryAttribute(key, value))
		}
		s := map[string]any{
			"traceId": trace, "spanId": spanID, "parentSpanId": parent, "name": operation,
			"startTimeUnixNano": fmt.Sprint(1700000000000000000 + from),
			"endTimeUnixNano":   fmt.Sprint(1700000000000000000 + to), "attributes": attrs,
		}
		if failed {
			s["status"] = map[string]any{"code": 2, "message": "synthetic model failure"}
		}
		return s
	}
	chat := func(parent string, from, to int64, usage *[2]int64) map[string]any {
		spanID := id()
		attrs := map[string]any{
			"github.copilot.interaction_id": retryInteraction, "gen_ai.provider.name": "local",
			"gen_ai.request.model": "synthetic-offline-model", "gen_ai.input.messages": retryRawInput,
		}
		if usage == nil {
			attrs["gen_ai.response.finish_reasons"] = "error"
			attrs["error.type"] = "ModelCallError"
			result.unknown[spanID] = true
		} else {
			attrs["gen_ai.usage.input_tokens"] = usage[0]
			attrs["gen_ai.usage.output_tokens"] = usage[1]
			attrs["gen_ai.output.messages"] = `[{"role":"assistant","parts":[{"type":"text","content":"synthetic reply"}]}]`
			result.usage[spanID] = *usage
		}
		return span(spanID, parent, "chat", from, to, attrs, usage == nil)
	}
	tool := func(spanID, parent, toolName string, from, to int64, failed bool) map[string]any {
		return span(spanID, parent, "execute_tool", from, to, map[string]any{
			"gen_ai.tool.name": toolName, "gen_ai.tool.call.id": "call-" + spanID,
			"gen_ai.tool.call.arguments": `{"limit":10}`, "gen_ai.tool.call.result": "synthetic result",
		}, failed)
	}
	var mainCalls, childCalls, childTools []any
	var rootInput, rootOutput int64
	var childStart, childEnd, taskStart, taskEnd int64
	if attempt < 3 {
		known := [2]int64{25554, 205}
		if attempt == 2 {
			known = [2]int64{25777, 235}
		}
		rootInput, rootOutput = known[0], known[1]
		mainCalls = append(mainCalls, chat(rootID, start+int64(time.Second), start+int64(9*time.Second), &known))
		taskStart, taskEnd = start+int64(9*time.Second), start+int64(14*time.Second)
		childStart, childEnd = taskStart+int64(100*time.Millisecond), taskEnd-int64(100*time.Millisecond)
		childCalls = append(childCalls,
			chat(childID, childStart+int64(100*time.Millisecond), childStart+int64(time.Second), nil),
			chat(childID, childStart+int64(2*time.Second), childStart+int64(3*time.Second), nil))
	} else {
		end = start + int64(61*time.Second)
		first, last := [2]int64{26190, 100}, [2]int64{26486, 269}
		rootInput, rootOutput = first[0]+last[0], first[1]+last[1]
		mainCalls = append(mainCalls,
			chat(rootID, start+int64(time.Second), start+int64(4*time.Second), &first),
			chat(rootID, start+int64(58*time.Second), start+int64(60*time.Second), &last))
		taskStart, taskEnd = start+int64(5*time.Second), start+int64(57*time.Second)
		childStart, childEnd = taskStart+int64(100*time.Millisecond), taskEnd-int64(100*time.Millisecond)
		for i := 0; i < 11; i++ {
			usage := [2]int64{18000, 350}
			if i == 10 {
				usage = [2]int64{24931, 588}
			}
			from := childStart + int64(i)*int64(4*time.Second)
			childCalls = append(childCalls, chat(childID, from, from+int64(time.Second), &usage))
		}
		for i := 0; i < 30; i++ {
			toolName := "view"
			if i >= 24 {
				toolName = "bash"
			}
			from := childStart + int64(i)*int64(time.Second)
			childTools = append(childTools, tool(id(), childID, toolName, from, from+int64(100*time.Millisecond), false))
		}
	}
	parent := ""
	var anchor any
	if name == target.VSCode {
		parent = id()
		anchor = map[string]any{"traceId": trace, "spanId": parent, "name": "vscode.agent_host.session", "startTimeUnixNano": "1700000000000000000", "endTimeUnixNano": "1700000000000000001"}
	}
	root := span(rootID, parent, "invoke_agent", start, end, map[string]any{
		"github.copilot.turn_count": int64(len(mainCalls)), "gen_ai.input.messages": retryRawInput,
		"gen_ai.usage.input_tokens": rootInput, "gen_ai.usage.output_tokens": rootOutput,
	}, attempt < 3)
	child := span(childID, taskID, "invoke_agent", childStart, childEnd, map[string]any{"github.copilot.turn_count": int64(len(childCalls))}, attempt < 3)
	task := tool(taskID, rootID, "task", taskStart, taskEnd, attempt < 3)
	spans := []any{root, task, child}
	spans = append(spans, mainCalls...)
	spans = append(spans, childCalls...)
	spans = append(spans, childTools...)
	if anchor != nil {
		spans = append(spans, anchor)
	}
	packet := func(records []any) []byte {
		return encoded(map[string]any{"resourceSpans": []any{map[string]any{
			"resource":   map[string]any{"attributes": []any{retryAttribute("service.name", "synthetic-copilot")}},
			"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "github.copilot", "version": "offline-test"}, "spans": records}},
		}}})
	}
	result.body = packet(spans)
	early := []any{task, child}
	early = append(early, childCalls...)
	early = append(early, childTools...)
	result.early = packet(early)
	return result
}

func retryIntAttribute(span otlp.Span, key string) (int64, bool) {
	for _, attribute := range span.Attributes {
		if attribute.Key == key && attribute.Value.IntValue != nil {
			return *attribute.Value.IntValue, true
		}
	}
	return 0, false
}

func TestRetrySampleRetainsAll58SpansAndActualUsage(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			t.Run(name+"/"+media, func(t *testing.T) {
				now := time.Unix(1800000000, 0)
				cfg := fakeConfig()
				cfg.Target = name
				p := processorForTest(t, processorOptions{Config: cfg, Now: func() time.Time { return now }, AncestryWait: 30 * time.Second})
				attempts := []retryAttempt{retryFixture(name, 1), retryFixture(name, 2), retryFixture(name, 3)}
				for _, attempt := range attempts[:2] {
					ancestryProcess(t, p, media, attempt.body)
					ancestryPrepare(t, p, 4)
				}
				ancestryProcess(t, p, media, attempts[2].early)
				ancestryPrepare(t, p, 3)
				if len(ancestryByID(t, p)) != 12 {
					t.Fatal("third child was prematurely detached from its missing main root")
				}
				now = now.Add(10 * time.Second)
				ancestryProcess(t, p, media, attempts[2].body)
				ancestryPrepare(t, p, 8)
				for _, attempt := range attempts {
					ancestryProcess(t, p, media, attempt.body)
				}
				ancestryPrepare(t, p, 6)
				spans := ancestryByID(t, p)
				if len(spans) != 58 || len(p.engine.traces) != 0 {
					t.Fatalf("sample lost or duplicated spans: exported=%d pending=%d", len(spans), len(p.engine.traces))
				}
				roots, groups, resources := map[string]int{}, map[string]int{}, map[string]int{}
				var input, output int64
				var known, failed int
				var expectedInput any
				if err := json.Unmarshal([]byte(retryRawInput), &expectedInput); err != nil {
					t.Fatal(err)
				}
				for _, span := range spans {
					trace := hex.EncodeToString(span.TraceID)
					groups[trace]++
					resources[span.Name]++
					if len(span.ParentSpanID) == 0 {
						roots[trace]++
					} else {
						parent, exists := spans[hex.EncodeToString(span.ParentSpanID)]
						if !exists || !bytes.Equal(parent.TraceID, span.TraceID) {
							t.Fatal("sample still contains an orphan or cross-trace parent")
						}
					}
					if span.Name != "llm" {
						if _, exists := retryIntAttribute(span, "gen_ai.usage.input_tokens"); exists {
							t.Fatal("aggregate root usage duplicated model-call usage")
						}
						continue
					}
					if stringAttr(span, "github.copilot.interaction_id") != retryInteraction {
						t.Fatal("native interaction evidence was lost")
					}
					var actualInput any
					if err := json.Unmarshal([]byte(stringAttr(span, "gen_ai.input.messages")), &actualInput); err != nil || !reflect.DeepEqual(actualInput, expectedInput) {
						t.Fatal("model input XML or message structure was altered", err)
					}
					id := hex.EncodeToString(span.SpanID)
					in, hasInput := retryIntAttribute(span, "gen_ai.usage.input_tokens")
					out, hasOutput := retryIntAttribute(span, "gen_ai.usage.output_tokens")
					for _, attempt := range attempts {
						if expected, exists := attempt.usage[id]; exists {
							if !hasInput || !hasOutput || in != expected[0] || out != expected[1] {
								t.Fatal("a model call's real usage changed", id, in, out)
							}
							known++
							input, output = input+in, output+out
						}
						if attempt.unknown[id] {
							if hasInput || hasOutput || stringAttr(span, "status") != "error" {
								t.Fatal("a failed call's unknown usage was invented or its failure was suppressed")
							}
							failed++
						}
					}
				}
				if known != 15 || failed != 4 || input != 308938 || output != 4897 || resources["llm"] != 19 || resources["invoke_agent"] != 6 || resources["tool:task"] != 3 || resources["tool:view"] != 24 || resources["tool:bash"] != 6 {
					t.Fatalf("sample counts or known usage changed: known=%d failed=%d input=%d output=%d resources=%v", known, failed, input, output, resources)
				}
				if len(groups) != 3 || len(roots) != 3 {
					t.Fatal("invocation-level regression unexpectedly merged retries or left detached subtraces", groups, roots)
				}
				for i, attempt := range attempts {
					root := spans[attempt.root]
					trace := hex.EncodeToString(root.TraceID)
					want := 6
					status := "error"
					if i == 2 {
						want, status = 46, "ok"
					}
					if groups[trace] != want || roots[trace] != 1 || stringAttr(root, "status") != status {
						t.Fatal("retry outcome or connected subtree size changed", i, groups[trace], roots[trace], stringAttr(root, "status"))
					}
				}
				var metricTotal float64
				for _, batch := range p.engine.batches {
					packet, err := wire.DecodeExportMetricsServiceRequest(batch.MetricsPayload)
					if err != nil {
						t.Fatal(err)
					}
					for _, resource := range packet.ResourceMetrics {
						for _, scope := range resource.ScopeMetrics {
							for _, metric := range scope.Metrics {
								if metric.Name == "gen_ai.client.token.usage" && metric.Histogram != nil {
									for _, point := range metric.Histogram.DataPoints {
										metricTotal += point.Sum
									}
								}
							}
						}
					}
				}
				if metricTotal != float64(input+output) {
					t.Fatal("usage metrics duplicated or lost retry tokens", metricTotal)
				}
			})
		}
	}
}
