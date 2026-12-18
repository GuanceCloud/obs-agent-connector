package receiver

import (
	"encoding/json"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

// This receiver-only flag is not accepted from native OTLP attributes and is
// never copied to an output span. It retains presence, not censored content.
const filteredNotificationBody = "_obs_copilot_filtered_notification_body"

func markFilteredNotificationInput(turn *model.Turn, root native.Record) {
	if turn.InputMessages != nil || turn.ExtraAttributes["copilot.input.state"] != "missing" {
		return
	}
	for _, event := range root.Events {
		if event.Name == "github.copilot.system.notification" && event.Attributes[filteredNotificationBody] == true {
			turn.ExtraAttributes["copilot.input.state"] = "filtered"
			turn.ExtraAttributes["copilot.input.source"] = "native_event"
			delete(turn.ExtraAttributes, "copilot.input.missing_reason")
			return
		}
	}
}

// The producer body is removed before native normalization when capture is
// disabled. Preserve that distinction from a body never exported by Copilot.
func markDisabledContent(turn *model.Turn, collector privacy.Collector) {
	mark := func(attributes map[string]any, input, output any) {
		for direction, category := range map[string]privacy.Category{
			"input": privacy.UserInput, "output": privacy.AssistantOutput,
		} {
			prefix := "copilot." + direction
			body := input
			if direction == "output" {
				body = output
			}
			if attributes[prefix+".state"] == "present" && body == nil {
				attributes[prefix+".state"] = "filtered"
				delete(attributes, prefix+".missing_reason")
			}
			if body == nil && !collector.Policy.Allows(collector.Mode, category) {
				attributes[prefix+".state"] = "disabled"
				delete(attributes, prefix+".source")
				delete(attributes, prefix+".missing_reason")
			}
		}
	}
	mark(turn.ExtraAttributes, turn.InputMessages, turn.OutputMessages)
	for i := range turn.LLMCalls {
		call := &turn.LLMCalls[i]
		mark(call.ExtraAttributes, call.InputMessages, call.OutputMessages)
	}
}

// Structured model history can contain independently controlled categories.
// Keep its exact bounded native value when any actual role or typed part is
// allowed. Disabled portions exist only in the existing ephemeral trace buffer
// until native.FilterTurn filters them once; no body is logged or written to disk.
func messageHasAllowedContent(value any, fallback privacy.Category, collector privacy.Collector, depth int) bool {
	if depth > 32 {
		return false
	}
	allowed := func(category privacy.Category) bool { return collector.Policy.Allows(collector.Mode, category) }
	switch value := value.(type) {
	case string:
		text := strings.TrimSpace(value)
		if text != "" && (text[0] == '[' || text[0] == '{') {
			var decoded any
			if json.Unmarshal([]byte(text), &decoded) == nil {
				return messageHasAllowedContent(decoded, fallback, collector, depth+1)
			}
		}
		return allowed(fallback)
	case []any:
		for _, item := range value {
			if messageHasAllowedContent(item, fallback, collector, depth+1) {
				return true
			}
		}
	case map[string]any:
		knownRole := true
		switch value["role"] {
		case "user", "human":
			fallback = privacy.UserInput
		case "assistant":
			fallback = privacy.AssistantOutput
		case "system", "developer":
			fallback = privacy.SystemInstructions
		case "tool":
			fallback = privacy.ToolResults
			if !allowed(fallback) {
				return false
			}
		default:
			knownRole = false
		}
		// The actual role is enough to retain a permitted message, including
		// opaque result objects and fields introduced by a future producer.
		// The final sanitizer still controls every nested content category.
		if knownRole && allowed(fallback) {
			return true
		}
		switch value["type"] {
		case "tool_call", "tool_use", "toolCall", "tool-call":
			return allowed(privacy.ToolArguments)
		case "tool_result", "tool_call_response":
			return allowed(privacy.ToolResults)
		case "image", "image_url", "input_image", "file", "attachment", "audio":
			return allowed(privacy.Attachments)
		}
		for _, key := range []string{"tool_calls", "function_call"} {
			if value[key] != nil && allowed(privacy.ToolArguments) {
				return true
			}
		}
		for _, key := range []string{"parts", "content", "text"} {
			if value[key] != nil && messageHasAllowedContent(value[key], fallback, collector, depth+1) {
				return true
			}
		}
	}
	return false
}
