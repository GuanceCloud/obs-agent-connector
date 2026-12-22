package privacy

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

func TestFilterStructuredPreviewUsesSafeSourcesWithoutRepeatingGlobalRules(t *testing.T) {
	c := testCollector(t, `{"privacy":{"defaults":{"categories":{"userInput":false,"assistantOutput":false},"rules":[
		{"id":"global","pattern":"fixture","action":"replace","replacement":"fixture-safe"},
		{"id":"result","fieldPath":"input_preview","pattern":"result-marker","action":"mask","riskType":"custom"},
		{"id":"arguments","fieldPath":"input_preview","pattern":"argument-marker","action":"replace","replacement":"edited","riskType":"custom"}
	]}}}`)
	result := `fixture-safe result-marker "quoted"`
	args := []any{map[string]any{"function": map[string]any{"arguments": map[string]any{
		"value": "fixture-safe argument-marker", "count": json.Number("9007199254740993"), "flag": false,
	}}}}
	value := []any{map[string]any{"role": "tool", "content": result}, map[string]any{"role": "assistant", "tool_calls": args}}
	before, _ := json.Marshal(value)
	encodedResult, _ := json.Marshal(result)
	preview, found := c.FilterStructuredPreview("input_preview", value, []PreviewSource{
		{Category: ToolResults, Value: json.RawMessage(encodedResult)},
		{Category: ToolArguments, Value: args},
	})
	if !strings.Contains(preview, "fixture-safe [REDACTED]") || !strings.Contains(preview, "fixture-safe edited") || strings.Contains(preview, "fixture-safe-safe") {
		t.Fatalf("preview rules were skipped or global filtering was repeated: %q", preview)
	}
	want := []Finding{
		{RuleID: "arguments", RiskType: "custom", Category: ToolArguments, FieldPath: "input_preview"},
		{RuleID: "result", RiskType: "custom", Category: ToolResults, FieldPath: "input_preview"},
	}
	if !reflect.DeepEqual(found, want) {
		t.Fatalf("mixed scalar/structured source risk = %#v, want %#v", found, want)
	}
	after, _ := json.Marshal(value)
	if string(before) != string(after) || !strings.Contains(string(after), `"count":9007199254740993`) || !strings.Contains(string(after), `"flag":false`) {
		t.Fatal("a preview operation changed its already filtered source or scalar types")
	}
	for _, empty := range []struct {
		value   any
		sources []PreviewSource
	}{{nil, []PreviewSource{{Category: ToolResults, Value: result}}}, {value, nil}} {
		if preview, found := c.FilterStructuredPreview("input_preview", empty.value, empty.sources); preview != "" || len(found) != 0 {
			t.Fatal("an absent preview value or absent sources produced content/findings")
		}
	}
	c.Mode = "none"
	if preview, found := c.FilterStructuredPreview("input_preview", value, []PreviewSource{{Category: ToolArguments, Value: args}}); preview != "" || len(found) != 0 {
		t.Fatal("disabled capture produced preview content/findings")
	}
}

func TestFilterStructuredPreviewAttributesOnlyVisibleSourceRanges(t *testing.T) {
	c := testCollector(t, `{"privacy":{"defaults":{"categories":{"userInput":false},"rules":[
		{"id":"marker","fieldPath":"input_preview","pattern":"marker","action":"drop","riskType":"custom"}
	]}}}`)
	first := map[string]any{"type": "tool_call_response", "response": "marker and more text"}
	second := map[string]any{"type": "tool_call", "arguments": "marker"}
	value := []any{
		map[string]any{"role": "tool", "parts": []any{first}},
		map[string]any{"role": "assistant", "parts": []any{second}},
	}
	full := FormatPreview(value, 0)
	c.MaxChars = strings.Index(full, "marker") + len("marker")
	preview, found := c.FilterStructuredPreview("input_preview", value, []PreviewSource{
		{Category: ToolResults, Value: first}, {Category: ToolArguments, Value: second},
	})
	want := []Finding{{RuleID: "marker", FieldPath: "input_preview", RiskType: "custom", Category: ToolResults}}
	if preview != "" || !reflect.DeepEqual(found, want) {
		t.Fatalf("preview clipping attributed risk to an unrendered source: %#v", found)
	}
}

func TestToolRoleAttachmentsRequireBothContentCategories(t *testing.T) {
	for _, results := range []bool{false, true} {
		for _, attachments := range []bool{false, true} {
			config, err := json.Marshal(map[string]any{"privacy": map[string]any{"defaults": map[string]any{
				"categories": map[string]bool{"userInput": false, "assistantOutput": false, "toolResults": results, "attachments": attachments},
				"rules":      []map[string]string{{"id": "image", "pattern": "attachment-marker", "action": "keep", "riskType": "custom"}},
			}}})
			if err != nil {
				t.Fatal(err)
			}
			c := testCollector(t, string(config))
			input := []any{
				map[string]any{"role": "tool", "parts": []any{map[string]any{"type": "image", "content": "attachment-marker"}}},
				map[string]any{"role": "assistant", "parts": []any{map[string]any{"type": "tool_call", "arguments": "allowed-argument"}}},
			}
			before, _ := json.Marshal(input)
			turn := model.Turn{InputMessages: input, InputPreview: FormatPreview(input, 0), LLMCalls: []model.LLMCall{{
				InputMessages: input, InputPreview: FormatPreview(input, 0), Usage: model.Usage{InputTokens: 101, OutputTokens: 17},
			}}}
			found := c.FilterTurn(&turn)
			body, _ := json.Marshal(turn)
			wantImage := results && attachments
			if strings.Contains(string(body), "attachment-marker") != wantImage || !strings.Contains(string(body), "allowed-argument") {
				t.Fatalf("toolResults=%t attachments=%t did not gate images independently from allowed arguments", results, attachments)
			}
			for _, findings := range found {
				imageFound := false
				for _, finding := range findings {
					imageFound = imageFound || finding.RuleID == "image"
				}
				if imageFound != wantImage {
					t.Fatal("a disabled tool-result attachment produced a risk, or an enabled attachment lost its risk")
				}
			}
			after, _ := json.Marshal(input)
			if string(before) != string(after) || turn.LLMCalls[0].Usage != (model.Usage{InputTokens: 101, OutputTokens: 17}) {
				t.Fatal("category gating changed the native source or model usage")
			}
		}
	}
}
