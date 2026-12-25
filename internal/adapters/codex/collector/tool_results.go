package collector

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

func (c *contentCapture) toolResultPair(path string, value any) (any, any) {
	if !c.policy.Allows(c.mode, privacy.ToolResults) {
		return nil, nil
	}
	if !c.policy.Allows(c.mode, privacy.Attachments) {
		value, _ = omitToolAttachments(value)
	}
	result := *c
	result.policy = c.policy.WithToolAttachments(privacy.ToolResults, isToolAttachment)
	safe, preview := result.pair(privacy.ToolResults, path, value)
	c.findings = result.findings
	return safe, preview
}

// Omit attachments before the shared policy walks the result. Array slots
// stay in place so indexed rules still address the original result paths.
func omitToolAttachments(value any) (any, bool) {
	switch current := value.(type) {
	case []any:
		var filtered []any
		for i, item := range current {
			if safe, changed := omitToolAttachments(item); changed {
				if filtered == nil {
					filtered = slices.Clone(current)
				}
				filtered[i] = safe
			}
		}
		if filtered != nil {
			return filtered, true
		}
	case map[string]any:
		if isToolAttachment(current) {
			return nil, true
		}
		var filtered map[string]any
		for key, item := range current {
			if safe, changed := omitToolAttachments(item); changed {
				if filtered == nil {
					filtered = maps.Clone(current)
				}
				filtered[key] = safe
			}
		}
		if filtered != nil {
			return filtered, true
		}
	case string:
		return omitEncodedToolAttachments(current)
	}
	return value, false
}

func isToolAttachment(block map[string]any) bool {
	switch block["type"] {
	case "input_image", "input_audio":
		return true
	case "image", "audio": // MCP media blocks
		_, hasData := block["data"].(string)
		return hasData
	case "resource": // MCP embedded binary resources
		resource, _ := block["resource"].(map[string]any)
		_, hasBlob := resource["blob"].(string)
		return hasBlob
	}
	return false
}

func omitEncodedToolAttachments(text string) (any, bool) {
	const whitespace = " \t\r\n"
	start := len(text) - len(strings.TrimLeft(text, whitespace))
	if start == len(text) || (text[start] != '{' && text[start] != '[') {
		return text, false
	}
	end := len(strings.TrimRight(text, whitespace))
	encoded := text[start:end]
	if !json.Valid([]byte(encoded)) {
		return text, false
	}
	decoder := json.NewDecoder(strings.NewReader(encoded))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return text, false
	}
	filtered, changed := omitToolAttachments(value)
	if !changed {
		return text, false
	}
	if filtered == nil {
		return nil, true
	}
	data, err := json.Marshal(filtered)
	if err != nil {
		return nil, true
	}
	return text[:start] + string(data) + text[end:], true
}
