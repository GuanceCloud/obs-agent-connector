package receiver

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

type ancestryIDs struct{ root, chat, tool string }

var (
	ancestryMain       = ancestryIDs{"bbbbbbbbbbbbbbbb", "cccccccccccccccc", "dddddddddddddddd"}
	ancestryChild      = ancestryIDs{"eeeeeeeeeeeeeeee", "ffffffffffffffff", "1212121212121212"}
	ancestryGrandchild = ancestryIDs{"3434343434343434", "5656565656565656", "7878787878787878"}
)

func ancestryPacket(t *testing.T, ids ancestryIDs, parent string, windows [3][2]int) []byte {
	t.Helper()
	body := nativeRequest(true)
	for _, replacement := range [][2]string{{ancestryMain.root, ids.root}, {ancestryMain.chat, ids.chat}, {ancestryMain.tool, ids.tool}} {
		body = bytes.ReplaceAll(body, []byte(replacement[0]), []byte(replacement[1]))
	}
	packet, spans := processorJSON(t, body)
	spans[0].(map[string]any)["parentSpanId"] = parent
	for i, window := range windows {
		span := spans[i].(map[string]any)
		span["startTimeUnixNano"] = fmt.Sprint(1700000000000000000 + window[0])
		span["endTimeUnixNano"] = fmt.Sprint(1700000000000000000 + window[1])
	}
	return encoded(packet)
}

func ancestryParentPacket(t *testing.T, name string) []byte {
	t.Helper()
	body := nativeRequest(true)
	if name != target.VSCode {
		return body
	}
	packet, spans := processorJSON(t, body)
	spans[0].(map[string]any)["parentSpanId"] = "aaaaaaaaaaaaaaaa"
	scope := packet["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)
	scope["spans"] = append(spans, map[string]any{
		"traceId": testTrace, "spanId": "aaaaaaaaaaaaaaaa", "name": "vscode.agent_host.session",
		"startTimeUnixNano": "1700000000000000000", "endTimeUnixNano": "1700000000000000001",
	})
	return encoded(packet)
}

func ancestrySubset(t *testing.T, body []byte, indices ...int) []byte {
	t.Helper()
	packet, spans := processorJSON(t, body)
	selected := make([]any, 0, len(indices))
	for _, index := range indices {
		selected = append(selected, spans[index])
	}
	packet["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"] = selected
	return encoded(packet)
}

func ancestryProcess(t *testing.T, p *Processor, media string, body []byte) {
	t.Helper()
	if media == "application/x-protobuf" {
		body = processorProto(t, body)
	}
	if err := p.Process(context.Background(), "traces", media, body); err != nil {
		t.Fatal(err)
	}
}

func ancestryPrepare(t *testing.T, p *Processor, steps int) {
	t.Helper()
	for i := 0; i < steps; i++ {
		if _, err := p.engine.prepareOne(); err != nil {
			t.Fatal(err)
		}
	}
}

func ancestryByID(t *testing.T, p *Processor) map[string]otlp.Span {
	t.Helper()
	spans := map[string]otlp.Span{}
	for _, span := range batchSpans(t, p.engine) {
		id := hex.EncodeToString(span.SpanID)
		if _, exists := spans[id]; exists {
			t.Fatalf("native span %s was reported more than once", id)
		}
		spans[id] = span
	}
	return spans
}

func ancestryUsage(t *testing.T, p *Processor, expectedCalls int) {
	t.Helper()
	var input, output int64
	var calls int
	for _, span := range batchSpans(t, p.engine) {
		for _, attribute := range span.Attributes {
			if attribute.Key != "gen_ai.usage.input_tokens" && attribute.Key != "gen_ai.usage.output_tokens" {
				continue
			}
			if span.Name != "llm" || attribute.Value.IntValue == nil {
				t.Fatal("usage was copied to a root or changed type")
			}
			if attribute.Key == "gen_ai.usage.input_tokens" {
				input += *attribute.Value.IntValue
			} else {
				output += *attribute.Value.IntValue
			}
		}
		if span.Name == "llm" {
			calls++
		}
	}
	if calls != expectedCalls || input != int64(11*expectedCalls) || output != int64(7*expectedCalls) {
		t.Fatalf("LLM count or actual usage changed: %d calls, input=%d output=%d", calls, input, output)
	}
	var metricInput, metricOutput float64
	for _, batch := range p.engine.batches {
		packet, err := wire.DecodeExportMetricsServiceRequest(batch.MetricsPayload)
		if err != nil {
			t.Fatal(err)
		}
		for _, resource := range packet.ResourceMetrics {
			for _, scope := range resource.ScopeMetrics {
				for _, metric := range scope.Metrics {
					if metric.Name != "gen_ai.client.token.usage" || metric.Histogram == nil {
						continue
					}
					for _, point := range metric.Histogram.DataPoints {
						for _, attribute := range point.Attributes {
							if attribute.Key == "gen_ai.token.type" && attribute.Value.StringValue != nil {
								switch *attribute.Value.StringValue {
								case "input":
									metricInput += point.Sum
								case "output":
									metricOutput += point.Sum
								}
							}
						}
					}
				}
			}
		}
	}
	if metricInput != float64(input) || metricOutput != float64(output) {
		t.Fatalf("derived usage metrics counted differently: input=%v output=%v", metricInput, metricOutput)
	}
}

func TestAncestryChildBeforeParentAcrossTargetsAndEncodings(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			for _, taskFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/task-first=%t", name, media, taskFirst), func(t *testing.T) {
					now := time.Unix(1800000000, 0)
					cfg := fakeConfig()
					cfg.Target = name
					p := processorForTest(t, processorOptions{Config: cfg, Now: func() time.Time { return now }, AncestryWait: 30 * time.Second})
					parent := ancestryParentPacket(t, name)
					child := ancestryPacket(t, ancestryChild, ancestryMain.tool, [3][2]int{{630, 790}, {640, 700}, {710, 760}})
					if taskFirst {
						ancestryProcess(t, p, media, ancestrySubset(t, parent, 2))
					}
					ancestryProcess(t, p, media, child)
					ancestryPrepare(t, p, 1)
					if len(p.engine.batches) != 0 {
						t.Fatal("child was uploaded before its ancestor could be resolved")
					}
					if work, err := p.engine.prepareOne(); err != nil || work {
						t.Fatal("unresolved ancestry caused a busy processing loop", work, err)
					}
					now = now.Add(5 * time.Second)
					ancestryProcess(t, p, media, parent)
					ancestryPrepare(t, p, 6)
					spans := ancestryByID(t, p)
					if len(spans) != 6 || len(p.engine.traces) != 0 {
						t.Fatalf("parent or child was lost: spans=%d pending=%d", len(spans), len(p.engine.traces))
					}
					root := spans[ancestryMain.root]
					if len(root.ParentSpanID) != 0 {
						t.Fatal("session anchor was exported as a missing business parent")
					}
					if !bytes.Equal(spans[ancestryChild.root].TraceID, root.TraceID) || hex.EncodeToString(spans[ancestryChild.root].ParentSpanID) != ancestryMain.tool {
						t.Fatal("child and task do not share a trace and explicit parent relationship")
					}
					for _, span := range spans {
						if !bytes.Equal(span.TraceID, root.TraceID) {
							t.Fatal("one invocation subtree was split across traces")
						}
					}
					for replay := 0; replay < 2; replay++ {
						ancestryProcess(t, p, media, parent)
						ancestryProcess(t, p, media, child)
						ancestryPrepare(t, p, 3)
					}
					if len(ancestryByID(t, p)) != 6 {
						t.Fatal("replay added or removed spans")
					}
					ancestryUsage(t, p, 2)
				})
			}
		}
	}
}

func TestAncestryWaitingDoesNotBlockOtherTrace(t *testing.T) {
	now := time.Unix(1800000000, 0)
	p := processorForTest(t, processorOptions{Config: fakeConfig(), Now: func() time.Time { return now }, AncestryWait: 30 * time.Second})
	child := ancestryPacket(t, ancestryChild, ancestryMain.tool, [3][2]int{{630, 790}, {640, 700}, {710, 760}})
	ancestryProcess(t, p, "application/json", child)
	ancestryPrepare(t, p, 1)
	other := bytes.ReplaceAll(nativeRequest(true), []byte(testTrace), []byte("22222222222222222222222222222222"))
	ancestryProcess(t, p, "application/json", other)
	ancestryPrepare(t, p, 4)
	if len(p.engine.batches) != 1 || len(batchSpans(t, p.engine)) != 3 || len(p.engine.traces) != 1 {
		t.Fatal("pending child blocked or merged an independent complete trace")
	}
	if p.engine.used > p.engine.o.MemoryMaxBytes {
		t.Fatal("ancestry wait exceeded the existing memory budget")
	}
}

func TestAncestryConcurrentRequestsWithinOneNativeTraceStayIndependent(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			cfg := fakeConfig()
			cfg.Target = name
			p := processorForTest(t, processorOptions{Config: cfg, Now: func() time.Time { return now }, AncestryWait: 30 * time.Second})
			secondMain := ancestryIDs{"9090909090909090", "abababababababab", "cdcdcdcdcdcdcdcd"}
			secondChild := ancestryIDs{"deadbeefdeadbeef", "cafebabecafebabe", "0101010101010101"}
			secondParent := ancestryPacket(t, secondMain, "", [3][2]int{{2000, 3000}, {2100, 2500}, {2600, 2800}})
			secondDelegation := ancestryPacket(t, secondChild, secondMain.tool, [3][2]int{{2630, 2790}, {2640, 2700}, {2710, 2760}})
			firstDelegation := ancestryPacket(t, ancestryChild, ancestryMain.tool, [3][2]int{{630, 790}, {640, 700}, {710, 760}})
			ancestryProcess(t, p, "application/json", secondDelegation)
			ancestryProcess(t, p, "application/json", firstDelegation)
			ancestryPrepare(t, p, 2)
			ancestryProcess(t, p, "application/json", secondParent)
			ancestryPrepare(t, p, 6)
			if len(ancestryByID(t, p)) != 6 {
				t.Fatal("unresolved earlier sibling blocked a resolved invocation in the same native trace")
			}
			ancestryProcess(t, p, "application/json", ancestryParentPacket(t, name))
			ancestryPrepare(t, p, 6)
			spans := ancestryByID(t, p)
			if len(spans) != 12 || len(p.engine.traces) != 0 {
				t.Fatal("interleaved requests lost or retained completed native records")
			}
			first := spans[ancestryMain.root]
			second := spans[secondMain.root]
			if !bytes.Equal(first.TraceID, second.TraceID) || hex.EncodeToString(first.TraceID) != testTrace || !bytes.Equal(spans[ancestryChild.root].TraceID, first.TraceID) || !bytes.Equal(spans[secondChild.root].TraceID, second.TraceID) {
				t.Fatal("native trace identity changed or its children were split")
			}
			ancestryUsage(t, p, 4)
		})
	}
}

func TestAncestryDeadlinePreservesUnavailableNativeParent(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			cfg := fakeConfig()
			cfg.Target = name
			p := processorForTest(t, processorOptions{Config: cfg, Now: func() time.Time { return now }, AncestryWait: 30 * time.Second})
			child := ancestryPacket(t, ancestryChild, ancestryMain.tool, [3][2]int{{630, 790}, {640, 700}, {710, 760}})
			ancestryProcess(t, p, "application/json", child)
			ancestryPrepare(t, p, 1)
			now = now.Add(29 * time.Second)
			ancestryPrepare(t, p, 1)
			if len(p.engine.batches) != 0 {
				t.Fatal("missing ancestor fell back before the bounded wait elapsed")
			}
			now = now.Add(time.Second)
			ancestryPrepare(t, p, 3)
			spans := ancestryByID(t, p)
			fallback := spans[ancestryChild.root]
			if len(spans) != 3 || hex.EncodeToString(fallback.ParentSpanID) != ancestryMain.tool || stringAttr(fallback, "copilot.parent.resolution") != "unresolved" || stringAttr(fallback, "copilot.native.parent_span_id") != ancestryMain.tool {
				t.Fatal("expired child did not retain its marked native parent")
			}
			ancestryProcess(t, p, "application/json", ancestryParentPacket(t, name))
			ancestryPrepare(t, p, 3)
			grandchild := ancestryPacket(t, ancestryGrandchild, ancestryChild.tool, [3][2]int{{720, 750}, {725, 735}, {740, 745}})
			ancestryProcess(t, p, "application/json", grandchild)
			ancestryPrepare(t, p, 3)
			spans = ancestryByID(t, p)
			if len(spans) != 9 || !bytes.Equal(spans[ancestryGrandchild.root].TraceID, fallback.TraceID) || hex.EncodeToString(spans[ancestryGrandchild.root].ParentSpanID) != ancestryChild.tool {
				t.Fatal("a late ancestor changed the already exported child identity for a later descendant")
			}
			if !bytes.Equal(spans[ancestryMain.root].TraceID, fallback.TraceID) {
				t.Fatal("a later ancestor changed the original native trace identity")
			}
			ancestryUsage(t, p, 3)
		})
	}
}

func TestAncestryNestedChildrenResolveInsideOut(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			cfg := fakeConfig()
			cfg.Target = name
			p := processorForTest(t, processorOptions{Config: cfg, Now: func() time.Time { return now }, AncestryWait: 30 * time.Second})
			grandchild := ancestryPacket(t, ancestryGrandchild, ancestryChild.tool, [3][2]int{{720, 750}, {725, 735}, {740, 745}})
			child := ancestryPacket(t, ancestryChild, ancestryMain.tool, [3][2]int{{630, 790}, {640, 700}, {710, 760}})
			ancestryProcess(t, p, "application/json", grandchild)
			ancestryPrepare(t, p, 1)
			ancestryProcess(t, p, "application/json", child)
			ancestryPrepare(t, p, 1)
			if len(p.engine.batches) != 0 {
				t.Fatal("nested subtree was detached before its top-level ancestor arrived")
			}
			ancestryProcess(t, p, "application/json", ancestryParentPacket(t, name))
			ancestryPrepare(t, p, 8)
			spans := ancestryByID(t, p)
			if len(spans) != 9 {
				t.Fatal("nested ancestry lost spans", len(spans))
			}
			root := spans[ancestryMain.root]
			for _, span := range spans {
				if !bytes.Equal(span.TraceID, root.TraceID) {
					t.Fatal("inside-out completion split nested children across traces")
				}
			}
			if hex.EncodeToString(spans[ancestryChild.root].ParentSpanID) != ancestryMain.tool || hex.EncodeToString(spans[ancestryGrandchild.root].ParentSpanID) != ancestryChild.tool {
				t.Fatal("nested delegation did not retain explicit parent tool IDs")
			}
			ancestryUsage(t, p, 3)
		})
	}
}
