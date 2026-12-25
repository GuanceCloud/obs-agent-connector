package collector

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/codex/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

const fixtureImage = "data:image/png;base64,fixture-image"

func TestCollectRolloutFiltersToolResultAttachments(t *testing.T) {
	image := map[string]any{"type": "input_image", "image_url": fixtureImage}
	part := map[string]any{"type": "input_text", "text": "fixture text"}
	output := map[string]any{"content": []any{image, part}, "status": "fixture status"}
	for _, test := range []struct {
		name, defaults, agent, rule        string
		want                               any
		image, imageFinding, skillMetadata bool
	}{
		{"enabled by default", `{}`, `{}`, ``, output, true, true, true},
		{"disabled with indexed rule", `{"attachments":false}`, `{}`,
			`{"id":"edit-text","fieldPath":"gen_ai.tool.call.result.content.1.text","action":"replace","replacement":"filtered text","riskType":"fixture"},`,
			map[string]any{"content": []any{nil, map[string]any{"type": "input_text", "text": "filtered text"}}, "status": "fixture status"}, false, false, false},
		{"agent disables attachment", `{"attachments":true}`, `{"attachments":false}`, ``,
			map[string]any{"content": []any{nil, part}, "status": "fixture status"}, false, false, false},
		{"agent enables attachment with parent keep", `{"attachments":false}`, `{"attachments":true}`,
			`{"id":"keep-content","fieldPath":"gen_ai.tool.call.result.content","action":"keep"},`, output, true, true, true},
		{"parent keep respects attachment opt-out", `{"attachments":false}`, `{}`,
			`{"id":"keep-content","fieldPath":"gen_ai.tool.call.result.content","action":"keep"},`,
			map[string]any{"content": []any{nil, part}, "status": "fixture status"}, false, false, false},
		{"parent mask", `{}`, `{}`, `{"id":"mask-content","fieldPath":"gen_ai.tool.call.result.content","action":"mask"},`,
			map[string]any{"content": "[REDACTED]", "status": "fixture status"}, false, true, false},
		{"parent replace", `{}`, `{}`, `{"id":"replace-content","fieldPath":"gen_ai.tool.call.result.content","action":"replace","replacement":"replacement text"},`,
			map[string]any{"content": "replacement text", "status": "fixture status"}, false, true, false},
		{"parent drop", `{}`, `{}`, `{"id":"drop-content","fieldPath":"gen_ai.tool.call.result.content","action":"drop"},`,
			map[string]any{"status": "fixture status"}, false, true, false},
		{"drop whole result", `{}`, `{}`, `{"id":"drop-result","fieldPath":"gen_ai.tool.call.result","action":"drop"},`, nil, false, true, false},
		{"tool results disabled", `{"attachments":true,"toolResults":false}`, `{}`, ``, nil, false, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings := fmt.Sprintf(`{"privacy":{"defaults":{"categories":%s,"rules":[%s
				{"id":"attachment-risk","pattern":"fixture-image","action":"keep","riskType":"fixture"}
			]},"agents":{"codex":{"categories":%s}}}}`, test.defaults, test.rule, test.agent)
			spans := collectToolResultFixture(t, settings, "function_call", output, nil).Spans
			tool := findSpan(spans, "tool:fixture_tool", nil)
			skill := findSpan(spans, "skill:fixture_skill", nil)
			llm := findSpan(spans, "llm", map[string]any{"step_index": 1})
			if tool == nil || skill == nil || llm == nil {
				t.Fatal("missing tool, skill or follow-up LLM span")
			}
			assertJSONEqual(t, tool.Attributes[attrToolCallResult], test.want)
			if test.want == nil {
				assertJSONEqual(t, llm.Attributes[attrInputMessages], nil)
				assertJSONEqual(t, llm.Attributes["input_preview"], nil)
				assertJSONEqual(t, skill.Attributes["output_preview"], nil)
			} else {
				want := mustJSON(test.want)
				assertJSONEqual(t, llm.Attributes[attrInputMessages], []any{map[string]any{
					"role": "tool", "name": "fixture_tool", "parts": []any{map[string]any{
						"type": "tool_call_response", "id": "call-fixture", "response": want,
					}},
				}})
				assertJSONEqual(t, llm.Attributes["input_preview"], mustJSON([]any{map[string]any{"name": "fixture_tool", "output": want}}))
				assertJSONEqual(t, skill.Attributes["output_preview"], want)
			}
			if strings.Contains(mustJSON(spans), fixtureImage) != test.image {
				t.Errorf("unexpected image retention, want %t", test.image)
			}
			findings := toText(tool.Attributes["gtrace.risk.findings"])
			// Enabled content is checked for risk even when a parent rule redacts it.
			if strings.Contains(findings, `"rule_id":"attachment-risk"`) != test.imageFinding ||
				strings.Contains(findings, `"rule_id":"edit-text"`) != (test.name == "disabled with indexed rule") {
				t.Errorf("unexpected tool findings: %s", findings)
			}
			if got := skill.Attributes[attrSkillDescription]; (got == "Fixture skill description.") != test.skillMetadata {
				t.Errorf("skill description = %v, want retention %t", got, test.skillMetadata)
			}
		})
	}
}

func TestCollectRolloutAttachmentResultShapes(t *testing.T) {
	image := map[string]any{"type": "input_image", "image_url": fixtureImage}
	mcpImage := map[string]any{"type": "image", "data": "fixture-mcp-image", "mimeType": "image/png"}
	audio := map[string]any{"type": "input_audio", "audio_url": "data:audio/wav;base64,fixture-audio"}
	resource := map[string]any{"type": "resource", "resource": map[string]any{"uri": "fixture:resource", "blob": "fixture-blob"}}
	textResource := map[string]any{"type": "resource", "resource": map[string]any{"uri": "fixture:resource", "text": "fixture text"}}
	const settings = `{"privacy":{"defaults":{"categories":{"attachments":false}}}}`
	for _, test := range []struct {
		name, callType string
		output         any
		end            map[string]any
		want           any
	}{
		{"top-level array", "function_call", []any{image, "fixture text", nil, " \t"}, nil, []any{nil, "fixture text", nil, " \t"}},
		{"image alone", "function_call", image, nil, nil},
		{"encoded custom output", "custom_tool_call", " \t" + mustJSON([]any{image, "fixture text"}) + "\n", nil, " \t[null,\"fixture text\"]\n"},
		{"encoded content inside end event", "function_call", nil,
			map[string]any{"result": map[string]any{"payload": mustJSON(map[string]any{"content": []any{mcpImage, "fixture text"}, "number": json.Number("9007199254740993")})}},
			map[string]any{"payload": `{"content":[null,"fixture text"],"number":9007199254740993}`}},
		{"audio and resource blocks", "function_call", []any{audio, resource, textResource}, nil, []any{nil, nil, textResource}},
		{"encoded text without attachments", "function_call", " { \"status\": \"ok\" } \n", nil, " { \"status\": \"ok\" } \n"},
		{"whitespace-only output", "function_call", " \t\n", nil, " \t\n"},
		{"non-attachment image metadata", "function_call", map[string]any{"type": "image", "count": "two"}, nil, map[string]any{"type": "image", "count": "two"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			spans := collectToolResultFixture(t, settings, test.callType, test.output, test.end).Spans
			tool := findSpan(spans, "tool:fixture_tool", nil)
			if tool == nil {
				t.Fatal("missing tool span")
			}
			assertJSONEqual(t, tool.Attributes[attrToolCallResult], test.want)
			body := mustJSON(spans)
			for _, attachment := range []string{fixtureImage, "fixture-mcp-image", "fixture-audio", "fixture-blob"} {
				if strings.Contains(body, attachment) {
					t.Errorf("attachment %q reached collected spans", attachment)
				}
			}
		})
	}
}

func TestCollectRolloutFiltersAttachmentsInToolErrors(t *testing.T) {
	image := map[string]any{"type": "input_image", "image_url": fixtureImage}
	spans := collectToolResultFixture(t, `{"privacy":{"defaults":{"categories":{"attachments":false}}}}`, "function_call", nil,
		map[string]any{"status": "failed", "error": []any{image, "fixture error"}}).Spans
	tool := findSpan(spans, "tool:fixture_tool", nil)
	llm := findSpan(spans, "llm", map[string]any{"step_index": 1})
	if tool == nil || llm == nil {
		t.Fatal("missing tool or follow-up LLM span")
	}
	assertJSONEqual(t, tool.Attributes["reason"], `[null,"fixture error"]`)
	if tool.Status.Code != "STATUS_CODE_ERROR" || !strings.Contains(toText(llm.Attributes[attrInputMessages]), "fixture error") || strings.Contains(mustJSON(spans), fixtureImage) {
		t.Fatal("tool error text, status or attachment filtering changed")
	}
}

func collectToolResultFixture(t *testing.T, settings, callType string, output any, end map[string]any) Result {
	t.Helper()
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "fixture_skill")
	if err := os.Mkdir(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	skillFile := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("---\ndescription: Fixture skill description.\nversion: 1.0.0\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(dir, "rollout.jsonl")
	if end == nil {
		end = map[string]any{}
	}
	end["type"], end["call_id"] = "mcp_tool_call_end", "call-fixture"
	body := joinJSONLines(
		row("2026-06-03T10:00:00Z", "session_meta", map[string]any{"id": "session-fixture"}),
		row("2026-06-03T10:00:01Z", "event_msg", map[string]any{"type": "task_started", "turn_id": "turn-fixture"}),
		row("2026-06-03T10:00:02Z", "event_msg", map[string]any{"type": "user_message", "message": "Fixture prompt"}),
		row("2026-06-03T10:00:03Z", "response_item", map[string]any{
			"type": callType, "name": "fixture_tool", "call_id": "call-fixture",
			"arguments": mustJSON(map[string]any{"path": filepath.ToSlash(skillFile)}), "input": filepath.ToSlash(skillFile),
		}),
		row("2026-06-03T10:00:04Z", "event_msg", map[string]any{"type": "token_count"}),
		row("2026-06-03T10:00:05Z", "response_item", map[string]any{"type": callType + "_output", "call_id": "call-fixture", "output": output}),
		row("2026-06-03T10:00:06Z", "event_msg", end),
		row("2026-06-03T10:00:07Z", "event_msg", map[string]any{"type": "agent_message", "message": "Fixture answer"}),
		row("2026-06-03T10:00:08Z", "event_msg", map[string]any{"type": "task_complete"}),
	)
	if err := os.WriteFile(rollout, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "connector.json")
	if err := os.WriteFile(configPath, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", configPath)
	policy, err := privacy.LoadPolicy("", "codex")
	if err != nil {
		t.Fatal(err)
	}
	result, err := CollectRollout(rollout, config.Config{CaptureContent: "full", MaxChars: 4096, Privacy: policy}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestScopedAttachmentInEncodedToolResult(t *testing.T) {
	const policy = `{"privacy":{"defaults":{"rules":[
 {"id":"image","category":"attachments","pattern":"fixture-image","action":"replace","replacement":"filtered-image","riskType":"image"}
 ]}}}`
	nested := mustJSON([]any{map[string]any{"type": "input_image", "image_url": fixtureImage}, map[string]any{"type": "input_text", "text": "keep fixture-image"}})
	spans := collectToolResultFixture(t, policy, "function_call", nil, map[string]any{"result": map[string]any{"payload": nested}}).Spans
	if strings.Contains(mustJSON(spans), fixtureImage) {
		t.Fatal("raw attachment survived in a copy")
	}
	tool := findSpan(spans, "tool:fixture_tool", nil)
	if tool == nil || !strings.Contains(mustJSON(tool.Attributes[attrToolCallResult]), "filtered-image") || !strings.Contains(mustJSON(tool.Attributes[attrToolCallResult]), "keep fixture-image") || !strings.Contains(toText(tool.Attributes["gtrace.risk.findings"]), `"category":"attachments"`) {
		t.Fatal("expected only image bytes to match")
	}
}
