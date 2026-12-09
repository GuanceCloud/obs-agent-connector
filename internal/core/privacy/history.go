package privacy

import (
	"math"
	"strings"
)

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

// FilterJoinedText handles matches across text parts. When a joined
// replacement is needed, it clears the original text slots while retaining the
// indices of other parts. Conflicting part-level edits omit the joined copy.
func (p Policy) FilterJoinedText(mode string, category Category, path string, raw, filtered []any, maxChars int) (string, []Finding) {
	if !p.Allows(mode, category) {
		return "", nil
	}
	parts := messageTextParts(raw)
	if len(parts) < 2 {
		return "", nil
	}
	original := strings.TrimSpace(strings.Join(parts, "\n"))
	current := strings.TrimSpace(strings.Join(messageTextParts(filtered), "\n"))
	safe, findings := p.Apply(mode, category, path, original, math.MaxInt)
	if safe == original || safe == current {
		return "", findings
	}
	for i, part := range filtered {
		if value, _ := part.(map[string]any); value["type"] == "text" {
			filtered[i] = map[string]any{"type": "omitted"}
		}
	}
	text, _ := safe.(string)
	if current != original {
		return "", findings
	}
	return clip(text, queueLimit(maxChars)), findings
}

func messageTextParts(parts []any) []string {
	var texts []string
	for _, part := range parts {
		value, _ := part.(map[string]any)
		if value["type"] != "text" {
			continue
		}
		text, ok := value["text"].(string)
		if !ok {
			text, ok = value["content"].(string)
		}
		if ok {
			texts = append(texts, text)
		}
	}
	return texts
}
