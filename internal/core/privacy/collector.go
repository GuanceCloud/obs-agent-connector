package privacy

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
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

// NewHookCollector records invalid policy diagnostics before processing events.
func NewHookCollector(agent, mode string, maxChars int, logPath string) Collector {
	c := NewCollector(agent, mode, maxChars)
	c.Policy.LogDiagnostic(logPath)
	return c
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
	// Exporters can filter value copies of one normalized turn concurrently.
	// Allocate the fields this pass modifies instead of mutating shared slices.
	turn.LLMCalls = slices.Clone(turn.LLMCalls)
	turn.ToolCalls = slices.Clone(turn.ToolCalls)
	turn.AssistantOutputs = slices.Clone(turn.AssistantOutputs)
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
	turn.ExtraAttributes = c.extra(turn.ExtraAttributes, &root)
	all = append(all, root.items)
	for index := range turn.LLMCalls {
		call := &turn.LLMCalls[index]
		var found findingSet
		c.messages(&call.InputMessages, &call.InputPreview, InputMessages, UserInput, &found)
		c.messages(&call.OutputMessages, &call.OutputPreview, OutputMessages, AssistantOutput, &found)
		call.Reason = c.text(AssistantOutput, "reason", reasonSource(call.Reason, call.CapturedReason), &found)
		call.CapturedReason = nil
		call.ExtraAttributes = c.extra(call.ExtraAttributes, &found)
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
			skill := *tool.Skill
			if preparedArguments {
				skill.Path = c.aliasText(ToolArguments, "gen_ai.skill.path", skill.Path, &skillFound)
			} else {
				skill.Path = c.text(ToolArguments, "gen_ai.skill.path", skill.Path, &skillFound)
			}
			skill.Description = c.text(ToolResults, "gen_ai.skill.description", skill.Description, &skillFound)
			skill.InputPreview = c.text(ToolArguments, "gen_ai.skill.input_preview", skill.InputPreview, &skillFound)
			skill.OutputPreview = c.text(ToolResults, "gen_ai.skill.output_preview", skill.OutputPreview, &skillFound)
			skill.Reason = c.text(ToolResults, "reason", skill.Reason, &skillFound)
			tool.Skill = &skill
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

func (c Collector) extra(attrs map[string]any, found *findingSet) map[string]any {
	if value, ok := attrs["grok.stop_reason"]; ok {
		attrs = maps.Clone(attrs)
		attrs["grok.stop_reason"] = c.value(AssistantOutput, "grok.stop_reason", value, found)
	}
	return attrs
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
		for _, key := range []string{"command", "cmd", "script", "CommandLine"} {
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
func (c Collector) aliasRules(path string) []rule {
	segments := strings.Split(path, ".")
	rules := []rule{}
	for _, item := range c.Policy.rules {
		if item.configured && len(item.path) > 0 && item.matches("", segments) {
			rules = append(rules, item)
		}
	}
	return rules
}

func (c Collector) aliasText(category Category, path string, value any, found *findingSet) string {
	alias := c
	alias.Policy.rules = c.aliasRules(path)
	if value == "" {
		return ""
	}
	safe, findings := alias.Policy.ApplyObserved(c.Mode, category, path, value, c.MaxChars)
	c.add(found, findings)
	text, _ := safe.(string)
	return text
}

// PreviewSource identifies an already filtered part of a structured preview.
// Value must have the same JSON representation and order as in the rendered
// value. Use a JSON-encoded json.RawMessage for a scalar string inside JSON.
type PreviewSource struct {
	Category Category
	Value    any
}

// FilterStructuredPreview applies only configured preview-field rules to an
// already filtered value. Source categories retain independent risk attribution
// when the enclosing user or assistant text category is disabled.
func (c Collector) FilterStructuredPreview(path string, value any, sources []PreviewSource) (string, []Finding) {
	allowed := make([]PreviewSource, 0, len(sources))
	for _, source := range sources {
		if c.Policy.Allows(c.Mode, source.Category) {
			allowed = append(allowed, source)
		}
	}
	if len(allowed) == 0 {
		return "", nil
	}
	var found findingSet
	text := c.structuredPreview(path, value, allowed, &found)
	return text, found.items
}

// Structured previews can retain tool parts when their text category is off.
// Keep the origin of each visible part separate from the rendered field.
func (c Collector) structuredPreview(path string, value any, sources []PreviewSource, found *findingSet) string {
	text := FormatPreview(value, c.MaxChars)
	if text == "" {
		return ""
	}
	rules := c.aliasRules(path)
	if len(rules) == 0 {
		return text
	}
	// Locate each part in the unclipped representation. The last visible part
	// may be cut short. Never use the role of the enclosing span for history.
	full := FormatPreview(value, 0)
	type span struct {
		start, end int
		category   Category
	}
	var spans []span
	offset := 0
	for _, source := range sources {
		part := FormatPreview(source.Value, 0)
		index := strings.Index(full[offset:], part)
		if index < 0 {
			return ""
		}
		start := offset + index
		offset = start + len(part)
		if start >= len(text) {
			break
		}
		spans = append(spans, span{start, min(offset, len(text)), source.Category})
	}
	var whole *rule
	var edits []textEdit
	drop := false
	for i, r := range rules {
		matches := [][]int{{0, len(text)}}
		if r.pattern != nil {
			matches = r.pattern.FindAllStringSubmatchIndex(text, -1)
		}
		var selected [][]int
		j := 0
		for _, match := range matches {
			for j < len(spans) && spans[j].end <= match[0] {
				j++
			}
			eligible := r.category == ""
			for k := j; k < len(spans) && spans[k].start < match[1]; k++ {
				source := spans[k]
				if !r.appliesTo(source.category) {
					continue
				}
				if r.category != "" && r.pattern != nil && (match[0] < source.start || match[1] > source.end) {
					continue
				}
				eligible = true
				if r.riskType != "" {
					found.add(Finding{RuleID: r.id, RiskType: r.riskType, Category: source.category, FieldPath: path})
				}
			}
			if eligible {
				selected = append(selected, match)
			}
		}
		if len(selected) == 0 {
			continue
		}
		if r.pattern == nil {
			if whole == nil {
				whole = &rules[i]
			}
		} else if r.action == "drop" {
			drop = true
		} else {
			edits = addEdits(text, edits, selected, r)
		}
	}
	if whole != nil {
		switch whole.action {
		case "drop":
			return ""
		case "keep":
			return text
		default:
			return clip(whole.wholeReplacement(), c.MaxChars)
		}
	}
	if drop {
		return ""
	}
	return clip(applyEdits(text, edits), c.MaxChars)
}

func messageField(part map[string]any, category Category) (Category, string, string) {
	switch part["type"] {
	case "tool_call", "tool_use":
		return ToolArguments, "arguments", Arguments
	case "tool_result", "tool_call_response":
		for _, key := range []string{"response", "result", "output"} {
			if _, exists := part[key]; exists {
				return ToolResults, key, Result
			}
		}
		return ToolResults, "content", Result
	case "image", "image_url", "input_image", "attachment", "file", "audio":
		category = Attachments
	}
	return category, "content", ""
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
	var sources []PreviewSource
	trackSources := originalPreview != "" && !plain && !c.Policy.Allows(c.Mode, fallback)
	for _, r := range c.aliasRules(previewPath(path)) {
		if originalPreview != "" && r.category != "" {
			trackSources = true
		}
	}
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
			// Attachment parts in a tool result require both categories.
			// A part-specific category must not reopen a disabled result.
			if !c.Policy.Allows(c.Mode, ToolResults) {
				continue
			}
		}
		parts, _ := message["parts"].([]any)
		var kept []any
		for partIndex, item := range parts {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			partCategory, key, canonical := messageField(part, category)
			partPath := path + "." + strconv.Itoa(index) + ".parts." + strconv.Itoa(partIndex) + "." + key
			if canonical == "" {
				canonical = partPath
			}
			raw := part[key]
			safe := c.valueAt(partCategory, canonical, partPath, raw, found)
			if safe == nil {
				if raw == nil && canonical != partPath && c.Policy.Allows(c.Mode, partCategory) {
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
		if trackSources {
			for _, item := range kept {
				part := item.(map[string]any)
				if previewUsesParts && part["type"] == "reasoning" {
					continue
				}
				if plain {
					if part["type"] == "text" {
						sources = append(sources, PreviewSource{category, part["content"]})
					}
					continue
				}
				source, _, _ := messageField(part, category)
				sources = append(sources, PreviewSource{source, part})
			}
		}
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

		if trackSources {
			*preview = c.structuredPreview(previewPath(path), derived, sources, found)
			return
		}
		*preview = c.preview(fallback, previewPath(path), originalPreview, derived, found)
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

func SourceObserved(value any) bool {
	if source, ok := value.(Prepared); ok {
		return source.Observed
	}
	return value != nil && value != ""
}

func LimitText(text string, maxChars int) string {
	return clip(text, maxChars)
}
