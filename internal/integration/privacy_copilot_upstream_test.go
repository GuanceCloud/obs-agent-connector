package integration_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	copilotreceiver "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/receiver"
	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	wire "github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const upstreamCopilotPolicy = `{"privacy":{"defaults":{"categories":{"userInput":false,"assistantOutput":false},"rules":[
	{"id":"source","pattern":"fixture","action":"replace","replacement":"fixture-safe"},
	{"id":"preview-result","fieldPath":"input_preview","pattern":"result-marker","action":"mask","riskType":"custom"},
	{"id":"preview-history","fieldPath":"input_preview","pattern":"argument-marker","action":"replace","replacement":"[ARGUMENT]","riskType":"custom"},
	{"id":"preview-output","fieldPath":"output_preview","pattern":"argument-marker","action":"OUTPUT_ACTION","riskType":"custom"},
	{"id":"hidden","pattern":"hidden-text","action":"keep","riskType":"custom"}
]}}}`

func TestCopilotUpstreamPrivacyPublicProcessorOTLP(t *testing.T) {
	for _, targetName := range []string{copilottarget.CLI, copilottarget.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			for _, layout := range []string{"parts", "legacy", "mixed"} {
				for _, mode := range []string{"full", "preview"} {
					t.Run(targetName+"/"+media+"/"+layout+"/"+mode, func(t *testing.T) {
						policy := strings.ReplaceAll(upstreamCopilotPolicy, "OUTPUT_ACTION", "mask")
						got := runCopilotUpstreamPrivacy(t, targetName, media, layout, mode, policy)
						assertCopilotUpstreamPrivacy(t, got, false, true)
					})
				}
				t.Run(targetName+"/"+media+"/"+layout+"/drop", func(t *testing.T) {
					policy := strings.ReplaceAll(upstreamCopilotPolicy, "OUTPUT_ACTION", "drop")
					got := runCopilotUpstreamPrivacy(t, targetName, media, layout, "full", policy)
					assertCopilotUpstreamPrivacy(t, got, true, true)
				})
			}
			for _, control := range []string{"none", "invalid-policy"} {
				t.Run(targetName+"/"+media+"/"+control, func(t *testing.T) {
					mode, policy := control, strings.ReplaceAll(upstreamCopilotPolicy, "OUTPUT_ACTION", "mask")
					if control == "invalid-policy" {
						mode, policy = "full", `{"privacy":{"defaults":{"rules":[{"id":"bad","pattern":"[","action":"mask"}]}}}`
					}
					got := runCopilotUpstreamPrivacy(t, targetName, media, "mixed", mode, policy)
					assertCopilotUpstreamPrivacy(t, got, false, false)
				})
			}
		}
	}
}

func TestCopilotUpstreamPrivacyTargetOverride(t *testing.T) {
	const policy = `{"privacy":{"defaults":{"categories":{"userInput":false,"assistantOutput":false}},"agents":{
		"copilot-cli":{"categories":{"toolResults":false}},"copilot-vscode":{"categories":{"toolResults":true}}
	}}}`
	for _, targetName := range []string{copilottarget.CLI, copilottarget.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			t.Run(targetName+"/"+media, func(t *testing.T) {
				got := runCopilotUpstreamPrivacy(t, targetName, media, "mixed", "full", policy)
				got.assertTraceMarker(t, "result-marker", targetName == copilottarget.VSCode)
				got.assertTraceMarker(t, "argument-marker", true)
				got.assertTraceMarker(t, "hidden-text", false)
			})
		}
	}
}

func TestCopilotUpstreamPrivacyToolAttachmentsRequireToolResults(t *testing.T) {
	const policy = `{"privacy":{"defaults":{"categories":{"userInput":false,"assistantOutput":false,"toolResults":false,"attachments":true},"rules":[
		{"id":"image","pattern":"tool-attachment-marker","action":"keep","riskType":"custom"}
	]}}}`
	for _, targetName := range []string{copilottarget.CLI, copilottarget.VSCode} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			for _, layout := range []string{"parts", "legacy", "mixed"} {
				t.Run(targetName+"/"+media+"/"+layout, func(t *testing.T) {
					got := runCopilotUpstreamPrivacy(t, targetName, media, layout+"-attachment", "full", policy)
					got.assertTraceMarker(t, "tool-attachment-marker", false)
					got.assertTraceMarker(t, "result-marker", false)
					got.assertTraceMarker(t, "argument-marker", true)
					for _, span := range got.spans {
						value := attribute(span.Attributes, findingsKey).StringValue
						if value == nil {
							continue
						}
						var findings []map[string]string
						if err := json.Unmarshal([]byte(*value), &findings); err != nil {
							t.Fatal(err)
						}
						for _, finding := range findings {
							if finding["rule_id"] == "image" || finding["category"] == "toolResults" {
								t.Fatal("a disabled tool-result attachment produced a risk finding")
							}
						}
					}
				})
			}
		}
	}
}

// The public consumer receives a real OTLP packet and uploads to a loopback
// HTTP endpoint. Product runtimes and customer configuration are never used.
func runCopilotUpstreamPrivacy(t *testing.T, targetName, media, layout, mode, policy string) upload {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	policyPath := filepath.Join(home, "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policyPath)
	writeFile(t, policyPath, []byte(policy))
	endpoint, requests := startReceiver(t, false, nil)
	configPath := filepath.Join(home, "gtrace.json")
	writeRuntimeConfig(t, configPath, endpoint, mode)
	p, err := copilotreceiver.NewProcessor(targetName, configPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close(context.Background()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	body := copilotUpstreamPrivacyPacket(t, layout, media)
	original := append([]byte(nil), body...)
	for i := 0; i < 2; i++ {
		if err := p.Process(ctx, "traces", media, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, original) {
		t.Fatal("privacy processing mutated the received native packet")
	}
	if stats := p.Stats(); stats.AcceptedSpans != 3 || stats.DuplicateSpans != 3 || stats.CompletedBatches != 1 {
		t.Fatalf("replayed packet lost spans or duplicated uploads: %#v", stats)
	}
	got := decodeUpload(t, requests())
	assertCopilotTargetIdentity(t, got, targetName, "")
	if len(got.spans) != 3 {
		t.Fatal("native root, LLM or tool span is missing")
	}
	for _, span := range got.spans {
		id, parent := "bbbbbbbbbbbbbbbb", ""
		switch span.Name {
		case "llm":
			id, parent = "cccccccccccccccc", "bbbbbbbbbbbbbbbb"
			for key, want := range map[string]int64{"gen_ai.usage.input_tokens": 101, "gen_ai.usage.output_tokens": 17, "gen_ai.usage.cache_read.input_tokens": 23} {
				if v := attribute(span.Attributes, key).IntValue; v == nil || *v != want {
					t.Fatalf("native Token usage changed: %s=%#v", key, v)
				}
			}
		case "tool:exec_command":
			id, parent = "dddddddddddddddd", "cccccccccccccccc"
		case "invoke_agent":
		default:
			t.Fatalf("unexpected business span: %s", span.Name)
		}
		if hex.EncodeToString(span.TraceID) != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || hex.EncodeToString(span.SpanID) != id || hex.EncodeToString(span.ParentSpanID) != parent {
			t.Fatal("privacy processing rewrote a native Trace/Span or parent ID")
		}
	}
	return got
}

func copilotUpstreamPrivacyPacket(t *testing.T, layout, media string) []byte {
	t.Helper()
	withAttachment := strings.HasSuffix(layout, "-attachment")
	layout = strings.TrimSuffix(layout, "-attachment")
	encode := func(value any) string {
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	container, textKey := "parts", "content"
	if layout != "parts" {
		container, textKey = "content", "text"
	}
	text := map[string]any{"type": "text", textKey: "hidden-text"}
	args := map[string]any{"CommandLine": "echo fixture command-marker", "value": "fixture argument-marker", "count": json.Number("9007199254740993"), "flag": false, "password": "private-argument-credential"}
	result := map[string]any{"value": "fixture result-marker", "count": json.Number("2"), "flag": false, "password": "private-result-credential"}
	resultPart := map[string]any{"type": "tool_call_response", "response": result}
	argumentPart := map[string]any{"type": "tool_call", "arguments": args}
	input := []any{
		map[string]any{"role": "user", container: []any{text}},
		map[string]any{"role": "tool", container: []any{resultPart}},
		map[string]any{"role": "assistant", container: []any{argumentPart}},
	}
	output := []any{map[string]any{"role": "assistant", container: []any{text, argumentPart}}}
	if layout == "mixed" {
		input = append(input, map[string]any{"role": "tool", "parts": []any{resultPart}})
		output = append(output, map[string]any{"role": "assistant", "parts": []any{argumentPart}})
	}
	if withAttachment {
		image := map[string]any{"type": "image", "content": "tool-attachment-marker"}
		input = append(input, map[string]any{"role": "tool", container: []any{image}})
		if layout == "mixed" {
			input = append(input, map[string]any{"role": "tool", "parts": []any{image}})
		}
	}
	span := func(id, parent, operation string, start, end int64, attrs map[string]any) model.Span {
		attrs["gen_ai.operation.name"] = operation
		return model.Span{TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SpanID: id, ParentID: parent, Name: operation,
			StartTimeUnixNano: fmt.Sprint(int64(1791440460000000000) + start), EndTimeUnixNano: fmt.Sprint(int64(1791440460000000000) + end),
			Attributes: attrs, Scope: model.Scope{Name: "github.copilot", Version: "isolated-fixture"}}
	}
	spans := []model.Span{
		span("bbbbbbbbbbbbbbbb", "", "invoke_agent", 0, 1000000000, map[string]any{
			"gen_ai.conversation.id": "upstream-privacy-session", "github.copilot.turn_count": int64(1),
			"gen_ai.input.messages":  encode([]any{map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": "hidden-text"}}}}),
			"gen_ai.output.messages": encode([]any{map[string]any{"role": "assistant", "parts": []any{map[string]any{"type": "text", "content": "hidden-text"}}}}),
		}),
		span("cccccccccccccccc", "bbbbbbbbbbbbbbbb", "chat", 100000000, 500000000, map[string]any{
			"gen_ai.provider.name": "fixture-provider", "gen_ai.request.model": "fixture-model",
			"gen_ai.input.messages": encode(input), "gen_ai.output.messages": encode(output),
			"gen_ai.usage.input_tokens": int64(101), "gen_ai.usage.output_tokens": int64(17), "gen_ai.usage.cache_read.input_tokens": int64(23),
		}),
		span("dddddddddddddddd", "cccccccccccccccc", "execute_tool", 600000000, 800000000, map[string]any{
			"gen_ai.tool.name": "exec_command", "gen_ai.tool.call.id": "upstream-privacy-tool",
			"gen_ai.tool.call.arguments": encode(args), "gen_ai.tool.call.result": encode(result),
		}),
	}
	body := wire.EncodeExportTraceServiceRequest(otlp.SpansToProtoRequest(spans))
	if media == "application/x-protobuf" {
		return body
	}
	var request collectortrace.ExportTraceServiceRequest
	if err := proto.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	data, err := protojson.Marshal(&request)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil {
		t.Fatal(err)
	}
	// OTLP JSON represents IDs in hex; generic ProtoJSON represents bytes in
	// base64. Correct only these fields, leaving typed attributes intact.
	for ri, resource := range object["resourceSpans"].([]any) {
		for si, scope := range resource.(map[string]any)["scopeSpans"].([]any) {
			for i, raw := range scope.(map[string]any)["spans"].([]any) {
				p := request.ResourceSpans[ri].ScopeSpans[si].Spans[i]
				s := raw.(map[string]any)
				s["traceId"], s["spanId"] = hex.EncodeToString(p.TraceId), hex.EncodeToString(p.SpanId)
				if len(p.ParentSpanId) != 0 {
					s["parentSpanId"] = hex.EncodeToString(p.ParentSpanId)
				}
			}
		}
	}
	data, err = json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertCopilotUpstreamPrivacy(t *testing.T, got upload, drop, captured bool) {
	t.Helper()
	for _, hidden := range []string{"hidden-text", "private-argument-credential", "private-result-credential", "fixture-safe-safe", "_obs_copilot_"} {
		got.assertTraceMarker(t, hidden, false)
	}
	if !captured {
		for _, marker := range []string{"result-marker", "argument-marker", "command-marker", findingsKey} {
			got.assertTraceMarker(t, marker, false)
		}
		return
	}
	var llm otlp.Span
	for _, span := range got.spans {
		if span.Name == "llm" {
			llm = span
		}
		if span.Name == "tool:exec_command" {
			command := attribute(span.Attributes, "tool_command").StringValue
			if command == nil || *command != "echo fixture-safe command-marker" {
				t.Fatalf("CommandLine alias bypassed shared privacy: %#v", command)
			}
		}
	}
	for _, direction := range []string{"input", "output"} {
		raw := attribute(llm.Attributes, "gen_ai."+direction+".messages").StringValue
		if raw == nil || !strings.Contains(*raw, `"flag":false`) || !strings.Contains(*raw, `"count":9007199254740993`) || !strings.Contains(*raw, "fixture-safe argument-marker") {
			t.Fatalf("allowed raw LLM %s lost its source or scalar types: %#v", direction, raw)
		}
		if direction == "input" && (!strings.Contains(*raw, `"count":2`) || !strings.Contains(*raw, "fixture-safe result-marker")) {
			t.Fatal("allowed raw model tool result was lost")
		}
	}
	preview := attribute(llm.Attributes, "input_preview").StringValue
	if preview == nil || !strings.Contains(*preview, "[REDACTED]") || !strings.Contains(*preview, "[ARGUMENT]") || strings.Contains(*preview, "result-marker") || strings.Contains(*preview, "argument-marker") {
		t.Fatalf("mixed tool preview mask/replace failed: %#v", preview)
	}
	if observation := attribute(llm.Attributes, "gtrace.observation.input").StringValue; observation == nil || *observation != *preview {
		t.Fatal("input observation differs from its filtered preview")
	}
	output := attribute(llm.Attributes, "output_preview").StringValue
	outputObservation := attribute(llm.Attributes, "gtrace.observation.output").StringValue
	if drop {
		if output != nil && *output != "" || outputObservation != nil && *outputObservation != "" {
			t.Fatal("preview-only drop left a visible output preview or observation")
		}
	} else if output == nil || !strings.Contains(*output, "[REDACTED]") || strings.Contains(*output, "argument-marker") {
		t.Fatalf("output preview mask failed: %#v", output)
	} else if outputObservation == nil || *outputObservation != *output {
		t.Fatal("output observation differs from its filtered preview")
	}
	value := attribute(llm.Attributes, findingsKey).StringValue
	if value == nil {
		t.Fatal("preview risks did not reach the exported LLM span")
	}
	var findings []map[string]string
	if json.Unmarshal([]byte(*value), &findings) != nil {
		t.Fatal("preview findings are not valid JSON")
	}
	custom := map[string][2]string{}
	for _, finding := range findings {
		if finding["rule_id"] == "hidden" || finding["category"] == "userInput" || finding["category"] == "assistantOutput" {
			t.Fatal("a disabled text source produced a risk finding")
		}
		if !strings.HasPrefix(finding["rule_id"], "preview-") {
			continue
		}
		if len(finding) != 6 || finding["trace_id"] != hex.EncodeToString(llm.TraceID) || finding["span_id"] != hex.EncodeToString(llm.SpanID) || finding["risk_type"] != "custom" {
			t.Fatal("preview finding contains incorrect identity, risk or source content")
		}
		custom[finding["rule_id"]] = [2]string{finding["category"], finding["field_path"]}
	}
	want := map[string][2]string{
		"preview-result":  {"toolResults", "input_preview"},
		"preview-history": {"toolArguments", "input_preview"},
		"preview-output":  {"toolArguments", "output_preview"},
	}
	if !reflect.DeepEqual(custom, want) {
		t.Fatalf("preview source-category/path findings = %#v, want %#v", custom, want)
	}
}
