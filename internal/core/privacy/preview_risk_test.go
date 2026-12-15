package privacy

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
)

func TestStructuredPreviewRiskCategories(t *testing.T) {
	const rules = `"rules":[
  {"id":"result","fieldPath":"input_preview","pattern":"result-marker","action":"mask","riskType":"custom"},
  {"id":"history","fieldPath":"input_preview","pattern":"argument-marker","action":"replace","replacement":"edited","riskType":"custom"},
  {"id":"request","fieldPath":"output_preview","pattern":"argument-marker","action":"mask","riskType":"custom"},
  {"id":"hidden","fieldPath":"*","pattern":"hidden-text","action":"keep","riskType":"custom"}
 ]`
	text := map[string]any{"type": "text", "content": "hidden-text"}
	call := map[string]any{"type": "tool_call", "arguments": map[string]any{"value": "argument-marker"}}
	result := map[string]any{"type": "tool_call_response", "response": "result-marker"}
	msg := func(role string, parts ...any) any { return map[string]any{"role": role, "parts": parts} }
	input := []any{msg("user", text), msg("tool", result)}
	output := []any{msg("assistant", text, call)}
	for _, tc := range []struct {
		name                     string
		history, parts, toolsOff bool
	}{
		{"messages", false, false, false},
		{"parts", false, true, false},
		{"mixed history", true, true, false},
		{"disabled sources", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			categories := `"userInput":false,"assistantOutput":false`
			if tc.toolsOff {
				categories += `,"toolResults":false,"toolArguments":false`
			}
			c := testCollector(t, `{"privacy":{"defaults":{"categories":{`+categories+`},`+rules+`}}}`)
			history := input
			if tc.history {
				history = append(history, msg("assistant", call))
			}
			preview := CapturePreview(output, RawContent)
			if tc.parts {
				preview = CapturePreview([]any{text, call}, RawContent)
			}
			turn := model.Turn{StartUnixNano: 1, EndUnixNano: 2, FinalStatus: model.FinalStatusCompleted, LLMCalls: []model.LLMCall{{
				InputMessages: history, InputPreview: CapturePreview(history, RawContent), OutputMessages: output, OutputPreview: preview,
			}}}
			found := c.FilterTurn(&turn)
			if c.Policy.Allows(c.Mode, UserInput) || c.Policy.Allows(c.Mode, AssistantOutput) {
				t.Fatal("collector policy changed")
			}
			spans := (semantic.Builder{}).Build(turn)
			found.Attach(spans)
			wire := proto.EncodeExportTraceServiceRequest(otlp.SpansToProtoRequest(spans))
			if bytes.Contains(wire, []byte("hidden-text")) {
				t.Fatal("disabled text reached wire")
			}
			decoded, err := proto.DecodeExportTraceServiceRequest(wire)
			if err != nil {
				t.Fatal(err)
			}
			attrs := map[string]string{}
			for _, kv := range decoded.ResourceSpans[0].ScopeSpans[0].Spans[1].Attributes {
				if kv.Value.StringValue != nil {
					attrs[kv.Key] = *kv.Value.StringValue
				}
			}
			if tc.toolsOff {
				if attrs[findingsAttribute] != "" || attrs["input_preview"] != "" || attrs["output_preview"] != "" || bytes.Contains(wire, []byte("-marker")) {
					t.Fatal("disabled sources produced content or findings")
				}
				return
			}
			if !strings.Contains(attrs[InputMessages], "result-marker") || !strings.Contains(attrs[OutputMessages], "argument-marker") {
				t.Fatal("allowed messages were altered")
			}
			for _, side := range []string{"input", "output"} {
				preview := attrs[side+"_preview"]
				if !strings.Contains(preview, masked) || strings.Contains(preview, "-marker") || attrs["gtrace.observation."+side] != preview {
					t.Errorf("incorrect %s preview or observation", side)
				}
			}
			want := map[string]Category{"result": ToolResults, "request": ToolArguments}
			if tc.history {
				want["history"] = ToolArguments
				if !strings.Contains(attrs["input_preview"], "edited") {
					t.Fatal("missing history edit")
				}
			}
			var findings []Finding
			if json.Unmarshal([]byte(attrs[findingsAttribute]), &findings) != nil {
				t.Fatal("missing risk findings")
			}
			got := map[string]Category{}
			for _, f := range findings {
				got[f.RuleID] = f.Category
				path := "input_preview"
				if f.RuleID == "request" {
					path = "output_preview"
				}
				if f.RiskType != "custom" || f.FieldPath != path {
					t.Fatal("wrong preview finding path or risk")
				}
			}
			if len(findings) != len(want) || !reflect.DeepEqual(got, want) {
				t.Errorf("risk categories = %v, want %v", got, want)
			}
		})
	}
}

func TestPreviewRiskOnlyUsesRenderedParts(t *testing.T) {
	c := testCollector(t, `{"privacy":{"defaults":{"categories":{"userInput":false},"rules":[
		{"id":"marker","fieldPath":"input_preview","pattern":"marker","action":"drop","riskType":"custom"}
	]}}}`)
	input := []any{
		map[string]any{"role": "tool", "parts": []any{map[string]any{"type": "tool_call_response", "response": "marker and more text"}}},
		map[string]any{"role": "assistant", "parts": []any{map[string]any{"type": "tool_call", "arguments": "marker"}}},
	}
	preview := CapturePreview(input, RawContent)
	c.MaxChars = strings.Index(preview, "marker") + len("marker")
	turn := model.Turn{InputPreview: preview, InputMessages: input}
	found := c.FilterTurn(&turn)
	want := TurnFindings{{{RuleID: "marker", FieldPath: "input_preview", RiskType: "custom", Category: ToolResults}}}
	if turn.InputPreview != "" || turn.InputMessages == nil || !reflect.DeepEqual(found, want) {
		t.Errorf("wrong preview drop or risk attribution after clipping: %v", found)
	}
}

func TestStructuredPreviewRequiresOriginal(t *testing.T) {
	c := testCollector(t, `{"privacy":{"defaults":{"categories":{"userInput":false},"rules":[
		{"id":"marker","fieldPath":"input_preview","pattern":"marker","action":"keep","riskType":"custom"}
	]}}}`)
	turn := model.Turn{InputMessages: []any{
		map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": "hidden"}}},
		map[string]any{"role": "tool", "parts": []any{map[string]any{"type": "tool_call_response", "response": "marker"}}},
	}}
	found := c.FilterTurn(&turn)
	if turn.InputMessages == nil || turn.InputPreview != "" || len(found[0]) != 0 {
		t.Fatal("an absent preview must not be created while attributing risk")
	}
}
