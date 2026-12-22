package native

import (
	"strings"
	"unicode/utf8"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

// Previews must also represent real structured messages such as tool calls and
// results. This changes only the derived preview and length, not message shape;
// the collector filters the source before constructing exported observations.
func invocationContent(value any, options Options) (any, string, int) {
	return messageContent(value, options, false)
}

func modelContent(value any, options Options) (any, string, int) {
	return messageContent(value, options, true)
}

func messageContent(value any, options Options, model bool) (any, string, int) {
	decoded := decodeContent(value)
	messages, preview, length := content(decoded, options)
	if contentState(decoded) != "present" {
		return messages, preview, length
	}
	if messageText(decoded) == "" || len(toolCallIDs(decoded)) > 0 || model && structuredMessageContent(decoded) {
		length = utf8.RuneCountInString(privacy.FormatPreview(decoded, 0))
		if messages != nil {
			preview = privacy.CapturePreview(messages, options.MaxChars)
		}
	}
	return messages, preview, length
}

// A textual part can accompany a tool result or call. Do not reduce that real
// structured body to its text alone, or rely on an optional tool call ID to
// recognize it. This selects the preview format only; privacy still processes
// each source part in its own category before producing the final preview.
func structuredMessageContent(value any) bool {
	switch value := value.(type) {
	case []any:
		for _, part := range value {
			if structuredMessageContent(part) {
				return true
			}
		}
	case map[string]any:
		if kind := stringValue(value["type"]); kind != "" && kind != "text" && kind != "reasoning" {
			return true
		}
		for _, key := range []string{"tool_calls", "function_call"} {
			if contentPresent(value[key]) {
				return true
			}
		}
		for _, key := range []string{"parts", "content"} {
			if structuredMessageContent(value[key]) {
				return true
			}
		}
	}
	return false
}

// State describes what the source actually supplied. It never guesses why
// Copilot omitted a body, or turns unavailable content into a status sentence.
func contentState(value any) string {
	value = decodeContent(value)
	if value == nil {
		return "missing"
	}
	if !contentPresent(value) {
		return "empty"
	}
	return "present"
}

func contentPresent(value any) bool {
	switch value := value.(type) {
	case nil:
		return false
	case string:
		return value != ""
	case []any:
		for _, part := range value {
			if contentPresent(part) {
				return true
			}
		}
		return false
	case map[string]any:
		// Known message containers can have an explicitly empty body. Keep
		// unknown structures as actual source data, rather than dropping them.
		if _, isMessage := value["role"]; isMessage {
			for _, key := range []string{"parts", "content", "text", "tool_calls"} {
				if contentPresent(value[key]) {
					return true
				}
			}
			for key := range value {
				if key != "role" && key != "parts" && key != "content" && key != "text" && key != "tool_calls" {
					return true
				}
			}
			return false
		}
		if kind := stringValue(value["type"]); kind == "text" || kind == "reasoning" {
			if contentPresent(value["content"]) || contentPresent(value["text"]) {
				return true
			}
			for key := range value {
				if key != "type" && key != "content" && key != "text" {
					return true
				}
			}
			return false
		}
		return len(value) > 0
	default:
		return true
	}
}

func setContentState(attributes map[string]any, direction string, value any, source string, options Options) {
	prefix := "copilot." + direction
	state := contentState(value)
	delete(attributes, prefix+".source")
	delete(attributes, prefix+".missing_reason")
	if state != "missing" {
		attributes[prefix+".source"] = source
	}
	if options.CaptureContent == "none" {
		state = "disabled"
	}
	attributes[prefix+".state"] = state
	if state == "missing" {
		attributes[prefix+".missing_reason"] = "not_exported"
	}
}

func invocationInputValue(root Record) (any, string) {
	value := root.Attributes["gen_ai.input.messages"]
	if contentState(value) == "present" {
		return value, "native_invocation"
	}
	var notifications []any
	for _, event := range root.Events {
		if event.Name != "github.copilot.system.notification" {
			continue
		}
		if text, ok := event.Attributes["github.copilot.message"].(string); ok && strings.TrimSpace(text) != "" {
			notifications = append(notifications, map[string]any{
				"role":  "system",
				"parts": []any{map[string]any{"type": "text", "content": text}},
			})
		}
	}
	if len(notifications) > 0 {
		return notifications, "native_event"
	}
	return value, "native_invocation"
}

func invocationTrigger(root Record) string {
	notification := false
	for _, event := range root.Events {
		switch event.Name {
		case "github.copilot.user.message":
			return "user"
		case "github.copilot.system.notification":
			notification = true
		}
	}
	if notification {
		return "system_notification"
	}
	return ""
}
