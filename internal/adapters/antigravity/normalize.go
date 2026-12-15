package antigravity

import (
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

const minimumWindow = int64(time.Millisecond)

type turnEvidence struct {
	events    []journalEvent
	terminal  journalEvent
	continued bool
	nonIdle   bool
}

func evidenceFor(job queuedEvent, window turnWindow, events []journalEvent) turnEvidence {
	evidence := turnEvidence{terminal: job.Event}
	idleObservation := job.Event
	prompt := promptDigest(window.prompt())
	for _, e := range events {
		if !window.containsTime(e.At) || (job.Event.Event == preInvocation && e.At >= job.Event.At) {
			continue
		}
		evidence.events = append(evidence.events, e)
		if job.Event.Event == stop && e.Event == stop &&
			(e.Prompt == "" || window.user.TruncatedContent || e.Prompt == prompt) {
			if newerStop(e, evidence.terminal) {
				evidence.terminal = e
			}
			if e.FullyIdle != nil && (idleObservation.FullyIdle == nil || newerStop(e, idleObservation)) {
				idleObservation = e
			}
		}
	}
	evidence.nonIdle = idleObservation.FullyIdle != nil && !*idleObservation.FullyIdle
	if job.Event.Event == stop {
		for _, e := range evidence.events {
			if e.Event == preInvocation && e.At > evidence.terminal.At && window.containsInvocation(e) {
				evidence.continued = true
				break
			}
		}
	}
	return evidence
}

func newerStop(candidate, current journalEvent) bool {
	if candidate.Execution != current.Execution {
		return candidate.Execution > current.Execution
	}
	// A subsequent Stop can report that work finished within the same execution.
	return candidate.At > current.At
}

func normalizeTurn(job queuedEvent, window turnWindow, records []journalEvent, collector privacy.Collector) (model.Turn, bool, error) {
	prompt := window.prompt()
	if strings.TrimSpace(prompt) == "" {
		return model.Turn{}, false, nil
	}
	evidence := evidenceFor(job, window, records)
	pending := errPending
	if evidence.nonIdle {
		pending = errAwaitIdle
	}
	if evidence.continued {
		return model.Turn{}, false, pending
	}
	work, planners := workSteps(window.steps)
	if len(work) == 0 {
		if strings.HasPrefix(strings.TrimSpace(prompt), "/") {
			return model.Turn{}, false, nil
		}
		return model.Turn{}, false, pending
	}
	last := work[len(work)-1]
	if !last.terminal() {
		return model.Turn{}, false, pending
	}
	lastPlannerPosition := -1
	if len(planners) > 0 {
		lastPlannerPosition = planners[len(planners)-1].position
	}
	for position, step := range work {
		// A later planner response proves control returned from an intermediate tool.
		if !step.terminal() && (step.Type == "PLANNER_RESPONSE" ||
			step.Type == "GENERIC" && position > lastPlannerPosition) {
			return model.Turn{}, false, pending
		}
	}
	if len(planners) == 0 && !last.failed() {
		return model.Turn{}, false, nil
	}
	if last.Type == "PLANNER_RESPONSE" && len(last.Tools) > 0 &&
		evidence.terminal.Termination == "NO_TOOL_CALL" {
		return model.Turn{}, false, pending
	}
	final, errorType, reason, capturedReason := terminalStatus(last, planners, evidence.terminal, collector)
	if final == model.FinalStatusUnset || (errorType == "" && evidence.nonIdle) {
		return model.Turn{}, false, pending
	}

	start := turnStart(window.user.At, work, evidence)
	extra := map[string]any{}
	if surface := replaySurface(job.TranscriptPath, evidence); surface != "" {
		extra["antigravity_surface"] = string(surface)
	}
	turn := model.Turn{
		SessionID: job.SessionID, TurnID: window.id(), AgentRuntime: agentName,
		StartUnixNano: start, FinalStatus: final, ErrorType: errorType, Reason: reason,
		CapturedReason: capturedReason, ExtraAttributes: extra,
		InputMessages: message("user", prompt), InputPreview: prompt,
		InputLength: utf8.RuneCountInString(prompt),
	}
	invocations := invocationWindows(window, planners, evidence.events)
	tools := toolRecords(window, evidence.events, collector.Revision())
	var previousTools []model.ToolCall
	cursor := start
	for ordinal, planner := range planners {
		step := planner.step
		next := len(work)
		if ordinal+1 < len(planners) {
			next = planners[ordinal+1].position
		}
		group := work[planner.position+1 : next]
		invocation := invocations[step.Index]
		following := work[planner.position+1 : min(next+1, len(work))]
		callStart := max(cursor, firstTime(invocation.pre.At, step.At))
		toolStart := firstToolStart(group, tools, callStart)
		call := normalizeLLM(job.SessionID, step, invocation, callStart, nextTime(following), toolStart)
		if ordinal == 0 {
			call.InputMessages, call.InputPreview = turn.InputMessages, turn.InputPreview
		} else {
			call.InputMessages = toolResultMessages(previousTools)
			call.InputPreview = privacy.CapturePreview(call.InputMessages, privacy.RawContent)
		}
		calls, toolParts := normalizeTools(step, call, group, tools, collector)
		previousTools = calls
		output, _ := step.Content.(string)
		call.OutputMessages = message("assistant", output, toolParts...)
		if len(toolParts) > 0 {
			call.OutputKind = "tool_call"
			call.OutputPreview = privacy.CapturePreview(call.OutputMessages, privacy.RawContent)
		} else if strings.TrimSpace(output) != "" {
			call.OutputKind, call.OutputPreview = "text", output
		}
		turn.LLMCalls = append(turn.LLMCalls, call)
		cursor = call.EndUnixNano
		turn.ToolCalls = append(turn.ToolCalls, calls...)
		for _, tool := range calls {
			cursor = max(cursor, tool.EndUnixNano)
		}
		if ordinal == len(planners)-1 && step.Status == "DONE" && len(step.Tools) == 0 {
			if strings.TrimSpace(output) != "" {
				turn.OutputMessages, turn.OutputPreview = call.OutputMessages, output
				turn.OutputLength = utf8.RuneCountInString(output)
				turn.AssistantOutputs = []model.AssistantOutput{{
					TriggeringLLMCall: call.CallID, StartUnixNano: call.EndUnixNano, EndUnixNano: call.EndUnixNano + minimumWindow,
					OutputMessages: turn.OutputMessages, OutputPreview: output, OutputKind: "text",
					Provider: call.Provider, RequestModel: call.RequestModel, ResponseModel: call.ResponseModel,
				}}
				cursor = max(cursor, turn.AssistantOutputs[0].EndUnixNano)
			}
		}
	}
	terminalAt := last.At
	if evidence.terminal.Event == stop {
		terminalAt = max(terminalAt, evidence.terminal.At)
	}
	turn.EndUnixNano = max(start+minimumWindow, cursor, terminalAt)
	return turn, true, nil
}

type plannerStep struct {
	step     transcriptStep
	position int
}

func workSteps(steps []transcriptStep) ([]transcriptStep, []plannerStep) {
	var work []transcriptStep
	var planners []plannerStep
	for _, step := range steps {
		if step.internal() {
			continue
		}
		if step.Type == "PLANNER_RESPONSE" {
			planners = append(planners, plannerStep{step: step, position: len(work)})
		}
		work = append(work, step)
	}
	return work, planners
}

func terminalStatus(last transcriptStep, planners []plannerStep, stopEvent journalEvent, collector privacy.Collector) (model.FinalStatus, string, string, any) {
	content := collector.OpenJournal(stopEvent.Content, nil, journalFields)
	reason, source := content.TextSource(nil, "stop_error")
	if reason == "" {
		source = nil
	}
	if stopEvent.Termination == "USER_CANCELED" || last.cancelledTool() ||
		(len(planners) > 0 && planners[len(planners)-1].step.cancelled()) {
		return model.FinalStatusCancelled, "cancelled", firstText(reason, last.Error), source
	}
	errorType := ""
	switch stopEvent.Termination {
	case "ERROR", "MAX_INVOCATIONS", "MAX_FORCED_INVOCATIONS", "MAX_TOKEN_BUDGET_EXCEEDED", "TERMINAL_CUSTOM_HOOK":
		errorType = stopEvent.Termination
	}
	if errorType == "" && last.failed() {
		errorType = "ERROR"
	}
	if errorType != "" {
		return model.FinalStatusCompleted, errorType, firstText(reason, last.Error, errorMessage(errorType)), source
	}
	switch stopEvent.Termination {
	case "NO_TOOL_CALL", "TERMINAL_STEP_TYPE", "INJECTED_RESPONSE":
		return model.FinalStatusCompleted, "", "", nil
	}
	return model.FinalStatusUnset, "", "", nil
}

func errorMessage(errorType string) string {
	switch errorType {
	case "MAX_INVOCATIONS":
		return "Antigravity reached its invocation limit"
	case "MAX_FORCED_INVOCATIONS":
		return "Antigravity reached its forced invocation limit"
	case "MAX_TOKEN_BUDGET_EXCEEDED":
		return "Antigravity reached its token budget"
	case "TERMINAL_CUSTOM_HOOK":
		return "An Antigravity hook terminated the turn"
	default:
		return "Antigravity reported a terminal error"
	}
}

type invocationWindow struct {
	pre  journalEvent
	post journalEvent
}

func invocationWindows(window turnWindow, planners []plannerStep, events []journalEvent) map[int]invocationWindow {
	var pairs []invocationWindow
	waiting := make(map[int]int)
	for _, e := range events {
		if !window.containsInvocation(e) {
			continue
		}
		switch e.Event {
		case preInvocation:
			waiting[e.Invocation] = len(pairs)
			pairs = append(pairs, invocationWindow{pre: e})
		case postInvocation:
			if index, ok := waiting[e.Invocation]; ok && e.At > pairs[index].pre.At {
				pairs[index].post = e
				delete(waiting, e.Invocation)
			}
		}
	}
	matched := make(map[int]invocationWindow)
	for ordinal, pair := range pairs {
		planned := -1
		if pair.pre.InitialSteps != nil {
			index := sort.Search(len(planners), func(i int) bool {
				return planners[i].step.Index >= *pair.pre.InitialSteps
			})
			if index < len(planners) {
				planned = index
			}
		} else if len(pairs) == len(planners) {
			planned = ordinal
		}
		if planned < 0 {
			continue
		}
		step := planners[planned].step
		if pair.pre.InitialSteps == nil && step.At > 0 &&
			(pair.pre.At > step.At || (pair.post.At > 0 && pair.post.At < step.At)) {
			continue
		}
		matched[step.Index] = pair
	}
	return matched
}

func turnStart(userAt int64, steps []transcriptStep, evidence turnEvidence) int64 {
	if userAt > 0 {
		return userAt
	}
	start := int64(0)
	for _, step := range steps {
		start = earlierPositive(start, step.At)
	}
	for _, e := range evidence.events {
		start = earlierPositive(start, e.At)
	}
	if start == 0 {
		start = max(1, evidence.terminal.At-minimumWindow)
	}
	return start
}

func earlierPositive(a, b int64) int64 {
	if a == 0 || (b > 0 && b < a) {
		return b
	}
	return a
}

func nextTime(steps []transcriptStep) int64 {
	for _, step := range steps {
		if step.At > 0 {
			return step.At
		}
	}
	return 0
}

func firstToolStart(group []transcriptStep, tools map[int]toolRecord, after int64) int64 {
	var earliest int64
	for _, step := range group {
		if step.Type != "GENERIC" {
			continue
		}
		for _, candidate := range []int64{tools[step.Index].pre.At, step.At} {
			if candidate > after {
				earliest = earlierPositive(earliest, candidate)
			}
		}
	}
	return earliest
}

func normalizeLLM(session string, step transcriptStep, invocation invocationWindow, start, next, toolStart int64) model.LLMCall {
	end := invocation.post.At
	if end <= start {
		end = next
	}
	if len(step.Tools) > 0 && toolStart > start {
		// PostInvocation can arrive after the tools return.
		if end <= start {
			end = toolStart
		} else {
			end = earlierPositive(end, toolStart)
		}
	}
	if end <= start {
		end = start + minimumWindow
	}
	modelName := firstText(step.Model, invocation.pre.Model, invocation.post.Model)
	call := model.LLMCall{
		CallID:        "llm:" + session + ":" + strconv.Itoa(step.Index),
		StartUnixNano: start, EndUnixNano: end,
		Provider: providerForModel(modelName), RequestModel: modelName, ResponseModel: modelName,
		Usage: step.Usage,
	}
	switch {
	case step.cancelled():
		call.ErrorType, call.Reason = "cancelled", step.Error
		call.FinishReasons = []string{"cancelled"}
	case step.failed():
		call.ErrorType, call.Reason = "ERROR", firstText(step.Error, "The model invocation failed")
	case len(step.Tools) > 0:
		call.FinishReasons = []string{"tool_call"}
	default:
		call.FinishReasons = []string{"stop"}
	}
	return call
}

func message(role, text string, parts ...any) any {
	if strings.TrimSpace(text) != "" {
		parts = append([]any{map[string]any{"type": "text", "content": text}}, parts...)
	}
	if len(parts) == 0 {
		return nil
	}
	return []any{map[string]any{"role": role, "parts": parts}}
}

func providerForModel(name string) string {
	base := path.Base(strings.ToLower(strings.TrimSpace(name)))
	switch {
	case strings.HasPrefix(base, "gemini"):
		return "gcp.gemini"
	case strings.HasPrefix(base, "claude"):
		return "anthropic"
	case strings.HasPrefix(base, "gpt"), strings.HasPrefix(base, "o1"),
		strings.HasPrefix(base, "o3"), strings.HasPrefix(base, "o4"):
		return "openai"
	}
	return ""
}
