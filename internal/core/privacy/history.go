package privacy

// ToolResultHistory preserves the field paths of a native tool result when
// filtering its text copy in model history. Only text parts enter this copy.
func ToolResultHistory(value any, wrapped bool) (any, bool) {
	if object, ok := value.(map[string]any); ok {
		value, wrapped = object["content"], true
	}
	textCount := 0
	if parts, ok := value.([]any); ok {
		textParts := make([]any, min(len(parts), maxItems))
		for i := range textParts {
			part, _ := parts[i].(map[string]any)
			if text, ok := part["text"].(string); part["type"] == "text" && ok {
				textParts[i] = map[string]any{"type": "text", "text": text}
				textCount++
			}
		}
		value = textParts
	} else if _, ok := value.(string); !ok {
		return nil, false
	} else if !wrapped {
		return value, false
	}
	if wrapped {
		return map[string]any{"content": value}, textCount > 1
	}
	return value, textCount > 1
}
