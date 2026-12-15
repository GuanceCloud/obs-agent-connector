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
	pre            journalEvent
	post           journalEvent
	id             string
	name           string
	conflict       bool
	argsKey        string
	conflictingIDs []string
}

func toolRecords(window turnWindow, events []journalEvent, revision string) map[int]toolRecord {
	records := make(map[int]toolRecord)
	for _, e := range events {
		if (e.Event != preToolUse && e.Event != postToolUse) || !window.containsIndex(e.Step) {
			continue
		}
		record := records[e.Step]
		if key := e.argumentKey(revision); key != "" {
			if record.argsKey != "" && record.argsKey != key {
				record.argsKey = unusableArgs
			} else {
				record.argsKey = key
			}
		}
		if record.id != "" && e.ToolID != "" && record.id != e.ToolID {
			// Neither ID can safely identify another execution in this batch.
			record.conflictingIDs = append(record.conflictingIDs, e.ToolID)
			record.conflict = true
		}
		record.conflict = record.conflict || e.ToolConflict ||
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

	// Keep unusable names as unknown candidates without changing the transcript.
	planned := slices.Clone(planner.Tools)
	argKeys := make([]string, len(planned))
	for i, spec := range planned {
		planned[i].Name = safeIdentity(spec.Name)
		argKeys[i] = spec.argumentKey(collector)
	}
	ids := indexToolIDs(planned, slots)
	order := toolOrder(planned, slots, ids, argKeys)
	parts := make([]any, len(planned))
	var calls []model.ToolCall
	for i, slot := range slots {
		if slot.record.conflict || ids[slot.record.id].conflict {
			continue
		}
		ordinal := -1
		switch {
		case ids[slot.record.id].paired():
			ordinal = ids[slot.record.id].ordinal
		case planner.TruncatedTools:
			continue
		case order != nil:
			ordinal = order[i]
		default:
			ordinal = matchingToolOrdinal(planned, slots, slot.record, ids)
			if ordinal >= 0 && !compatibleArgs(argKeys[ordinal], slot.record.argsKey) {
				continue
			}
		}
		if ordinal < 0 || parts[ordinal] != nil {
			continue
		}
		spec := planned[ordinal]
		id := firstText(slot.record.id, safeIdentity(spec.ID))
		if id == "" && order != nil && spec.ID == "" {
			id = strconv.Itoa(planner.Index) + ":" + strconv.Itoa(ordinal)
			// A positional ID must never displace an observed ID, even a later one.
			if _, reserved := ids[id]; reserved {
				continue
			}
		}
		name := spec.Name
		if id == "" || name == "" || ids[id].conflict {
			continue
		}
		tool := normalizeTool(call, spec, id, name, slot, collector)
		calls = append(calls, tool)
		// The model request and executed arguments can differ even with a shared ID.
		request := spec.plannedArguments()
		if request == nil {
			request = tool.Arguments
		}
		parts[ordinal] = toolCallPart(name, id, request)
	}
	// Preserve planner order even if executions were reordered or never observed.
	// Unmatched requests have no inferred ID, execution span or response.
	for i, spec := range planned {
		if parts[i] != nil || spec.Name == "" {
			continue
		}
		id := safeIdentity(spec.ID)
		if ids[id].conflict {
			id = ""
		}
		parts[i] = toolCallPart(spec.Name, id, spec.plannedArguments())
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
		if tool.Result == nil {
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

type toolIDUse struct {
	ordinal  int
	planned  bool
	hooked   bool
	conflict bool
}

// Count each source separately. A planner request and its execution normally
// share an ID. Two requests or two execution steps claiming it are ambiguous.
func indexToolIDs(planned []toolSpec, slots []toolSlot) map[string]toolIDUse {
	ids := make(map[string]toolIDUse)
	for i, spec := range planned {
		if id := safeIdentity(spec.ID); id != "" {
			_, repeated := ids[id]
			ids[id] = toolIDUse{ordinal: i, planned: true, conflict: repeated}
		}
	}
	for _, slot := range slots {
		record := slot.record
		for _, id := range record.conflictingIDs {
			use := ids[id]
			use.conflict = true
			ids[id] = use
		}
		if record.id == "" {
			continue
		}
		use := ids[record.id]
		use.conflict = use.conflict || use.hooked || record.conflict ||
			(use.planned && record.name != "" && planned[use.ordinal].Name != record.name)
		use.hooked = true
		ids[record.id] = use
	}
	return ids
}

// Only a complete protected object may serve as an argument key. Keys
// stay in memory for this batch. The journal never needs an argument hash.
const (
	unavailableArgs = "filtered"
	unusableArgs    = "invalid"
)

func argumentKey(value any) string {
	args, ok := value.(map[string]any)
	if !ok || args == nil {
		return unusableArgs
	}
	body, err := json.Marshal(args)
	if err != nil {
		return unusableArgs
	}
	return string(body)
}

func (e journalEvent) argumentKey(revision string) string {
	field, present := e.Content.Fields["args"]
	if !present {
		// Oversized records can lose the entire content block.
		if e.ToolArgsExact || e.Content.Revision != "" && len(e.Content.Fields) == 0 {
			return unavailableArgs
		}
		return ""
	}
	if !field.Observed {
		return unusableArgs
	}
	if !e.ToolArgsExact || e.Content.Revision != revision {
		return unavailableArgs
	}
	return argumentKey(field.Value)
}

func (spec toolSpec) argumentKey(c privacy.Collector) string {
	if spec.Args == nil {
		return ""
	}
	args := argumentObject(spec.Args)
	if args == nil {
		return unusableArgs
	}
	c.MaxChars = min(c.MaxChars, maxJournalText)
	safe := c.Prepare(privacy.ToolArguments, privacy.Arguments, args)
	if !safe.ExactArguments {
		return unavailableArgs
	}
	return argumentKey(safe.Value)
}

// Used only after establishing an independent, unique name and native Hook
// ID. A blocked argument cannot disprove such a match or establish one.
func compatibleArgs(plan, hook string) bool {
	return plan != unusableArgs && hook != unusableArgs &&
		(plan == "" || hook == "" || plan == unavailableArgs || hook == unavailableArgs || plan == hook)
}

// A missing argument cannot rule out a candidate. A nameless hook
// cannot use the tool name at its assumed position to narrow the search.
func argumentOrdinal(planned []toolSpec, ids map[string]toolIDUse, keys []string, record toolRecord) int {
	match := -1
	for j, spec := range planned {
		if record.name != "" && record.name != spec.Name || ids[strings.TrimSpace(spec.ID)].paired() {
			continue
		}
		if keys[j] == unavailableArgs || keys[j] == unusableArgs {
			return -1
		}
		if keys[j] != "" && keys[j] != record.argsKey {
			continue
		}
		if match >= 0 {
			return -1
		}
		match = j
	}
	return match
}

// Validate the entire mapping before attributing any execution. A unique
// argument match may establish a permutation within a same-name batch.
// An incomplete permutation must never consume another request's position.
func toolOrder(planned []toolSpec, slots []toolSlot, ids map[string]toolIDUse, keys []string) []int {
	if !cleanToolOrder(planned, slots, ids) {
		return nil
	}
	order := make([]int, len(slots))
	used := make([]bool, len(planned))
	reordered := false
	for i, slot := range slots {
		record := slot.record
		ordinal := i
		if !ids[record.id].paired() {
			if keys[i] == unusableArgs || record.argsKey == unavailableArgs || record.argsKey == unusableArgs {
				return nil
			}
			if record.argsKey != "" {
				ordinal = argumentOrdinal(planned, ids, keys, record)
				if ordinal < 0 {
					return nil
				}
			}
		}
		if ordinal != i {
			id := strings.TrimSpace(planned[ordinal].ID)
			if keys[ordinal] == "" || ids[id].conflict || ids[record.id].conflict || (id != "" && record.id != "") {
				return nil
			}
			reordered = true
		}
		if used[ordinal] {
			return nil
		}
		used[ordinal] = true
		order[i] = ordinal
	}
	if reordered {
		for i, slot := range slots {
			if slot.record.argsKey == "" || keys[order[i]] == "" {
				order[i] = -1
			}
		}
	}
	return order
}

func cleanToolOrder(planned []toolSpec, slots []toolSlot, ids map[string]toolIDUse) bool {
	if len(planned) != len(slots) {
		return false
	}
	completePlans, completeHooks, repeated := true, true, false
	for i, slot := range slots {
		spec, record := planned[i], slot.record
		name, id := spec.Name, safeIdentity(spec.ID)
		if record.conflict || name == "" || (spec.ID != "" && id == "") ||
			(record.name != "" && record.name != name) {
			return false
		}
		use := ids[record.id]
		// A cross-position claim contradicts the order even when the ID
		// itself is ambiguous. Never disregard a conflicting hook pair.
		if use.planned && (use.conflict || use.ordinal != i) {
			return false
		}
		if record.id != "" && id != "" && record.id != id {
			return false
		}
		completePlans = completePlans && id != ""
		completeHooks = completeHooks && record.id != "" && record.name != ""
		repeated = repeated || use.conflict || ids[id].conflict
	}
	// Repetition confined to one complete, aligned list leaves its unique
	// neighbors intact. A gap in that list makes positional inference unsafe.
	return !repeated || completePlans || completeHooks
}

func (use toolIDUse) paired() bool {
	return use.planned && use.hooked && !use.conflict
}

func matchingToolOrdinal(planned []toolSpec, slots []toolSlot, record toolRecord, ids map[string]toolIDUse) int {
	if record.id == "" {
		return -1
	}
	if record.name == "" {
		return -1
	}
	// Only independent ID pairs can be excluded from the remaining
	// candidates. A missing or contradictory hook cannot rule out a name.
	for _, slot := range slots {
		other := slot.record
		use := ids[other.id]
		if other.id == record.id || use.paired() {
			continue
		}
		if other.conflict || other.name == "" || other.name == record.name {
			return -1
		}
	}
	match := -1
	for i, spec := range planned {
		if ids[strings.TrimSpace(spec.ID)].paired() {
			continue
		}
		if spec.Name == "" {
			return -1
		}
		if spec.Name != record.name {
			continue
		}
		if spec.ID != "" || match >= 0 {
			return -1
		}
		match = i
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
		if decodeJSON([]byte(text), &object) {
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
