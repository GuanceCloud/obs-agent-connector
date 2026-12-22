package receiver

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

func TestProcessorCancellationWireAndMetricsAgree(t *testing.T) {
	for _, name := range []string{target.CLI, target.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			for _, known := range []bool{false, true} {
				label := "unknown_usage"
				if known {
					label = "known_usage"
				}
				t.Run(name+"/"+media+"/"+label, func(t *testing.T) {
					cfg := fakeConfig()
					cfg.Target = name
					p := processorForTest(t, processorOptions{Config: cfg})
					packet, sourceSpans := processorJSON(t, nativeRequest(true))
					call := sourceSpans[1].(map[string]any)
					call["events"] = []any{map[string]any{"name": "github.copilot.session.abort", "timeUnixNano": "1700000000000000499"}}
					addProcessorAttr(call, "gen_ai.response.finish_reasons", "interrupted")
					if !known {
						var attrs []any
						for _, item := range call["attributes"].([]any) {
							if !strings.HasPrefix(item.(map[string]any)["key"].(string), "gen_ai.usage.") {
								attrs = append(attrs, item)
							}
						}
						call["attributes"] = attrs
					}
					body := encoded(packet)
					if media == "application/x-protobuf" {
						body = processorProto(t, body)
					}
					if err := p.Process(context.Background(), "traces", media, body); err != nil {
						t.Fatal(err)
					}
					if _, err := p.engine.prepareOne(); err != nil {
						t.Fatal(err)
					}
					spans := batchSpans(t, p.engine)
					if len(spans) != 3 {
						t.Fatal("cancelled invocation lost its source operations", len(spans))
					}
					for _, span := range spans {
						if hex.EncodeToString(span.TraceID) != testTrace {
							t.Fatal("native Trace ID changed")
						}
						id := hex.EncodeToString(span.SpanID)
						if span.Name == "tool:read_file" {
							if id != "dddddddddddddddd" || span.Status.Code != 1 || stringAttr(span, "status") != "ok" {
								t.Fatal("completed tool was relabeled by model cancellation")
							}
							continue
						}
						if span.Status.Code != 2 || stringAttr(span, "status") != "error" || stringAttr(span, "error.type") != "" {
							t.Fatalf("cancelled wire status disagrees or invents an exception: %#v", span)
						}
						if span.Name == "invoke_agent" {
							if id != "bbbbbbbbbbbbbbbb" || stringAttr(span, "final_status") != "cancelled" {
								t.Fatal("cancelled root identity/terminal state changed")
							}
						} else if span.Name == "llm" {
							if id != "cccccccccccccccc" || hex.EncodeToString(span.ParentSpanID) != "bbbbbbbbbbbbbbbb" {
								t.Fatal("native model identity/parent changed")
							}
							value, present := protoIntAttribute(span, "gen_ai.usage.input_tokens")
							if present != known || known && value != 11 {
								t.Fatal("real and unknown cancellation usage were confused")
							}
							if stringAttr(span, "gen_ai.input.messages") == "" && stringAttr(span, "input_preview") != "hello" {
								t.Fatal("cancellation mapping removed native model input")
							}
						}
					}
					var workflow, operations int
					var tokens float64
					for _, batch := range p.engine.batches {
						request, err := wire.DecodeExportMetricsServiceRequest(batch.MetricsPayload)
						if err != nil {
							t.Fatal(err)
						}
						for _, resource := range request.ResourceMetrics {
							for _, scope := range resource.ScopeMetrics {
								for _, metric := range scope.Metrics {
									check := func(attrs []otlp.KeyValue) {
										span := otlp.Span{Attributes: attrs}
										status := "error"
										if stringAttr(span, "gen_ai.operation.name") == "execute_tool" {
											status = "ok"
										}
										if stringAttr(span, "status") != status || stringAttr(span, "error.type") != "" {
											t.Fatalf("cancelled metric classification disagrees: %s %#v", metric.Name, attrs)
										}
										if metric.Name == "gen_ai.workflow.duration" {
											workflow++
											if stringAttr(span, "final_status") != "cancelled" {
												t.Fatal("workflow metric collapsed cancellation into a technical error")
											}
										}
									}
									if metric.Histogram != nil {
										for _, point := range metric.Histogram.DataPoints {
											check(point.Attributes)
											if metric.Name == "gen_ai.client.token.usage" {
												tokens += point.Sum
											}
										}
									}
									if metric.Sum != nil {
										for _, point := range metric.Sum.DataPoints {
											check(point.Attributes)
											operations++
										}
									}
								}
							}
						}
					}
					if workflow != 1 || operations != 2 || known && tokens != 18 || !known && tokens != 0 {
						t.Fatal("cancellation lost or duplicated operations/usage", workflow, operations, tokens)
					}
				})
			}
		}
	}
}
