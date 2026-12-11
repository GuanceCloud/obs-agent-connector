package native

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

const datetimeOpen = "<current_datetime>"
const datetimeClose = "</current_datetime>\n\n"
const reminderOpen = "\n\n<system_reminder>\n"

var datetimePattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T(?:[01][0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9](?:\.[0-9]{1,9})?(?:Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])$`)

// This literal was observed in the shared runtime used by the new Harness.
// Its text is data to recognize, never an instruction for the connector.
const harnessTitleReminder = reminderOpen + "Reminder: This chat currently has an auto-generated or placeholder title. If the user references an issue or PR, fetch it first. Please give the chat a short, descriptive title based on the user's intent by calling `rename_chat` with `automatic: true`, silently and without a preamble. Do not spend a separate step on renaming: make the `rename_chat` call in the same message as your reply or your other tool calls, never before them. The user must not know that you are renaming. Do not skip it.\n</system_reminder>"

type inputNormalization struct {
	state, template, reason string
}

// invocationInput only unwraps a recognized outer layer in one user text.
// Source objects are never mutated, and model inputs use content() directly.
func invocationInput(value any, sessionID string, options Options) (any, string, int, inputNormalization) {
	decoded := decodeContent(value)
	if decoded == nil {
		messages, preview, length := content(value, options)
		return messages, preview, length, inputNormalization{state: "missing"}
	}
	text, replace, ok := singleUserText(decoded)
	result := inputNormalization{state: "preserved", reason: "unsupported_message_structure"}
	if ok {
		clean, template, reason := unwrapInputText(text, sessionID)
		result.reason = reason
		if template != "" {
			decoded = replace(clean)
			result = inputNormalization{state: "extracted", template: template}
		}
	}
	messages, preview, length := content(decoded, options)
	return messages, preview, length, result
}

func singleUserText(value any) (string, func(string) any, bool) {
	messages, ok := value.([]any)
	if !ok || len(messages) != 1 {
		return "", nil, false
	}
	message, ok := messages[0].(map[string]any)
	if !ok || message["role"] != "user" {
		return "", nil, false
	}
	clone := func(source map[string]any) map[string]any {
		target := make(map[string]any, len(source))
		for k, v := range source {
			target[k] = v
		}
		return target
	}
	if text, ok := message["content"].(string); ok {
		if _, exists := message["parts"]; exists {
			return "", nil, false
		}
		return text, func(clean string) any {
			next := clone(message)
			next["content"] = clean
			return []any{next}
		}, true
	}
	field := "parts"
	if _, exists := message["content"]; exists {
		if _, both := message["parts"]; both {
			return "", nil, false
		}
		field = "content"
	}
	parts, ok := message[field].([]any)
	if !ok || len(parts) != 1 {
		return "", nil, false
	}
	part, ok := parts[0].(map[string]any)
	if !ok || part["type"] != "text" {
		return "", nil, false
	}
	key := "content"
	if _, exists := part["text"]; exists {
		if _, both := part["content"]; both {
			return "", nil, false
		}
		key = "text"
	}
	text, ok := part[key].(string)
	if !ok {
		return "", nil, false
	}
	return text, func(clean string) any {
		next, nextPart := clone(message), clone(part)
		nextPart[key] = clean
		next[field] = []any{nextPart}
		return []any{next}
	}, true
}

func unwrapInputText(text, sessionID string) (string, string, string) {
	if !strings.HasPrefix(text, datetimeOpen) {
		return text, "", "unrecognized_template"
	}
	remaining := text[len(datetimeOpen):]
	// An RFC3339 timestamp with nanoseconds and a numeric offset is at most
	// 35 bytes. Reject a malformed prefix without scanning the user's whole text.
	date, _, found := strings.Cut(remaining[:min(len(remaining), 35+len(datetimeClose))], datetimeClose)
	if !found {
		return text, "", "invalid_datetime_prefix"
	}
	body := remaining[len(date)+len(datetimeClose):]
	if !datetimePattern.MatchString(date) {
		return text, "", "invalid_datetime_prefix"
	}
	if _, err := time.Parse(time.RFC3339Nano, date); err != nil {
		return text, "", "invalid_datetime_prefix"
	}
	template := "datetime"
	if at := strings.LastIndex(body, "<system_reminder"); at >= 0 && !inCodeFence(body, at) {
		start := at - 2
		if start < 0 || !strings.HasPrefix(body[start:], reminderOpen) {
			return text, "", "unrecognized_reminder"
		}
		tail := body[start:]
		switch {
		case tail == harnessTitleReminder:
			template = "datetime_harness_title"
		case contextReminder(tail, sessionID):
			template = "datetime_context_window"
		default:
			return text, "", "unrecognized_reminder"
		}
		body = body[:start]
		// A copied complete wrapper may itself be user content. If removing
		// this tail would split such a wrapper, preserve the whole native input.
		if strings.HasPrefix(body, datetimeOpen) && !hasKnownReminder(body, sessionID) {
			return text, "", "ambiguous_nested_wrapper"
		}
	} else if strings.Contains(body, "</system_reminder>") && at < 0 {
		return text, "", "unrecognized_reminder"
	}
	return body, template, ""
}

func hasKnownReminder(text, sessionID string) bool {
	at := strings.LastIndex(text, reminderOpen)
	return at >= 0 && (text[at:] == harnessTitleReminder || contextReminder(text[at:], sessionID))
}

func contextReminder(tail, sessionID string) bool {
	lines := strings.Split(tail, "\n")
	if len(lines) != 9 || sessionID == "" || lines[0] != "" || lines[1] != "" || lines[2] != "<system_reminder>" || lines[3] != "<context_window>" || lines[7] != "</context_window>" || lines[8] != "</system_reminder>" {
		return false
	}
	first, a := strings.CutPrefix(lines[4], "First context window id: "+sessionID+":v2:")
	current, b := strings.CutPrefix(lines[5], "Current context window id: "+sessionID+":v2:")
	count, c := strings.CutPrefix(lines[6], "Context window number: ")
	if !a || !b || !c || first != "0" || current == "" || count == "" {
		return false
	}
	index, err := strconv.ParseUint(current, 10, 64)
	if err != nil || strconv.FormatUint(index, 10) != current {
		return false
	}
	number, err := strconv.ParseUint(count, 10, 64)
	return err == nil && number > 0 && strconv.FormatUint(number, 10) == count && number-1 == index
}

// Do not interpret tags in a user's fenced XML/code example as a runtime tail.
func inCodeFence(text string, position int) bool {
	var marker byte
	width := 0
	for _, line := range strings.Split(text[:position], "\n") {
		line = strings.TrimLeft(line, " \t")
		if line == "" || (line[0] != '`' && line[0] != '~') {
			continue
		}
		count := 0
		for count < len(line) && line[count] == line[0] {
			count++
		}
		if count < 3 {
			continue
		}
		if marker == 0 {
			marker, width = line[0], count
		} else if marker == line[0] && count >= width && strings.TrimSpace(line[count:]) == "" {
			marker, width = 0, 0
		}
	}
	return marker != 0
}
