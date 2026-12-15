package antigravity

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

const maxToolsPerPlanner = 256

type toolRecord struct {
	pre      journalEvent
	post     journalEvent
	id       string
	name     string
	conflict bool
}

func toolRecords(window turnWindow, events []journalEvent) map[int]toolRecord {
	records := make(map[int]toolRecord)
	for _, e := range events {
		if (e.Event != preToolUse && e.Event != postToolUse) || !window.containsIndex(e.Step) {
			continue
		}
		record := records[e.Step]
		record.conflict = record.conflict || e.ToolConflict ||
			(record.id != "" && e.ToolID != "" && record.id != e.ToolID) ||
			(record.name != "" && e.ToolName != "" && record.name != e.ToolName)
		record.id = firstText(record.id, e.ToolID)
		record.name = firstText(record.name, e.ToolName)
		if e.Event == preToolUse && record.pre.At == 0 {
			record.pre = e
		}
		if e.Event == postToolUse {
			record.post = e
		}
		records[e.Step] = record
	}
	return records
}

type toolSlot struct {
	step   transcriptStep
	record toolRecord
	nextAt int64
}

func normalizeTools(planner transcriptStep, call model.LLMCall, steps []transcriptStep, records map[int]toolRecord, collector privacy.Collector) ([]model.ToolCall, []any) {
	if len(planner.Tools) == 0 || len(planner.Tools) > maxToolsPerPlanner {
		return nil, nil
	}
	var slots []toolSlot
	nextAt := int64(0)
	for i := len(steps) - 1; i >= 0; i-- {
		step := steps[i]
		if step.Type == "GENERIC" {
			if len(slots) == maxToolsPerPlanner {
				return nil, nil
			}
			slots = append(slots, toolSlot{step: step, record: records[step.Index], nextAt: nextAt})
		}
		if step.At > 0 {
			nextAt = step.At
		}
	}
	slices.Reverse(slots)
	positional := cleanToolOrder(planner.Tools, slots)
	parts := make([]any, len(planner.Tools))
	usedIDs := make(map[string]bool)
	var calls []model.ToolCall
	for i, slot := range slots {
		if slot.record.conflict {
			continue
		}
		ordinal := i
		if !positional {
			ordinal = matchingToolOrdinal(planner.Tools, slot.record)
		}
		if ordinal < 0 || parts[ordinal] != nil {
			continue
		}
		spec := planner.Tools[ordinal]
		id := firstText(slot.record.id, safeIdentity(spec.ID))
		if id == "" && positional && spec.ID == "" {
			id = strconv.Itoa(planner.Index) + ":" + strconv.Itoa(ordinal)
		}
		name := safeIdentity(spec.Name)
		if id == "" || name == "" || usedIDs[id] {
			continue
		}
		usedIDs[id] = true
		tool := normalizeTool(call, spec, id, name, slot, collector)
		calls = append(calls, tool)
		parts[ordinal] = toolCallPart(name, id, tool.Arguments)
	}
	// Preserve planner order even if executions were reordered or never observed.
	// Unmatched requests have no inferred ID, execution span or response.
	for i, spec := range planner.Tools {
		if parts[i] != nil {
			continue
		}
		if name := safeIdentity(spec.Name); name != "" {
			parts[i] = toolCallPart(name, safeIdentity(spec.ID), spec.plannedArguments())
		}
	}
	return calls, slices.DeleteFunc(parts, func(part any) bool { return part == nil })
}

func (spec toolSpec) plannedArguments() any {
	if args := argumentObject(spec.Args); args != nil {
		return args
	}
	return nil
}

func toolCallPart(name, id string, arguments any) map[string]any {
	part := map[string]any{"type": "tool_call", "name": name}
	if id != "" {
		part["id"] = id
	}
	if arguments != nil {
		part["arguments"] = arguments
	}
	return part
}

func toolResultMessages(calls []model.ToolCall) any {
	var messages []any
	for _, tool := range calls {
		if tool.Result == nil || tool.Result == "" {
			continue
		}
		part := map[string]any{"type": "tool_call_response", "id": tool.CallID, "response": tool.Result}
		messages = append(messages, map[string]any{"role": "tool", "name": tool.Name, "parts": []any{part}})
	}
	if len(messages) == 0 {
		return nil
	}
	return messages
}

func cleanToolOrder(planned []toolSpec, slots []toolSlot) bool {
	if len(planned) != len(slots) {
		return false
	}
	ids := make(map[string]bool)
	for i, slot := range slots {
		record := slot.record
		if record.conflict || (record.name != "" && planned[i].Name != record.name) ||
			(record.id != "" && planned[i].ID != "" && planned[i].ID != record.id) ||
			(record.id != "" && ids[record.id]) {
			return false
		}
		ids[record.id] = true
	}
	return true
}

func matchingToolOrdinal(planned []toolSpec, record toolRecord) int {
	if record.id == "" {
		return -1
	}
	match := -1
	for i, spec := range planned {
		if spec.ID != "" && spec.ID == record.id && (record.name == "" || spec.Name == record.name) {
			return i
		}
		if record.name != "" && spec.ID == "" && spec.Name == record.name {
			if match >= 0 {
				match = -2
			} else if match != -2 {
				match = i
			}
		}
	}
	return match
}

func normalizeTool(call model.LLMCall, spec toolSpec, id, name string, slot toolSlot, collector privacy.Collector) model.ToolCall {
	record, result := slot.record, slot.step
	before := collector.OpenJournal(record.pre.Content, nil, journalFields)
	after := collector.OpenJournal(record.post.Content, nil, journalFields)
	arguments := spec.plannedArguments()
	skillName, skillPath, pathFromTranscript := skillEvidence(name, argumentObject(arguments))
	for _, event := range []struct {
		record  journalEvent
		content privacy.JournalContent
	}{{record.post, after}, {record.pre, before}} {
		if source := event.content.Source(nil, "args"); privacy.SourceValue(source) != nil {
			arguments = source
			break
		}
	}
	// The finished hook describes the executed arguments when available.
	// Journal skill identity was checked on the full path before clipping.
	chosen := record.post
	if !chosen.SkillPathObserved && !pathFromTranscript {
		chosen = record.pre
	}
	if chosen.SkillPathObserved {
		skillName, skillPath = chosen.SkillName, ""
		if label, location, _ := skillEvidence(name, argumentObject(privacy.SourceValue(arguments))); label == skillName {
			skillPath = location
		}
	}
	start := firstTime(record.pre.At, result.At, call.EndUnixNano)
	start = max(start, call.EndUnixNano)
	end := firstTime(record.post.At, slot.nextAt)
	if end <= start {
		end = start + minimumWindow
	}
	tool := model.ToolCall{
		CallID: id, Name: name, TriggeringLLMCall: call.CallID,
		StartUnixNano: start, EndUnixNano: end, Arguments: arguments, Result: result.Content,
		ResultStatus: "success",
	}
	var commandError string
	if name == "run_command" {
		tool.Command, _ = argumentObject(privacy.SourceValue(arguments))["CommandLine"].(string)
		if result.Status == "DONE" {
			if code, ok := commandExitCode(result); ok && code != 0 {
				commandError = fmt.Sprintf("Command exited with code %d", code)
			}
		}
	}
	if result.failed() || result.cancelled() || record.post.HasError || commandError != "" {
		reason, source := after.TextSource(nil, "tool_error")
		tool.ErrorType, tool.ResultStatus = "tool_error", "error"
		if result.cancelled() {
			tool.ErrorType = "cancelled"
		}
		tool.Reason = firstText(reason, result.Error, commandError, "The tool execution failed")
		if reason != "" {
			tool.CapturedReason = source
		}
	} else if result.Status == "RUNNING" {
		// The planner resumed after the tool returned work to the background.
		tool.ResultStatus = "running"
	}
	if skillName != "" {
		tool.Skill = &model.SkillUse{
			Name: skillName, Path: skillPath, CallID: id, Status: tool.ResultStatus, ErrorType: tool.ErrorType,
		}
	}
	if source := privacy.SourceValue(arguments); source != nil {
		tool.InputPreview = privacy.CapturePreview(source, privacy.RawContent)
	}
	if result.Content != nil {
		tool.OutputPreview = privacy.CapturePreview(result.Content, privacy.RawContent)
	} else {
		tool.OutputPreview = tool.Reason
	}
	return tool
}

const (
	commandResultTimestamp = `[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)?(?:Z|[+-][0-9]{2}:[0-9]{2})`
	commandTimestampPair   = `Created At: ` + commandResultTimestamp + `\r?\nCompleted At: ` + commandResultTimestamp + `\r?\n`
	commandTruncatedBanner = `The tool's output was truncated due to being too long\.[^\r\n]*\r?\n\r?\nHere is a preview with the middle of the output truncated:\r?\n`
)

// agy puts this metadata before the blank line and rendered shell output.
var commandExitHeader = regexp.MustCompile(`^(?:` + commandTimestampPair + `)+` +
	`(?:` + commandTruncatedBanner + `(?:` + commandTimestampPair + `)*)?` +
	`Command exited with code (-?[0-9]+)\.(?:\r?\n|$)`)

func commandExitCode(result transcriptStep) (int, bool) {
	if result.ExitCode != nil {
		return *result.ExitCode, true
	}
	content, _ := result.Content.(string)
	match := commandExitHeader.FindStringSubmatch(content)
	if match == nil {
		return 0, false
	}
	code, err := strconv.Atoi(match[1])
	return code, err == nil
}

func firstTime(times ...int64) int64 {
	for _, value := range times {
		if value > 0 {
			return value
		}
	}
	return 0
}

func argumentObject(value any) map[string]any {
	if object, ok := value.(map[string]any); ok {
		return object
	}
	if text, ok := value.(string); ok {
		var object map[string]any
		if json.Unmarshal([]byte(text), &object) == nil {
			return object
		}
	}
	return nil
}

var skillLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func skillEvidence(name string, args map[string]any) (label, location string, observed bool) {
	if name != "read_file" {
		return "", "", false
	}
	value, upper := args["Path"]
	lowerValue, lower := args["path"]
	if !upper {
		value = lowerValue
	}
	if !upper && !lower {
		return "", "", false
	}
	target, ok := value.(string)
	alternative, _ := lowerValue.(string)
	if !ok || (upper && lower && target != alternative) || target != strings.TrimSpace(target) ||
		len(target) > 4096 || strings.ContainsFunc(target, unicode.IsControl) ||
		strings.ContainsAny(target, "*?[]{}|<>\x60$;'\"") {
		return "", "", true
	}
	portable := strings.ReplaceAll(target, "\\", "/")
	switch {
	case strings.HasPrefix(portable, "/") && !strings.HasPrefix(portable, "//"):
		portable = portable[1:]
	case len(portable) >= 3 && portable[1:3] == ":/" && isLetter(portable[0]):
		portable = portable[3:]
	default:
		return "", "", true
	}
	parts := strings.Split(portable, "/")
	if len(parts) < 2 || parts[len(parts)-1] != "SKILL.md" {
		return "", "", true
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || part != strings.TrimSpace(part) || strings.ContainsRune(part, ':') {
			return "", "", true
		}
	}
	label = parts[len(parts)-2]
	if !skillLabel.MatchString(label) || safeIdentity(label) != label {
		return "", "", true
	}
	return label, target, true
}

func isLetter(char byte) bool {
	return (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z')
}
