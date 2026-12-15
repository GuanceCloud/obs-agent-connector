package antigravity

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

const (
	preInvocation  = "PreInvocation"
	postInvocation = "PostInvocation"
	preToolUse     = "PreToolUse"
	postToolUse    = "PostToolUse"
	stop           = "Stop"

	maxHookBytes   = 1 << 20
	maxJournalText = 2048
)

var (
	errHookInput = errors.New("Antigravity hook input is invalid")
	identifier   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,199}$`)
)

type hookInput struct {
	Event                 string    `json:"hookEventName"`
	ConversationID        string    `json:"conversationId"`
	TranscriptPath        string    `json:"transcriptPath"`
	ArtifactDirectoryPath string    `json:"artifactDirectoryPath"`
	ModelName             string    `json:"modelName"`
	LastUserInput         string    `json:"lastUserInput"`
	InvocationNum         int       `json:"invocationNum"`
	InitialNumSteps       *int      `json:"initialNumSteps"`
	Cwd                   string    `json:"cwd"`
	WorkspacePaths        []string  `json:"workspacePaths"`
	Tool                  *toolSpec `json:"toolCall"`
	StepIndex             int       `json:"stepIdx"`
	Error                 string    `json:"error"`
	TerminationReason     string    `json:"terminationReason"`
	FullyIdle             *bool     `json:"fullyIdle"`
	ContinuationActive    bool      `json:"continuationActive"`
	ExecutionNum          int       `json:"executionNum"`
}

type toolSpec struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Args any    `json:"args"`
}

type journalEvent struct {
	Event             string                 `json:"event"`
	Transcript        string                 `json:"transcript_digest"`
	Surface           agentSurface           `json:"surface,omitempty"`
	At                int64                  `json:"at"`
	Prompt            string                 `json:"prompt_digest,omitempty"`
	Invocation        int                    `json:"invocation,omitempty"`
	InitialSteps      *int                   `json:"initial_steps,omitempty"`
	Model             string                 `json:"model,omitempty"`
	Step              int                    `json:"step,omitempty"`
	ToolID            string                 `json:"tool_id,omitempty"`
	ToolName          string                 `json:"tool_name,omitempty"`
	ToolArgsExact     bool                   `json:"tool_args_exact,omitempty"`
	SkillName         string                 `json:"skill_name,omitempty"`
	SkillPathObserved bool                   `json:"skill_path_observed,omitempty"`
	ToolConflict      bool                   `json:"tool_identity_unusable,omitempty"`
	HasError          bool                   `json:"has_error,omitempty"`
	Termination       string                 `json:"termination,omitempty"`
	FullyIdle         *bool                  `json:"fully_idle,omitempty"`
	Continuation      bool                   `json:"continuation,omitempty"`
	Execution         int                    `json:"execution,omitempty"`
	Content           privacy.JournalContent `json:"content,omitempty"`
}

var journalFields = map[string]privacy.Field{
	"args":       {Category: privacy.ToolArguments, Path: privacy.Arguments},
	"tool_error": {Category: privacy.ToolResults, Path: "reason"},
	"stop_error": {Category: privacy.AssistantOutput, Path: "reason"},
}

func readHookBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxHookBytes+1))
	if err != nil || len(body) > maxHookBytes {
		return nil, errHookInput
	}
	return body, nil
}

// Preserve numeric argument identity across hooks, transcripts and journals.
// Converting through float64 can collapse distinct integer arguments.
func decodeJSON(body []byte, dst any) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	return decoder.Decode(dst) == nil && decoder.Decode(new(any)) == io.EOF
}

func parseHookInput(body []byte, event, home string) (hookInput, error) {
	var in hookInput
	if !decodeJSON(body, &in) {
		return hookInput{}, errHookInput
	}
	if event != "" {
		in.Event = event
	}
	in.Event = canonicalEvent(in.Event)
	in.ConversationID = safeIdentity(in.ConversationID)
	if in.Event == "" || in.ConversationID == "" || in.InvocationNum < 0 ||
		in.StepIndex < 0 || in.ExecutionNum < 0 || (in.InitialNumSteps != nil && *in.InitialNumSteps < 0) {
		return hookInput{}, errHookInput
	}
	if in.TranscriptPath != "" {
		in.TranscriptPath, _ = expandHome(in.TranscriptPath, home)
		if len(in.TranscriptPath) > 4096 || !filepath.IsAbs(in.TranscriptPath) ||
			strings.ContainsFunc(in.TranscriptPath, unicode.IsControl) {
			return hookInput{}, errHookInput
		}
		in.TranscriptPath = filepath.Clean(in.TranscriptPath)
	}
	if in.Event == stop && in.TranscriptPath == "" {
		return hookInput{}, errHookInput
	}
	return in, nil
}

func canonicalEvent(event string) string {
	for _, name := range []string{preInvocation, postInvocation, preToolUse, postToolUse, stop} {
		if strings.EqualFold(strings.TrimSpace(event), name) {
			return name
		}
	}
	return ""
}

func safeIdentity(value string) string {
	value = strings.TrimSpace(value)
	if identifier.MatchString(value) && privacy.Text(value, 200) == value {
		return value
	}
	return ""
}

func makeJournalEvent(in hookInput, collector privacy.Collector, now time.Time) journalEvent {
	e := journalEvent{Event: in.Event, Transcript: digest(in.TranscriptPath), At: now.UnixNano()}
	fields := map[string]any{}
	switch in.Event {
	case preInvocation, postInvocation:
		e.Invocation, e.InitialSteps = in.InvocationNum, in.InitialNumSteps
		e.Model = safeIdentity(in.ModelName)
		if e.Event == preInvocation && e.Invocation == 0 {
			e.Prompt = promptDigest(in.LastUserInput)
		}
	case preToolUse, postToolUse:
		e.Step = in.StepIndex
		if in.Tool != nil {
			e.ToolID, e.ToolName = safeIdentity(in.Tool.ID), safeIdentity(in.Tool.Name)
			e.ToolConflict = (in.Tool.ID != "" && e.ToolID == "") || (in.Tool.Name != "" && e.ToolName == "")
			if args := argumentObject(in.Tool.Args); args != nil {
				fields["args"] = args
				e.SkillName, _, e.SkillPathObserved = skillEvidence(e.ToolName, args)
			} else if in.Tool.Args != nil {
				// Record only the presence of malformed arguments.
				fields["args"] = nil
			}
		}
		if e.Event == postToolUse && strings.TrimSpace(in.Error) != "" {
			e.HasError = true
			fields["tool_error"] = in.Error
		}
	case stop:
		e.Prompt = promptDigest(in.LastUserInput)
		e.Termination = knownTermination(in.TerminationReason)
		e.FullyIdle, e.Continuation, e.Execution = in.FullyIdle, in.ContinuationActive, in.ExecutionNum
		if strings.TrimSpace(in.Error) != "" {
			e.HasError = true
			fields["stop_error"] = in.Error
		}
	}
	if len(fields) != 0 {
		revision := collector.Revision()
		collector.MaxChars = min(collector.MaxChars, maxJournalText)
		e.Content = collector.ProtectJournal(fields, journalFields)
		e.Content.Revision = revision
		e.ToolArgsExact = e.Content.Fields["args"].ExactArguments
	}
	return e
}

func promptDigest(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return privacy.PromptDigest(value)
}

func digest(value string) string {
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func knownTermination(value string) string {
	switch value {
	case "NO_TOOL_CALL", "TERMINAL_STEP_TYPE", "INJECTED_RESPONSE", "USER_CANCELED",
		"ERROR", "MAX_INVOCATIONS", "MAX_FORCED_INVOCATIONS", "MAX_TOKEN_BUDGET_EXCEEDED", "TERMINAL_CUSTOM_HOOK":
		return value
	}
	return ""
}
