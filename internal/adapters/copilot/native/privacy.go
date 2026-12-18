package native

import (
	"encoding/json"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

// FilterTurn keeps Copilot's accepted role/content message layouts intact.
// Native parts messages still use the shared collector unchanged. Other
// messages are filtered by their own role and actual field paths before they
// rejoin that result; no uncensored source value is restored afterwards.
func FilterTurn(c privacy.Collector, turn *model.Turn) privacy.TurnFindings {
	// Preparation runs before the shared collector's own copy-on-write pass.
	// A caller can retain another value copy of the normalized source turn.
	turn.LLMCalls = slices.Clone(turn.LLMCalls)
	turn.AssistantOutputs = slices.Clone(turn.AssistantOutputs)
	var plans []legacyMessagePlan
	add := func(destination legacyMessageDestination, path string, index int) {
		value, preview := destination.fields(turn, path)
		if plan, ok := prepareLegacyMessages(c, value, preview, path, index); ok {
			plan.destination = destination
			plans = append(plans, plan)
		}
	}
	add(legacyMessageDestination{kind: legacyRoot}, privacy.InputMessages, 0)
	add(legacyMessageDestination{kind: legacyRoot}, privacy.OutputMessages, 0)
	for i := range turn.LLMCalls {
		destination := legacyMessageDestination{kind: legacyLLM, index: i}
		add(destination, privacy.InputMessages, i+1)
		add(destination, privacy.OutputMessages, i+1)
	}
	index := 1 + len(turn.LLMCalls)
	for _, tool := range turn.ToolCalls {
		index++
		if tool.Skill != nil && strings.TrimSpace(tool.Skill.Name) != "" {
			index++
		}
	}
	for i := range turn.AssistantOutputs {
		add(legacyMessageDestination{kind: legacyAssistant, index: i}, privacy.OutputMessages, index+i)
	}
	found := c.FilterTurn(turn)
	for _, plan := range plans {
		// FilterTurn can replace the slices containing these fields. Resolve
		// their stable position again instead of retaining element pointers.
		value, preview := plan.destination.fields(turn, plan.path)
		var restored []any
		known := map[int]any{}
		if messages, ok := (*value).([]any); ok {
			for _, item := range messages {
				if message, ok := item.(map[string]any); ok {
					if index, ok := message[plan.marker].(int); ok {
						delete(message, plan.marker)
						known[index] = message
					}
				}
			}
		}
		for i := 0; i < plan.count; i++ {
			if message := plan.legacy[i]; message != nil {
				restored = append(restored, message)
			} else if message := known[i]; message != nil {
				restored = append(restored, message)
			}
		}
		*value = nil
		if len(restored) != 0 {
			*value = restored
		}
		if plan.previewPresent && len(restored) != 0 {
			var derived any = restored
			if plan.plain {
				derived = messageText(restored)
			}
			category, field := privacy.AssistantOutput, "output_preview"
			if plan.path == privacy.InputMessages {
				category, field = privacy.UserInput, "input_preview"
			}
			if !plan.plain && !c.Policy.Allows(c.Mode, category) {
				text, previewFound := c.FilterStructuredPreview(field, derived, legacyPreviewSources(restored, plan.path))
				*preview = text
				plan.findings = append(plan.findings, previewFound...)
				found[plan.index] = append(found[plan.index], plan.findings...)
				continue
			}
			text := privacy.FormatPreview(derived, c.MaxChars)
			// A prepared, already-filtered string lets the existing collector
			// apply only preview-path rules, without repeating global redaction.
			var previewTurn model.Turn
			prepared := privacy.Prepared{Path: plan.path, Value: text}
			if plan.path == privacy.InputMessages {
				previewTurn.InputMessages, previewTurn.InputPreview = prepared, text
			} else {
				previewTurn.OutputMessages, previewTurn.OutputPreview = prepared, text
			}
			previewFound := c.FilterTurn(&previewTurn)
			if plan.path == privacy.InputMessages {
				*preview = previewTurn.InputPreview
			} else {
				*preview = previewTurn.OutputPreview
			}
			plan.findings = append(plan.findings, previewFound[0]...)
		}
		found[plan.index] = append(found[plan.index], plan.findings...)
	}
	return found
}

// The body has already passed source and canonical rules. Describe only its
// visible sources, in the same key order used by JSON rendering, so preview
// rules can attribute mixed tool arguments and results independently.
func legacyPreviewSources(messages []any, path string) []privacy.PreviewSource {
	var sources []privacy.PreviewSource
	add := func(category privacy.Category, value any) {
		if value == nil {
			return
		}
		if text, ok := value.(string); ok {
			body, _ := json.Marshal(text)
			value = json.RawMessage(body)
		}
		sources = append(sources, privacy.PreviewSource{Category: category, Value: value})
	}
	for _, item := range messages {
		message, ok := item.(map[string]any)
		if !ok {
			continue
		}
		category := messageCategory(message["role"], path)
		keys := make([]string, 0, len(message))
		for key := range message {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			switch key {
			case "role":
				continue
			case "tool_calls", "function_call":
				add(privacy.ToolArguments, message[key])
			case "parts", "content":
				if parts, ok := message[key].([]any); ok {
					for _, part := range parts {
						source := category
						if object, ok := part.(map[string]any); ok {
							source = legacyPartCategory(object["type"], category)
						}
						add(source, part)
					}
				} else {
					add(category, message[key])
				}
			default:
				add(category, message[key])
			}
		}
	}
	return sources
}

type legacyMessageKind uint8

const (
	legacyRoot legacyMessageKind = iota
	legacyLLM
	legacyAssistant
)

type legacyMessageDestination struct {
	kind  legacyMessageKind
	index int
}

func (d legacyMessageDestination) fields(turn *model.Turn, path string) (*any, *string) {
	switch d.kind {
	case legacyLLM:
		call := &turn.LLMCalls[d.index]
		if path == privacy.InputMessages {
			return &call.InputMessages, &call.InputPreview
		}
		return &call.OutputMessages, &call.OutputPreview
	case legacyAssistant:
		output := &turn.AssistantOutputs[d.index]
		return &output.OutputMessages, &output.OutputPreview
	default:
		if path == privacy.InputMessages {
			return &turn.InputMessages, &turn.InputPreview
		}
		return &turn.OutputMessages, &turn.OutputPreview
	}
}

type legacyMessagePlan struct {
	destination    legacyMessageDestination
	path, marker   string
	index, count   int
	plain          bool
	previewPresent bool
	legacy         map[int]any
	findings       []privacy.Finding
}

func prepareLegacyMessages(c privacy.Collector, value *any, preview *string, path string, index int) (legacyMessagePlan, bool) {
	messages, ok := (*value).([]any)
	if !ok {
		return legacyMessagePlan{}, false
	}
	legacy := false
	marker := "_obs_copilot_message_index"
	keys := map[string]bool{}
	for _, item := range messages {
		if message, ok := item.(map[string]any); ok {
			if _, hasParts := message["parts"].([]any); !hasParts {
				legacy = true
			}
			for key := range message {
				keys[key] = true
			}
		}
	}
	for keys[marker] {
		marker += "_"
	}
	if !legacy {
		return legacyMessagePlan{}, false
	}
	plan := legacyMessagePlan{path: path, marker: marker, index: index, count: len(messages),
		plain: *preview == privacy.FormatPreview(messageText(messages), 0), previewPresent: *preview != "", legacy: map[int]any{}}
	delegated := make([]any, len(messages))
	for i, item := range messages {
		message, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if message["role"] == "tool" && !c.Policy.Allows(c.Mode, privacy.ToolResults) {
			continue
		}
		if _, hasParts := message["parts"].([]any); hasParts {
			copy := make(map[string]any, len(message)+1)
			for key, value := range message {
				copy[key] = value
			}
			copy[marker] = i
			delegated[i] = copy
			continue
		}
		category := messageCategory(message["role"], path)
		fieldPath := path + "." + strconv.Itoa(i)
		payload := message
		if !c.Policy.Allows(c.Mode, category) {
			payload, category = allowedLegacyPayload(c, message, category)
		}
		var sources []legacyJSONSource
		protected := protectLegacyJSON(c, payload, fieldPath, nil, &sources)
		prepared := c.Prepare(category, fieldPath, protected)
		plan.findings = append(plan.findings, prepared.Findings...)
		for _, source := range sources {
			restoreLegacyJSON(prepared.Value, source.segments, source.safe.Value)
			plan.findings = append(plan.findings, source.safe.Findings...)
		}
		safe := filterLegacyCategories(c, prepared.Value, fieldPath, &plan.findings, true)
		if filtered, ok := safe.(map[string]any); ok {
			if raw, ok := message["content"].([]any); ok {
				if parts, ok := filtered["content"].([]any); ok {
					joined, found := c.Policy.FilterJoinedText(c.Mode, messageCategory(message["role"], path), fieldPath+".content", raw, parts, c.MaxChars)
					plan.findings = append(plan.findings, found...)
					kept := make([]any, 0, len(parts))
					for _, part := range parts {
						if object, ok := part.(map[string]any); ok && object["type"] == "omitted" {
							if joined != "" {
								kept = append(kept, map[string]any{"type": "text", "text": joined})
								joined = ""
							}
						} else {
							kept = append(kept, part)
						}
					}
					filtered["content"] = kept
				}
			}
		}
		plan.legacy[i] = safe
	}
	*value, *preview = delegated, ""
	return plan, true
}

type legacyJSONSource struct {
	segments []string
	safe     privacy.Prepared
}

const legacyJSONPlaceholder = "_obs_copilot_json_source"

// A legacy JSON-encoded argument/result must enter the matching category's
// JSON-aware sanitizer. Temporarily hide only that source leaf from the parent
// role pass so global replacements run once, while parent-path drops still win.
func protectLegacyJSON(c privacy.Collector, value any, path string, segments []string, sources *[]legacyJSONSource) any {
	switch value := value.(type) {
	case []any:
		copy := make([]any, len(value))
		for i, item := range value {
			key := strconv.Itoa(i)
			copy[i] = protectLegacyJSON(c, item, path+"."+key, appendPath(segments, key), sources)
		}
		return copy
	case map[string]any:
		copy := make(map[string]any, len(value))
		for key, child := range value {
			category := privacy.Category("")
			if key == "arguments" {
				category = privacy.ToolArguments
			} else if value["role"] == "tool" && key == "content" || (value["type"] == "tool_result" || value["type"] == "tool_call_response") && (key == "response" || key == "result" || key == "output" || key == "content") {
				category = privacy.ToolResults
			}
			childPath, childSegments := path+"."+key, appendPath(segments, key)
			if text, ok := child.(string); ok && category != "" {
				decoded := decodeContent(text)
				if _, stillText := decoded.(string); !stillText {
					safe := c.Prepare(category, childPath, decoded)
					if reflect.DeepEqual(safe.Value, decoded) {
						safe.Value = text
					} else if safe.Value != nil {
						switch safe.Value.(type) {
						case map[string]any, []any:
							body, err := json.Marshal(safe.Value)
							if err != nil {
								safe.Value = nil
							} else {
								safe.Value = string(body)
							}
						}
					}
					*sources = append(*sources, legacyJSONSource{segments: childSegments, safe: safe})
					copy[key] = map[string]any{legacyJSONPlaceholder: true}
					continue
				}
			}
			copy[key] = protectLegacyJSON(c, child, childPath, childSegments, sources)
		}
		return copy
	}
	return value
}

func appendPath(path []string, key string) []string {
	return append(append([]string(nil), path...), key)
}

func restoreLegacyJSON(value any, path []string, safe any) {
	if len(path) == 0 {
		return
	}
	var child any
	switch value := value.(type) {
	case map[string]any:
		child = value[path[0]]
	case []any:
		index, err := strconv.Atoi(path[0])
		if err != nil || index < 0 || index >= len(value) {
			return
		}
		child = value[index]
	}
	if len(path) != 1 {
		restoreLegacyJSON(child, path[1:], safe)
		return
	}
	placeholder, ok := child.(map[string]any)
	if !ok || len(placeholder) != 1 || placeholder[legacyJSONPlaceholder] != true {
		// A rule can censor the placeholder's child path rather than its
		// parent. Never publish internal scaffolding or undo that censorship.
		if ok {
			delete(placeholder, legacyJSONPlaceholder)
		}
		return
	}
	switch value := value.(type) {
	case map[string]any:
		if safe == nil {
			delete(value, path[0])
		} else {
			value[path[0]] = safe
		}
	case []any:
		index, _ := strconv.Atoi(path[0])
		value[index] = safe
	}
}

// A disabled text role must not hide separately enabled, explicitly typed
// tool or attachment content. Only those source subtrees enter this pass.
func allowedLegacyPayload(c privacy.Collector, message map[string]any, roleCategory privacy.Category) (map[string]any, privacy.Category) {
	kept := map[string]any{"role": message["role"]}
	category := roleCategory
	for _, key := range []string{"tool_calls", "function_call"} {
		if value := message[key]; value != nil && c.Policy.Allows(c.Mode, privacy.ToolArguments) {
			kept[key], category = value, privacy.ToolArguments
		}
	}
	if parts, ok := message["content"].([]any); ok {
		selected := make([]any, len(parts))
		found := false
		for i, part := range parts {
			object, _ := part.(map[string]any)
			partCategory := legacyPartCategory(object["type"], roleCategory)
			if partCategory != roleCategory && c.Policy.Allows(c.Mode, partCategory) {
				selected[i], found, category = part, true, partCategory
			}
		}
		if found {
			kept["content"] = selected
		}
	}
	return kept, category
}

func legacyPartCategory(kind any, fallback privacy.Category) privacy.Category {
	switch kind {
	case "tool_call", "tool_use", "toolCall", "tool-call":
		return privacy.ToolArguments
	case "tool_result", "tool_call_response":
		return privacy.ToolResults
	case "image", "image_url", "input_image", "file", "attachment", "audio":
		return privacy.Attachments
	}
	return fallback
}

func messageCategory(role any, path string) privacy.Category {
	switch role {
	case "system", "developer":
		return privacy.SystemInstructions
	case "assistant":
		return privacy.AssistantOutput
	case "tool":
		return privacy.ToolResults
	case "user", "human":
		return privacy.UserInput
	}
	if path == privacy.InputMessages {
		return privacy.UserInput
	}
	return privacy.AssistantOutput
}

// The role-level pass already applied credential and original-path rules.
// Remove disabled nested content categories and apply the shared tool
// argument/result aliases to the safe values, never to restored raw content.
func filterLegacyCategories(c privacy.Collector, value any, path string, findings *[]privacy.Finding, outerRole bool) any {
	switch value := value.(type) {
	case []any:
		kept := make([]any, 0, len(value))
		for i, item := range value {
			if item == nil {
				kept = append(kept, nil)
				continue
			}
			if safe := filterLegacyCategories(c, item, path+"."+strconv.Itoa(i), findings, false); safe != nil {
				kept = append(kept, safe)
			}
		}
		return kept
	case map[string]any:
		if !outerRole && value["role"] != nil && !c.Policy.Allows(c.Mode, messageCategory(value["role"], path)) {
			return nil
		}
		if category := legacyPartCategory(value["type"], ""); category != "" && !c.Policy.Allows(c.Mode, category) {
			return nil
		}
		for key, child := range value {
			if child == nil {
				// The policy already removed dropped map fields. An explicit
				// surviving null remains actual source data, not missing content.
				continue
			}
			fieldPath := path + "." + key
			if key == "tool_calls" || key == "function_call" || key == "arguments" {
				if !c.Policy.Allows(c.Mode, privacy.ToolArguments) {
					delete(value, key)
					continue
				}
			}
			if key == "arguments" {
				alias := model.Turn{ToolCalls: []model.ToolCall{{Arguments: privacy.Prepared{Path: fieldPath, Value: child}}}}
				aliased := c.FilterTurn(&alias)
				*findings = append(*findings, aliased[1]...)
				child = alias.ToolCalls[0].Arguments
			}
			if value["type"] == "tool_result" || value["type"] == "tool_call_response" || value["role"] == "tool" {
				if key == "response" || key == "result" || key == "output" || key == "content" {
					alias := model.Turn{ToolCalls: []model.ToolCall{{Result: privacy.Prepared{Path: fieldPath, Value: child}}}}
					aliased := c.FilterTurn(&alias)
					*findings = append(*findings, aliased[1]...)
					child = alias.ToolCalls[0].Result
				}
			}
			if safe := filterLegacyCategories(c, child, fieldPath, findings, false); safe != nil {
				value[key] = safe
			} else {
				delete(value, key)
			}
		}
		return value
	}
	return value
}
