package antigravity

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

const (
	maxTranscriptBytes = 32 << 20
	maxTranscriptLine  = 1 << 20
	maxTranscriptSteps = 64 << 10
)

var errPending = errors.New("Antigravity transcript has no stable terminal turn")

// A normal non-idle Stop needs another event, even on a stable transcript.
var errAwaitIdle = fmt.Errorf("waiting for idle Stop: %w", errPending)

type transcriptStep struct {
	Index            int
	Type             string
	Source           string
	Status           string
	At               int64
	Model            string
	Content          any
	Error            string
	ExitCode         *int
	Usage            model.Usage
	Tools            []toolSpec
	TruncatedContent bool
	TruncatedTools   bool
}

type rawStep struct {
	Index           *int            `json:"step_index"`
	Type            string          `json:"type"`
	Source          string          `json:"source"`
	Status          string          `json:"status"`
	Created         string          `json:"created_at"`
	Model           string          `json:"model"`
	Content         any             `json:"content"`
	Error           any             `json:"error"`
	ExitCode        json.RawMessage `json:"exit_code"`
	Input           json.RawMessage `json:"input_tokens"`
	Output          json.RawMessage `json:"output_tokens"`
	Cache           json.RawMessage `json:"cache_read_tokens"`
	Tools           []toolSpec      `json:"tool_calls"`
	TruncatedFields json.RawMessage `json:"truncated_fields"`
}

func readTranscript(path string) ([]transcriptStep, error) {
	file, err := openRegular(path, maxTranscriptBytes)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	limited := &io.LimitedReader{R: file, N: maxTranscriptBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 16<<10), maxTranscriptLine)
	latest := make(map[int]transcriptStep)
	partialTail := false
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var raw rawStep
		if !decodeJSON(line, &raw) {
			partialTail = true
			continue
		}
		partialTail = false
		if raw.Index == nil || *raw.Index < 0 || *raw.Index >= 1<<31 || raw.Type == "" {
			continue
		}
		latest[*raw.Index] = normalizeStep(raw)
		if len(latest) > maxTranscriptSteps {
			return nil, errSize
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, errSize
		}
		return nil, err
	}
	if limited.N <= 0 {
		return nil, errSize
	}
	if partialTail {
		return nil, errPending
	}
	steps := make([]transcriptStep, 0, len(latest))
	for _, step := range latest {
		steps = append(steps, step)
	}
	sort.Slice(steps, func(i, j int) bool { return steps[i].Index < steps[j].Index })
	return steps, nil
}

func normalizeStep(raw rawStep) transcriptStep {
	var at int64
	stamp, err := time.Parse(time.RFC3339Nano, raw.Created)
	if err == nil && stamp.Year() >= 1970 && stamp.Year() <= 2261 {
		at = stamp.UnixNano()
	}
	cache := tokenCount(raw.Cache)
	var exitCode *int
	if json.Unmarshal(raw.ExitCode, &exitCode) != nil {
		exitCode = nil
	}
	step := transcriptStep{
		Index: *raw.Index, Type: raw.Type, Source: raw.Source, Status: raw.Status,
		At: at, Model: safeIdentity(raw.Model), Content: raw.Content,
		Error: errorText(raw.Error), ExitCode: exitCode, Tools: raw.Tools,
		TruncatedContent: truncatedField(raw.TruncatedFields, "content"),
		TruncatedTools:   truncatedField(raw.TruncatedFields, "tool_calls"),
		Usage: model.Usage{
			InputTokens: tokenCount(raw.Input) + cache, OutputTokens: tokenCount(raw.Output), CacheReadTokens: cache,
		},
	}
	return step
}

func truncatedField(raw json.RawMessage, field string) bool {
	if len(raw) == 0 {
		return false
	}
	var names []string
	if json.Unmarshal(raw, &names) != nil {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return false
		}
		for name := range fields {
			names = append(names, name)
		}
	}
	for _, name := range names {
		if name == field || field == "tool_calls" && (strings.HasPrefix(name, field+".") || strings.HasPrefix(name, field+"[")) {
			return true
		}
	}
	return false
}

func tokenCount(raw json.RawMessage) int64 {
	var number json.Number
	if json.Unmarshal(raw, &number) != nil {
		return 0
	}
	n, err := number.Int64()
	if err != nil || n < 0 || n > 1<<53-1 {
		return 0
	}
	return n
}

func errorText(value any) string {
	switch value := value.(type) {
	case string:
		return strings.TrimSpace(value)
	case map[string]any:
		message, _ := value["message"].(string)
		return strings.TrimSpace(message)
	}
	return ""
}

func (s transcriptStep) userInput() bool {
	return s.Type == "USER_INPUT" && s.Source == "USER_EXPLICIT"
}

func (s transcriptStep) internal() bool {
	return s.Type == "CHECKPOINT" || s.Type == "SYSTEM_MESSAGE" || s.Type == "USER_INPUT"
}

func (s transcriptStep) terminal() bool {
	return s.Status == "DONE" || s.failed() || s.cancelled()
}

func (s transcriptStep) failed() bool {
	return s.Status == "ERROR" || s.Status == "FAILED" || s.Status == "INVALID"
}

func (s transcriptStep) cancelled() bool {
	return s.Status == "CANCELED" || s.Status == "CANCELLED"
}

func (s transcriptStep) cancelledTool() bool {
	return s.Type == "GENERIC" && s.cancelled()
}

type turnWindow struct {
	user  transcriptStep
	steps []transcriptStep
	next  *transcriptStep
}

func turnWindows(steps []transcriptStep) []turnWindow {
	var windows []turnWindow
	start := -1
	for i := range steps {
		if !steps[i].userInput() {
			continue
		}
		if start >= 0 {
			windows = append(windows, turnWindow{user: steps[start], steps: steps[start+1 : i], next: &steps[i]})
		}
		start = i
	}
	if start >= 0 {
		windows = append(windows, turnWindow{user: steps[start], steps: steps[start+1:]})
	}
	return windows
}

func (w turnWindow) id() string {
	return "turn:" + strconv.Itoa(w.user.Index)
}

func (w turnWindow) containsTime(at int64) bool {
	return at >= w.user.At && (w.next == nil || w.next.At == 0 || at < w.next.At)
}

func (w turnWindow) containsIndex(index int) bool {
	return index >= w.user.Index && (w.next == nil || index < w.next.Index)
}

func (w turnWindow) containsInvocation(e journalEvent) bool {
	// initialNumSteps counts the steps already in the trajectory before the
	// next model step is created.
	return w.containsTime(e.At) && (e.InitialSteps == nil || w.containsIndex(max(0, *e.InitialSteps-1)))
}

func (w turnWindow) prompt() string {
	text, _ := w.user.Content.(string)
	if body, wrapped := strings.CutPrefix(text, "<USER_REQUEST>"); wrapped {
		if closing := strings.LastIndex(body, "</USER_REQUEST>"); closing >= 0 {
			return strings.TrimSpace(body[:closing])
		}
	}
	return text
}

func (w turnWindow) lastWork() (transcriptStep, bool) {
	for i := len(w.steps) - 1; i >= 0; i-- {
		step := w.steps[i]
		if !step.internal() {
			return step, true
		}
	}
	return transcriptStep{}, false
}

// selectWindow binds a queued event to a user anchor before applying terminal
// evidence. A delayed worker cannot relabel a newer user turn with an old Stop.
func selectWindow(steps []transcriptStep, job queuedEvent, events []journalEvent) (turnWindow, bool, error) {
	windows := turnWindows(steps)
	if job.TurnID != "" {
		for _, w := range windows {
			if w.id() == job.TurnID {
				return w, true, nil
			}
		}
		return turnWindow{}, false, errPending
	}
	last := -1
	for i, w := range windows {
		if w.user.At > job.Event.At {
			break
		}
		last = i
	}
	if job.Event.Event == preInvocation {
		return recoveryWindow(windows, last, job.Event)
	}
	if last < 0 {
		return turnWindow{}, false, errPending
	}
	w := windows[last]
	prompt := promptDigest(w.prompt())
	if job.Event.Prompt != "" && !w.user.TruncatedContent && job.Event.Prompt != prompt {
		return turnWindow{}, false, errPending
	}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.At > job.Event.At || e.Event != preInvocation || e.Invocation != 0 {
			continue
		}
		// The new user input may not have reached the transcript yet.
		if e.At < w.user.At {
			break
		}
		missingSteps := e.InitialSteps != nil && *e.InitialSteps > steps[len(steps)-1].Index+1
		differentPrompt := e.Prompt != "" && !w.user.TruncatedContent && e.Prompt != prompt &&
			(e.InitialSteps == nil || *e.InitialSteps >= w.user.Index+1)
		if missingSteps || differentPrompt {
			return turnWindow{}, false, errPending
		}
		break
	}
	return w, true, nil
}

func recoveryWindow(windows []turnWindow, last int, pre journalEvent) (turnWindow, bool, error) {
	if last < 0 {
		return turnWindow{}, false, nil
	}
	w := windows[last]
	current := pre.Prompt != "" && pre.Prompt == promptDigest(w.prompt())
	if tail, ok := w.lastWork(); current && ok && pre.InitialSteps != nil && *pre.InitialSteps > tail.Index+1 {
		// A repeated prompt can arrive before its new user step is written.
		current = false
	}
	matchesInitialSteps := pre.InitialSteps != nil && *pre.InitialSteps == w.user.Index+1
	if pre.Prompt == "" || (w.user.TruncatedContent && matchesInitialSteps) {
		current = matchesInitialSteps
	}
	if current {
		last--
	}
	if last < 0 {
		return turnWindow{}, false, nil
	}
	w = windows[last]
	// Inspect only the adjacent prior turn and only an explicit transcript
	// cancellation. The current invocation and earlier historic turns cannot
	// acquire terminal evidence through this check.
	tail, ok := w.lastWork()
	if !ok || !tail.terminal() || !(tail.cancelledTool() || w.cancelledPlanner()) {
		return turnWindow{}, false, nil
	}
	if tail.At > pre.At || (!current && w.next == nil &&
		(tail.At == 0 || pre.InitialSteps != nil && tail.Index >= *pre.InitialSteps)) {
		return turnWindow{}, false, nil
	}
	return w, true, nil
}

func (w turnWindow) cancelledPlanner() bool {
	for i := len(w.steps) - 1; i >= 0; i-- {
		if w.steps[i].Type == "PLANNER_RESPONSE" {
			return w.steps[i].cancelled()
		}
	}
	return false
}

func waitForTurn(store localStore, job queuedEvent, collector privacy.Collector, options RunOptions) (model.Turn, bool, error) {
	replay := func() (model.Turn, bool, error) {
		steps, err := readTranscript(job.TranscriptPath)
		if err != nil {
			return model.Turn{}, false, err
		}
		events, _ := store.events(job.SessionID, job.TranscriptPath)
		if job.Event.Event == stop {
			// The journal is bounded and can fail independently of queueing.
			// Replay may still find a later Stop for this turn in the queue.
			for _, prior := range store.pendingJobs() {
				if prior.Failures < maxJobFailures && prior.SessionID == job.SessionID && prior.TranscriptPath == job.TranscriptPath && prior.Event.Event == stop {
					events = append(events, prior.Event)
				}
			}
		}
		window, ok, err := selectWindow(steps, job, events)
		if err != nil || !ok {
			return model.Turn{}, false, err
		}
		return normalizeTurn(job, window, events, collector)
	}
	// A normal non-idle Stop is not a failed attempt. Check for newer
	// evidence without spending a transcript timeout on every waiting job.
	// A candidate export still has to pass the usual stability checks.
	waiting := false
	switch job.Event.Termination {
	case "", "NO_TOOL_CALL", "TERMINAL_STEP_TYPE", "INJECTED_RESPONSE":
		waiting = job.TurnID == "" && job.Event.FullyIdle != nil && !*job.Event.FullyIdle
	}
	if waiting || options.SkipWait {
		turn, ok, err := replay()
		if waiting && (errors.Is(err, os.ErrNotExist) || errors.Is(err, errPending)) {
			return model.Turn{}, false, errAwaitIdle
		}
		if options.SkipWait {
			return turn, ok, err
		}
	}

	poll, maxWait := options.PollEvery, options.MaxWait
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	if maxWait <= 0 {
		maxWait = 2 * time.Second
	}
	deadline := time.Now().Add(maxWait)
	var prior os.FileInfo
	stable := 0
	for {
		info, err := os.Stat(job.TranscriptPath)
		if err == nil && !info.Mode().IsRegular() {
			return model.Turn{}, false, errFile
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return model.Turn{}, false, err
		}
		if sameSnapshot(info, prior) {
			stable++
		} else {
			stable = 0
		}
		if stable >= 2 {
			turn, ok, err := replay()
			if errors.Is(err, errAwaitIdle) {
				return model.Turn{}, false, err
			}
			if !errors.Is(err, errPending) && !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					return model.Turn{}, false, err
				}
				after, _ := os.Stat(job.TranscriptPath)
				if sameSnapshot(info, after) {
					return turn, ok, nil
				}
				stable = 0
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return model.Turn{}, false, errPending
		}
		prior = info
		time.Sleep(min(poll, remaining))
	}
}

func sameSnapshot(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime() == b.ModTime()
}
