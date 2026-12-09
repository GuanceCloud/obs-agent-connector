package parse

import (
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/pi/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

const (
	toolArgumentsPath = "gen_ai.tool.call.arguments"
	toolResultsPath   = "gen_ai.tool.call.result"
)

// Prepare filters new bridge data before it enters the queue.
func (s Snapshot) Prepare(cfg config.Config) Snapshot {
	s.PrivacyRevision = ""
	return s.filter(cfg, cfg.Privacy.ApplyBridge)
}

// Filter enforces the current policy on legacy files and snapshots prepared
// under a different policy. A same-policy retry reuses the stored safe values.
func (s Snapshot) Filter(cfg config.Config) Snapshot {
	if strings.HasPrefix(s.PrivacyRevision, "1/") || strings.HasPrefix(s.PrivacyRevision, "2/") {
		return s.filter(cfg, cfg.Privacy.ApplyLegacyQueued)
	}
	return s.filter(cfg, cfg.Privacy.ApplyQueued)
}

type applyContent func(mode string, category privacy.Category, path string, value any, maxChars int) (any, []privacy.Finding)

type snapshotReplay struct {
	prepared       bool
	legacyHistory  bool
	wrappedResults map[string]bool
}

func (r snapshotReplay) resultIsWrapped(callID string) bool {
	wrapped, seen := r.wrappedResults[callID]
	return wrapped || !seen
}

func (s Snapshot) filter(cfg config.Config, apply applyContent) Snapshot {
	revision := fmt.Sprintf("3/%s/%s/%d", cfg.Privacy.Fingerprint(), cfg.CaptureContent, cfg.MaxChars)
	if s.PrivacyRevision == revision {
		return s
	}
	replay := snapshotReplay{
		prepared:       s.PrivacyRevision != "",
		legacyHistory:  strings.HasPrefix(s.PrivacyRevision, "1/"),
		wrappedResults: make(map[string]bool),
	}
	s.PrivacyRevision = revision
	for _, event := range s.Events {
		if event.Type == "tool_end" {
			_, replay.wrappedResults[event.CallID] = event.Result.(map[string]any)
		}
	}
	s.Events = slices.Clone(s.Events)
	for i := range s.Events {
		e := &s.Events[i]
		stored := e.Findings
		e.Findings = nil
		capture := snapshotCapture{cfg: cfg, applyPolicy: apply, findings: &e.Findings}
		switch e.Type {
		case "context":
			e.Messages = slices.Clone(e.Messages)
			for j, message := range e.Messages {
				e.Messages[j] = filterMessage(message, cfg, apply, "input", j, replay)
			}
		case "input":
			e.Message = filterMessage(e.Message, cfg, apply, "input", 0, replay)
		case "assistant":
			e.Message = filterMessage(e.Message, cfg, apply, "output", 0, replay)
		case "tool_start":
			args, _ := e.Args.(map[string]any)
			rawPath, _ := args["path"].(string)
			if e.Name == "read" {
				e.Skill = filterSkill(e.Skill, rawPath, capture)
			} else {
				e.Skill = nil
			}
			e.Args = capture.apply(privacy.ToolArguments, toolArgumentsPath, e.Args)
			if e.Skill != nil && rawPath != "" {
				safeArgs, _ := e.Args.(map[string]any)
				if safeArgs["path"] != rawPath {
					e.Skill.Path = ""
				}
			}
		case "tool_end":
			e.Result = filterToolResult(e.Result, capture)
		}
		// Keep content only in the event slots that own it. Legacy queue
		// files and future bridge updates may contain additional fields.
		if e.Type != "input" && e.Type != "assistant" {
			e.Message = Message{}
		}
		if e.Type != "context" {
			e.Messages = nil
		}
		if e.Type != "tool_start" {
			e.Args, e.Skill = nil, nil
		}
		if e.Type != "tool_end" {
			e.Result = nil
		}
		if replay.prepared {
			e.Findings = cfg.Privacy.RetainFindings(cfg.CaptureContent, append(e.Findings, stored...))
		}
	}
	return s
}

type snapshotCapture struct {
	cfg         config.Config
	applyPolicy applyContent
	findings    *[]privacy.Finding
}

func (c snapshotCapture) apply(category privacy.Category, path string, value any) any {
	if value == nil || value == "" {
		return nil
	}
	value, findings := c.applyPolicy(c.cfg.CaptureContent, category, path, value, c.cfg.MaxChars)
	*c.findings = append(*c.findings, findings...)
	return value
}

func (c snapshotCapture) toolHistory(value any, wrapped bool) any {
	raw, multiple := privacy.ToolResultHistory(value, wrapped)
	filtered := c.apply(privacy.ToolResults, toolResultsPath, raw)
	original := resultText(raw)
	if filtered == nil || !multiple {
		return filtered
	}
	// A credential can span multiple text parts. Compare the joined
	// representation without discarding the field paths used by nested rules.
	joined, findings := c.cfg.Privacy.Apply(c.cfg.CaptureContent, privacy.ToolResults, toolResultsPath, original, math.MaxInt)
	*c.findings = append(*c.findings, findings...)
	if joined != original && joined != resultText(filtered) {
		return nil
	}
	return filtered
}

func filterSkill(skill *SkillIdentity, rawPath string, capture snapshotCapture) *SkillIdentity {
	if skill == nil && filepath.Base(rawPath) == "SKILL.md" {
		skill = &SkillIdentity{Name: filepath.Base(filepath.Dir(rawPath)), Path: rawPath}
	}
	if skill == nil {
		return nil
	}
	safe := *skill
	safe.Name = privacy.Preview(skill.Name, 256)
	if path, ok := capture.apply(privacy.ToolArguments, "gen_ai.skill.path", skill.Path).(string); ok {
		safe.Path = path
	} else {
		safe.Path = ""
	}
	return &safe
}

func filterMessage(m Message, cfg config.Config, apply applyContent, direction string, index int, replay snapshotReplay) (result Message) {
	stored := m.Findings
	m.Findings = nil
	// A joined copy has no per-part paths. Reuse it only under the same
	// revision, which returns before filtering messages.
	m.JoinedText = ""
	capture := snapshotCapture{cfg: cfg, applyPolicy: apply, findings: &m.Findings}
	path := fmt.Sprintf("gen_ai.%s.messages.%d.parts", direction, index)
	if m.TextLength == nil {
		length := messageLength(m)
		m.TextLength = &length
	}
	m.HasText = m.HasText || textContent(m.Content) != ""
	m.HasContent = m.HasContent || m.HasText
	category := privacy.SystemInstructions
	switch m.Role {
	case "user":
		if !m.Synthetic && m.Attribution != "agent" {
			category = privacy.UserInput
		}
	case "developer":
		if m.UserInitiated {
			category = privacy.UserInput
		}
	case "custom":
		if m.Attribution != "user" {
			m.Content, m.ErrorMessage = nil, ""
			return m
		}
		category = privacy.UserInput
	case "assistant":
		category = privacy.AssistantOutput
	case "toolResult", "tool":
		category = privacy.ToolResults
	case "system":
	default:
		m.Content, m.ErrorMessage = nil, ""
		return m
	}
	if replay.prepared {
		defer func() {
			result.Findings = cfg.Privacy.RetainFindings(cfg.CaptureContent, append(result.Findings, stored...))
		}()
	}
	if m.Role == "assistant" {
		m.ErrorMessage, _ = capture.apply(privacy.AssistantOutput, "gen_ai.response.error", m.ErrorMessage).(string)
	} else {
		m.ErrorMessage = ""
	}
	if category == privacy.ToolResults {
		// Version 1 persisted flattened text and discarded the field paths
		// needed to apply nested rules. Omit those historical copies on replay.
		if _, flattened := m.Content.(string); replay.legacyHistory && flattened {
			m.Content = nil
		} else {
			m.Content = capture.toolHistory(m.Content, replay.resultIsWrapped(m.ToolCallID))
		}
		return m
	}
	switch raw := m.Content.(type) {
	case string:
		m.Content = capture.apply(category, path+".0.content", raw)
	case []any:
		parts := make([]any, 0, min(len(raw), 100))
		for i, item := range raw[:min(len(raw), 100)] {
			part, _ := item.(map[string]any)
			switch part["type"] {
			case "text", "thinking":
				kind, _ := part["type"].(string)
				partPath := fmt.Sprintf("%s.%d.content", path, i)
				if safe, ok := capture.apply(category, partPath, part[kind]).(string); ok {
					parts = append(parts, map[string]any{"type": kind, kind: safe})
				} else {
					// Preserve indices for replay under a changed policy.
					parts = append(parts, map[string]any{"type": "omitted"})
				}
			case "toolCall":
				safe := map[string]any{"type": "toolCall"}
				if id, ok := part["id"].(string); ok {
					safe["id"] = id
				}
				if name, ok := part["name"].(string); ok {
					safe["name"] = privacy.Preview(name, cfg.MaxChars)
				}
				if args := capture.apply(privacy.ToolArguments, toolArgumentsPath, part["arguments"]); args != nil {
					safe["arguments"] = args
				}
				parts = append(parts, safe)
			default:
				// Image bytes, opaque metadata and signatures are absent
				// from captured message content in all modes.
				parts = append(parts, map[string]any{"type": "omitted"})
			}
		}
		joined, findings := cfg.Privacy.FilterJoinedText(cfg.CaptureContent, category,
			fmt.Sprintf("gen_ai.%s.messages.%d.content", direction, index), raw[:min(len(raw), 100)], parts, cfg.MaxChars)
		m.JoinedText = joined
		m.Findings = append(m.Findings, findings...)
		m.Content = parts
	default:
		m.Content = nil
	}
	return m
}

func findingsAnnotation(findings []privacy.Finding) func(*model.Span) {
	if len(findings) == 0 {
		return nil
	}
	return func(span *model.Span) {
		privacy.AttachFindings(span, findings)
	}
}

// Pi tool responses may already contain image parts in their structured
// result. Process those independently of text and other tool response data.
func filterToolResult(value any, capture snapshotCapture) any {
	object, wrapped := value.(map[string]any)
	parts, _ := value.([]any)
	partsPath := toolResultsPath
	if wrapped {
		parts, _ = object["content"].([]any)
		partsPath += ".content"
	}
	// The native bridge already limited arrays to the first 100 items.
	type imagePart struct {
		index int
		value map[string]any
	}
	var attachments []imagePart
	var safeParts []any
	for i, raw := range parts {
		part, _ := raw.(map[string]any)
		if part["type"] != "image" {
			continue
		}
		if safeParts == nil {
			safeParts = slices.Clone(parts)
		}
		safeParts[i] = nil
		if i >= 100 {
			continue
		}
		if safe, ok := capture.apply(privacy.Attachments, fmt.Sprintf("%s.%d", partsPath, i), raw).(map[string]any); ok {
			safe["type"] = "image"
			attachments = append(attachments, imagePart{index: i, value: safe})
		}
	}
	if safeParts == nil {
		return capture.apply(privacy.ToolResults, toolResultsPath, value)
	}

	var toolData any = safeParts
	category := privacy.ToolResults
	if !capture.cfg.Privacy.Allows(capture.cfg.CaptureContent, privacy.ToolResults) {
		if len(attachments) == 0 {
			return nil
		}
		// Evaluate container rules even when only the attachment category is
		// enabled. The skeleton contains no disabled tool-result content.
		category = privacy.Attachments
		toolData = make([]any, len(safeParts))
	}
	if wrapped {
		copy := make(map[string]any, len(object))
		if category == privacy.ToolResults {
			for key, item := range object {
				copy[key] = item
			}
		}
		copy["content"] = toolData
		toolData = copy
	}
	filtered := capture.apply(category, toolResultsPath, toolData)
	if len(attachments) == 0 {
		return filtered
	}
	resultParts, array := filtered.([]any)
	result, _ := filtered.(map[string]any)
	if wrapped {
		resultParts, array = result["content"].([]any)
	}
	if !array {
		return filtered
	}
	for _, attachment := range attachments {
		// Restore only an original slot that survived container filtering.
		if attachment.index < len(resultParts) && resultParts[attachment.index] == nil {
			resultParts[attachment.index] = attachment.value
		}
	}
	if !wrapped {
		return resultParts
	}
	result["content"] = resultParts
	return result
}
