package privacy

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

const (
	InputMessages  = "gen_ai.input.messages"
	OutputMessages = "gen_ai.output.messages"
	Arguments      = "gen_ai.tool.call.arguments"
	Result         = "gen_ai.tool.call.result"
	InputText      = InputMessages + ".0.parts.0.content"
	OutputText     = OutputMessages + ".0.parts.0.content"
)

// RawContent tells legacy normalizers to keep content intact until the policy
// has inspected it. It is internal to the collector, not a config value.
const RawContent = -1

type Collector struct {
	Policy   Policy
	Mode     string
	MaxChars int
}

func NewCollector(agent, mode string, maxChars int) Collector {
	policy, _ := LoadPolicy("", agent)
	return Collector{Policy: policy, Mode: mode, MaxChars: maxChars}
}

func (c Collector) Revision() string {
	return fmt.Sprintf("collector-v1/%s/%s/%d", c.Policy.Fingerprint(), c.Mode, c.MaxChars)
}

func (c Collector) value(category Category, path string, value any, findings *findingSet) any {
	return c.valueAt(category, path, "", value, findings)
}

func (c Collector) valueAt(category Category, path, alias string, value any, findings *findingSet) any {
	if !c.Policy.Allows(c.Mode, category) {
		return nil
	}
	if source, ok := value.(Prepared); ok {
		if source.revision != "" && source.revision != c.Revision() {
			return nil
		}
		c.add(findings, c.Policy.RetainFindings(c.Mode, source.Findings))
		if source.Path != "" && source.Path != path {
			alias, path = path, source.Path
		}
		if alias == "" || alias == path {
			return source.Value
		}
		safe, found := c.Policy.applyContent(c.Mode, category, path, source.Value, queueLimit(c.MaxChars),
			contentOptions{alias: alias, aliasOnly: true, filterAttachments: true})
		c.add(findings, found)
		return safe
	}
	safe, found := c.Policy.applyContent(c.Mode, category, path, value, queueLimit(c.MaxChars),
		contentOptions{legacy: true, filterAttachments: true, alias: alias})
	c.add(findings, found)
	return safe
}

func (c Collector) add(findings *findingSet, found []Finding) {
	for _, finding := range found {
		findings.add(finding)
	}
}

func (c Collector) text(category Category, path string, value any, findings *findingSet) string {
	if text, ok := value.(string); ok && text == "" {
		return ""
	}
	text, _ := c.value(category, path, value, findings).(string)
	return text
}

// TurnFindings follows semantic.Builder's span order. It can be persisted with
// a filtered Turn and attached after the exporter assigns final span IDs.
type TurnFindings [][]Finding

func (f TurnFindings) Attach(spans []model.Span) {
	for index, found := range f {
		if index >= len(spans) {
			return
		}
		AttachFindings(&spans[index], found)
	}
}

// FilterTurn filters a normalized turn before its first serialization. Tool
// content is addressed identically in tool spans and structured history.
func (c Collector) FilterTurn(turn *model.Turn) TurnFindings {
	var all TurnFindings
	var root findingSet
	c.messages(&turn.InputMessages, &turn.InputPreview, InputMessages, UserInput, &root)
	c.messages(&turn.OutputMessages, &turn.OutputPreview, OutputMessages, AssistantOutput, &root)
	turn.ObservedContent = turn.ObservedContent || turn.InputLength > 0 || turn.OutputLength > 0
	if !c.Policy.Allows(c.Mode, UserInput) {
		turn.InputLength = 0
	}
	if !c.Policy.Allows(c.Mode, AssistantOutput) {
		turn.OutputLength = 0
	}
	turn.Reason = c.text(AssistantOutput, "reason", reasonSource(turn.Reason, turn.CapturedReason), &root)
	turn.CapturedReason = nil
	c.extra(turn.ExtraAttributes, &root)
	all = append(all, root.items)
	for index := range turn.LLMCalls {
		call := &turn.LLMCalls[index]
		var found findingSet
		c.messages(&call.InputMessages, &call.InputPreview, InputMessages, UserInput, &found)
		c.messages(&call.OutputMessages, &call.OutputPreview, OutputMessages, AssistantOutput, &found)
		call.Reason = c.text(AssistantOutput, "reason", reasonSource(call.Reason, call.CapturedReason), &found)
		call.CapturedReason = nil
		c.extra(call.ExtraAttributes, &found)
		all = append(all, found.items)
	}
	for index := range turn.ToolCalls {
		tool := &turn.ToolCalls[index]
		var found findingSet
		_, preparedArguments := tool.Arguments.(Prepared)
		tool.Arguments = c.value(ToolArguments, Arguments, tool.Arguments, &found)
		tool.Result = c.value(ToolResults, Result, tool.Result, &found)
		tool.Reason = c.text(ToolResults, "reason", reasonSource(tool.Reason, tool.CapturedReason), &found)
		tool.CapturedReason = nil
		if tool.Arguments == nil {
			tool.Command = ""
		} else if tool.Command != "" {
			tool.Command = c.command(tool.Arguments, tool.Command, &found)
		}
		tool.InputPreview = c.preview(ToolArguments, "input_preview", tool.InputPreview, tool.Arguments, &found)
		result := tool.Result
		if result == nil && tool.Reason != "" {
			result = tool.Reason
		}
		tool.OutputPreview = c.preview(ToolResults, "output_preview", tool.OutputPreview, result, &found)
		var skillFound findingSet
		if tool.Skill != nil {
			skill := tool.Skill
			if preparedArguments {
				skill.Path = c.aliasText(ToolArguments, "gen_ai.skill.path", skill.Path, &skillFound)
			} else {
				skill.Path = c.text(ToolArguments, "gen_ai.skill.path", skill.Path, &skillFound)
			}
			skill.Description = c.text(ToolResults, "gen_ai.skill.description", skill.Description, &skillFound)
			skill.InputPreview = c.text(ToolArguments, "gen_ai.skill.input_preview", skill.InputPreview, &skillFound)
			skill.OutputPreview = c.text(ToolResults, "gen_ai.skill.output_preview", skill.OutputPreview, &skillFound)
			skill.Reason = c.text(ToolResults, "reason", skill.Reason, &skillFound)
		}
		c.add(&found, skillFound.items)
		all = append(all, found.items)
		if tool.Skill != nil && strings.TrimSpace(tool.Skill.Name) != "" {
			all = append(all, skillFound.items)
		}
	}
	for index := range turn.AssistantOutputs {
		output := &turn.AssistantOutputs[index]
		var found findingSet
		c.messages(&output.OutputMessages, &output.OutputPreview, OutputMessages, AssistantOutput, &found)
		output.Reason = c.text(AssistantOutput, "reason", output.Reason, &found)
		all = append(all, found.items)
	}
	return all
}

func (c Collector) extra(attrs map[string]any, found *findingSet) {
	if value, ok := attrs["grok.stop_reason"]; ok {
		attrs["grok.stop_reason"] = c.value(AssistantOutput, "grok.stop_reason", value, found)
	}
}

func (c Collector) command(arguments any, original string, found *findingSet) string {
	if text, ok := arguments.(string); ok {
		if decoded := jsonArgument(text); decoded != nil {
			arguments = decoded
		} else if text != original {
			return ""
		}
	}
	if object, ok := arguments.(map[string]any); ok {
		for _, key := range []string{"command", "cmd", "script"} {
			if command, exists := object[key]; exists {
				return c.aliasText(ToolArguments, "tool_command", command, found)
			}
		}
		return ""
	}
	return ""
}

func (c Collector) preview(category Category, path, original string, safe any, findings *findingSet) string {
	if original == "" || safe == nil {
		return ""
	}
	return c.aliasText(category, path, FormatPreview(safe, c.MaxChars), findings)
}

// A derived copy inherits the transformation from its source. Only rules
// selecting the copy's path are eligible for additional edits.
func (c Collector) aliasText(category Category, path string, value any, found *findingSet) string {
	alias := c
	alias.Policy.rules = []rule{}
	for _, item := range c.Policy.rules {
		if item.configured && len(item.path) > 0 && item.matches("", strings.Split(path, ".")) {
			alias.Policy.rules = append(alias.Policy.rules, item)
		}
	}
	if value == "" {
		return ""
	}
	safe, findings := alias.Policy.ApplyObserved(c.Mode, category, path, value, c.MaxChars)
	c.add(found, findings)
	text, _ := safe.(string)
	return text
}

func (c Collector) messages(value *any, preview *string, path string, fallback Category, found *findingSet) {
	if *value == nil {
		*preview = c.text(fallback, previewPath(path), *preview, found)
		return
	}
	messages, ok := (*value).([]any)
	if !ok {
		*value = c.value(fallback, path, *value, found)
		*preview = c.preview(fallback, previewPath(path), *preview, *value, found)
		return
	}
	// If the adapter emitted a plain preview, keep its plain-text format.
	originalPreview := *preview
	visible := withoutReasoning(messages)
	visibleParts := firstParts(visible)
	previewUsesMessages := originalPreview == FormatPreview(messages, 0)
	previewUsesParts := !previewUsesMessages && originalPreview == FormatPreview(visibleParts, 0)
	plain := !previewUsesMessages && !previewUsesParts
	reasoningBudget := queueLimit(c.MaxChars)
	var filtered []any
	var safeText []string
	for index, item := range messages {
		message, ok := item.(map[string]any)
		if !ok {
			continue
		}
		category := fallback
		switch message["role"] {
		case "assistant":
			category = AssistantOutput
		case "user", "human":
			category = UserInput
		case "system", "developer":
			category = SystemInstructions
		case "tool":
			category = ToolResults
		}
		parts, _ := message["parts"].([]any)
		var kept []any
		for partIndex, item := range parts {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			partCategory, key := category, "content"
			partPath := path + "." + strconv.Itoa(index) + ".parts." + strconv.Itoa(partIndex) + "."
			canonical := partPath
			switch part["type"] {
			case "tool_call", "tool_use":
				partCategory, key, canonical = ToolArguments, "arguments", Arguments
			case "tool_result", "tool_call_response":
				partCategory, canonical = ToolResults, Result
				for _, candidate := range []string{"response", "result", "output"} {
					if _, exists := part[candidate]; exists {
						key = candidate
						break
					}
				}
			case "image", "image_url", "input_image", "attachment", "file", "audio":
				partCategory = Attachments
			}
			if canonical == partPath {
				canonical += key
			}
			raw := part[key]
			safe := c.valueAt(partCategory, canonical, partPath+key, raw, found)
			if safe == nil {
				if raw == nil && canonical != partPath+key && c.Policy.Allows(c.Mode, partCategory) {
					kept = append(kept, part)
				}
				continue
			}
			if part["type"] == "reasoning" {
				if text, ok := safe.(string); ok {
					if reasoningBudget <= 0 {
						continue
					}
					safe = clip(text, reasoningBudget)
					reasoningBudget -= utf8.RuneCountInString(safe.(string))
				}
			}
			copyPart := copyFields(part)
			copyPart[key] = safe
			kept = append(kept, copyPart)
		}
		joinedPath := path + "." + strconv.Itoa(index) + ".content"
		joined, findings := c.Policy.FilterJoinedText(c.Mode, category, joinedPath, parts, kept, c.MaxChars)
		c.add(found, findings)
		kept = keepMessageParts(kept, joined)
		safeText = append(safeText, messageTextParts(kept)...)
		if len(kept) != 0 {
			copyMessage := copyFields(message)
			copyMessage["parts"] = kept
			filtered = append(filtered, copyMessage)
		}
	}
	*value = nil
	*preview = ""
	if len(filtered) != 0 {
		*value = filtered
		derived := any(filtered)
		if plain {
			derived = strings.Join(safeText, "\n")
		} else if previewUsesParts {
			derived = firstParts(withoutReasoning(filtered))
		}

		if c.Policy.Allows(c.Mode, fallback) {
			*preview = c.preview(fallback, previewPath(path), originalPreview, derived, found)
		} else if !plain && originalPreview != "" {
			*preview = FormatPreview(derived, c.MaxChars)
		}
	}
}

func keepMessageParts(parts []any, joined string) []any {
	kept := parts[:0]
	for _, value := range parts {
		if part, ok := value.(map[string]any); ok && part["type"] == "omitted" {
			if joined != "" {
				kept = append(kept, map[string]any{"type": "text", "content": joined})
				joined = ""
			}
			continue
		}
		kept = append(kept, value)
	}
	return kept
}

func withoutReasoning(messages []any) []any {
	var visible []any
	for _, value := range messages {
		message, ok := value.(map[string]any)
		if !ok {
			continue
		}
		parts, _ := message["parts"].([]any)
		var kept []any
		for _, value := range parts {
			if part, ok := value.(map[string]any); ok && part["type"] != "reasoning" {
				kept = append(kept, part)
			}
		}
		if len(kept) > 0 {
			copyMessage := copyFields(message)
			copyMessage["parts"] = kept
			visible = append(visible, copyMessage)
		}
	}
	return visible
}

func firstParts(messages []any) any {
	if len(messages) == 1 {
		if message, ok := messages[0].(map[string]any); ok {
			return message["parts"]
		}
	}
	return nil
}

func previewPath(path string) string {
	if path == InputMessages {
		return "input_preview"
	}
	return "output_preview"
}

func copyFields(fields map[string]any) map[string]any {
	out := make(map[string]any, len(fields))
	for key, value := range fields {
		out[key] = value
	}
	return out
}

// CaptureValue, CaptureText, and CapturePreview let existing normalizers
// assemble their wire shape before applying the policy at the collector.
func CaptureValue(value any, maxChars int) any {
	if maxChars == RawContent {
		return value
	}
	return Sanitize(value, maxChars)
}

func CaptureText(value any, maxChars int) string {
	if maxChars != RawContent {
		return Text(value, maxChars)
	}
	if text, ok := value.(string); ok {
		return text
	}
	body, _ := json.Marshal(value)
	return string(body)
}

func CapturePreview(value any, maxChars int) string {
	value = SourceValue(value)
	if value == nil {
		return ""
	}
	if maxChars == RawContent {
		return FormatPreview(value, 0)
	}
	return Preview(value, maxChars)
}

func reasonSource(text string, captured any) any {
	if captured != nil {
		return captured
	}
	return text
}

// MessageSource replaces the sole text leaf of a simple message with the
// prepared value which supplied it, retaining provenance until export.
func MessageSource(message any, source any) any {
	prepared, ok := source.(Prepared)
	if !ok {
		return message
	}
	messages, ok := message.([]any)
	if !ok || len(messages) != 1 {
		return message
	}
	item, ok := messages[0].(map[string]any)
	if !ok {
		return message
	}
	parts, ok := item["parts"].([]any)
	if !ok || len(parts) != 1 {
		return message
	}
	part, ok := parts[0].(map[string]any)
	if !ok || part["type"] != "text" {
		return message
	}
	item, part = copyFields(item), copyFields(part)
	part["content"] = prepared
	item["parts"] = []any{part}
	return []any{item}
}

func SourceObserved(value any) bool {
	if source, ok := value.(Prepared); ok {
		return source.Observed
	}
	return value != nil && value != ""
}

func LimitText(text string, maxChars int) string {
	return clip(text, maxChars)
}
