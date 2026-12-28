package parse

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	claudeconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/util"
)

const (
	inputContentPath  = "gen_ai.input.messages.0.parts.0.content"
	outputContentPath = "gen_ai.output.messages.0.parts.0.content"
	toolArgumentsPath = "gen_ai.tool.call.arguments"
	toolResultsPath   = "gen_ai.tool.call.result"
)

func normalizeTool(payload HookPayload, cfg claudeconfig.Config, toolUse map[string]any, result toolResult, hasResult bool, injected, llmCallID string, start int64, turnNumber int) model.ToolCall {
	toolID := stringValue(toolUse["id"])
	resultStatus, errorType := "completed", ""
	if !hasResult {
		resultStatus = "unset"
	} else if result.IsError {
		resultStatus, errorType = "error", "_OTHER"
	}
	toolEnd := result.Timestamp
	if result.DurationSeconds >= 0 && hasResult {
		toolEnd = start + int64(result.DurationSeconds*float64(time.Second))
	}

	rawArguments := toolUse["input"]
	arguments, argumentFindings := captureToolValue(cfg, privacy.ToolArguments, toolArgumentsPath, rawArguments)
	resultValue, resultFindings := captureToolValue(cfg, privacy.ToolResults, toolResultsPath, result.Content)
	inputPreview := privacy.FormatPreview(arguments, cfg.MaxChars)
	outputPreview := privacy.FormatPreview(resultValue, cfg.MaxChars)
	tool := model.ToolCall{
		CallID:            toolID,
		TriggeringLLMCall: llmCallID,
		Name:              firstNonEmpty(stringValue(toolUse["name"]), "unknown"),
		StartUnixNano:     start,
		EndUnixNano:       maxInt64(start+1, toolEnd),
		Arguments:         arguments,
		Result:            resultValue,
		ResultStatus:      resultStatus,
		Status:            ternary(errorType != "", "error", "ok"),
		ErrorType:         errorType,
		InputPreview:      inputPreview,
		OutputPreview:     outputPreview,
		ExtraAttributes:   map[string]any{"timing.source": ternary(result.DurationSeconds > 0, "reported_duration", "transcript")},
	}
	if result.IsError {
		tool.Reason = captureText(resultValue, cfg.MaxChars)
	}
	field, command := commandArgument(arguments)
	if parts, ok := command.([]any); ok {
		_, original := commandArgument(rawArguments)
		rawParts, _ := original.([]any)
		originalText := strings.Join(commandParts(rawParts), " ")
		filteredText := strings.Join(commandParts(parts), " ")
		joined, findings := cfg.Privacy.Apply(cfg.CaptureContent, privacy.ToolArguments, toolArgumentsPath+"."+field, originalText, cfg.MaxChars)
		argumentFindings = append(argumentFindings, findings...)
		// Joining tokens can expose credentials that span multiple tokens.
		// Omit the preview if token-level and whole-command edits disagree.
		switch {
		case originalText == filteredText:
			command = joined
		case util.ToText(joined) == originalText || util.ToText(joined) == filteredText:
			command = filteredText
		default:
			command = nil
		}
	}
	tool.Command = privacy.FormatPreview(command, cfg.MaxChars)
	findings := append(argumentFindings, resultFindings...)
	if injected != "" && cfg.Privacy.Allows(cfg.CaptureContent, privacy.ToolResults) {
		const path = "claude.injected_context.value"
		value, contextFindings := cfg.Privacy.Apply(cfg.CaptureContent, privacy.SystemInstructions, path, injected, cfg.MaxChars)
		if value != nil {
			tool.ExtraAttributes[path] = value
		}
		findings = append(findings, contextFindings...)
	}
	tool.Skill = skillUse(toolUse, arguments, resultStatus, inputPreview, outputPreview, payload.SessionID, turnNumber)
	tool.AnnotateSpan = findingsAnnotation(findings)
	return tool
}

func captureToolValue(cfg claudeconfig.Config, category privacy.Category, path string, value any) (any, []privacy.Finding) {
	if !cfg.Privacy.Allows(cfg.CaptureContent, category) {
		return nil, nil
	}
	if !cfg.Privacy.Allows(cfg.CaptureContent, privacy.Attachments) {
		value = omitAttachmentBlocks(value)
	}
	return cfg.Privacy.WithToolAttachments(category, isAttachmentBlock).Apply(cfg.CaptureContent, category, path, value, cfg.MaxChars)
}

func isAttachmentBlock(block map[string]any) bool {
	switch stringValue(block["type"]) {
	case "image", "image_url", "document", "audio", "video", "file":
		return true
	}
	return false
}

// Claude can embed typed attachment blocks inside a tool result.
func omitAttachmentBlocks(value any) any {
	switch content := value.(type) {
	case []any:
		filtered := make([]any, len(content))
		for i, item := range content {
			filtered[i] = omitAttachmentBlocks(item)
		}
		return filtered
	case map[string]any:
		if isAttachmentBlock(content) {
			return nil
		}
		filtered := make(map[string]any, len(content))
		for key, item := range content {
			filtered[key] = omitAttachmentBlocks(item)
		}
		return filtered
	default:
		return value
	}
}

func commandArgument(value any) (string, any) {
	input, _ := value.(map[string]any)
	if command := input["cmd"]; command != nil {
		return "cmd", command
	}
	return "command", input["command"]
}

func commandParts(parts []any) []string {
	text := make([]string, len(parts))
	for i, part := range parts {
		text[i] = util.ToText(part)
	}
	return text
}

func captureText(value any, maxChars int) string {
	text := util.ToText(value)
	if maxChars > 0 {
		runes := []rune(text)
		if len(runes) > maxChars {
			return string(runes[:maxChars])
		}
	}
	return text
}

func textMessages(role string, value any, toolParts []any) any {
	parts := make([]any, 0, len(toolParts)+1)
	if text := util.ToText(value); strings.TrimSpace(text) != "" {
		parts = append(parts, map[string]any{"type": "text", "content": text})
	}
	parts = append(parts, toolParts...)
	if len(parts) == 0 {
		return nil
	}
	return []any{map[string]any{"role": role, "parts": parts}}
}

func resultMessage(toolID string, result any) map[string]any {
	part := map[string]any{"type": "tool_call_response", "response": result}
	if toolID != "" {
		part["id"] = toolID
	}
	return map[string]any{"role": "tool", "parts": []any{part}}
}

func skillUse(tool map[string]any, arguments any, resultStatus, inputPreview, outputPreview, sessionID string, turnNumber int) *model.SkillUse {
	if stringValue(tool["name"]) != "Skill" {
		return nil
	}
	rawInput, _ := tool["input"].(map[string]any)
	rawName := stringValue(rawInput["skill"])
	if rawName == "" {
		return nil
	}
	callID := firstNonEmpty(stringValue(tool["id"]), fmt.Sprintf("%s:%d:%s", sessionID, turnNumber, rawName))
	sum := sha256.Sum256([]byte(callID + "\x00" + rawName))
	input, _ := arguments.(map[string]any)
	return &model.SkillUse{
		Name:          firstNonEmpty(stringValue(input["skill"]), "unknown"),
		CallID:        "skillu_" + hex.EncodeToString(sum[:8]),
		SourceType:    "product_tool",
		InputPreview:  inputPreview,
		OutputPreview: outputPreview,
		Status:        ternary(resultStatus == "unset", "completed", resultStatus),
	}
}

func findingsAnnotation(findings []privacy.Finding) func(*model.Span) {
	if len(findings) == 0 {
		return nil
	}
	return func(span *model.Span) {
		privacy.AttachFindings(span, findings)
	}
}
