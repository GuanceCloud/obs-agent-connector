package devin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

const (
	submit     = "UserPromptSubmit"
	pre        = "PreToolUse"
	permission = "PermissionRequest"
	post       = "PostToolUse"
	stop       = "Stop"
	end        = "SessionEnd"
)

type object = map[string]any

var identifier = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,160}$`)

func label(s string) string {
	if identifier.MatchString(s) {
		return s
	}
	return ""
}
func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
func readRegularFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errConfig
	}
	f, err := os.OpenFile(path, os.O_RDONLY|readFlags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return bounded(f, limit)
}
func bounded(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, errors.New("invalid payload")
	}
	return b, nil
}

type input struct {
	Name     string `json:"hook_event_name"`
	Session  string `json:"session_id"`
	PromptID string `json:"prompt_id"`
	Prompt   string `json:"prompt"`
	Source   string `json:"source"`
	Answer   string `json:"last_assistant_message"`
	Tool     string `json:"tool_name"`
	ID       string `json:"tool_use_id"`
	CallID   string `json:"tool_call_id"`
	Args     any    `json:"tool_input"`
	Response struct {
		Success *bool  `json:"success"`
		Output  any    `json:"output"`
		Error   string `json:"error"`
	} `json:"tool_response"`
}

type event struct {
	Name, Surface        string
	Conflict             bool
	At                   int64
	Tool, ID             string
	Args, Output, Reason privacy.Prepared
	Exact                bool
	Watermark            *int64
	Success              *bool
}

func parse(name string, r io.Reader, c privacy.Collector) (input, event, bool) {
	var in input
	b, err := bounded(r, 2<<20)
	if err != nil || json.Unmarshal(b, &in) != nil || in.Name != name || label(in.Session) == "" || (name != end && label(in.PromptID) == "") {
		return input{}, event{}, false
	}
	e := event{Name: name, At: time.Now().UnixNano()}
	e.Surface, e.Conflict = detectSurface(os.Getppid(), processInfo, acpPipes)
	switch name {
	case submit:
		if strings.TrimSpace(in.Prompt) == "" || (in.Source != "" && in.Source != "user") {
			return input{}, event{}, false
		}
		e.Output = c.Prepare(privacy.UserInput, privacy.InputText, in.Prompt)
		e.Exact = e.Output.Value == in.Prompt && len(e.Output.Findings) == 0
		e.Watermark = watermark()
	case pre, post, permission:
		if label(in.Tool) == "" || in.ID != "" && in.CallID != "" && in.ID != in.CallID {
			return input{}, event{}, false
		}
		e.Tool, e.ID = in.Tool, label(firstText(in.ID, in.CallID))
		e.Args = c.Prepare(privacy.ToolArguments, privacy.Arguments, in.Args)
		e.Exact = e.Args.ExactArguments
		if name == post {
			e.Success = in.Response.Success
			if in.Response.Error != "" {
				failed := false
				e.Success = &failed
			}
			e.Output = c.Prepare(privacy.ToolResults, privacy.Result, in.Response.Output)
			e.Reason = c.Prepare(privacy.ToolResults, "reason", in.Response.Error)
		}
	case stop:
		if strings.TrimSpace(in.Answer) != "" {
			e.Output = c.Prepare(privacy.AssistantOutput, privacy.OutputText, in.Answer)
			e.Exact = e.Output.Value == in.Answer && len(e.Output.Findings) == 0
		}
	case end:
	default:
		return input{}, event{}, false
	}
	return in, e, true
}

// No event, including PermissionRequest, may return a decision or write stdout.
func RunCLI(args []string) int { return run(args, os.Stdin) }
func run(args []string, r io.Reader) int {
	if len(args) == 2 && args[1] == managedFlag {
		args = args[:1]
	}
	cfg, err := ResolveConfig(ConfigOptions{})
	if err != nil || !cfg.Enabled || len(args) != 1 || os.Getenv("DEVIN_OUTPOST_DESKTOP") != "" || os.Getenv("DEVIN_CLOUD_CONNECTOR_ID") != "" {
		return 0
	}
	c := cfg.collector()
	if args[0] == "worker" {
		drain(cfg, c)
		return 0
	}
	in, e, ok := parse(args[0], r, c)
	if !ok {
		cfg.log("invalid hook input", nil)
		return 0
	}
	fields := object{"event": e.Name, "session_id_hash": digest(in.Session)[:12]}
	if e.Surface != "" {
		fields["surface"] = e.Surface
	}
	cfg.log(hooklog.HookInvoked, fields)
	ready, err := record(cfg, c, in, e)
	if err != nil {
		fields["sqlite_busy"] = queueBusy(err)
		cfg.log("hook journal unavailable", fields)
	}
	if ready && startWorker() != nil {
		cfg.log("worker launch failed", fields)
	}
	return 0
}
func (cfg Config) log(msg string, fields object) {
	if info, err := os.Lstat(cfg.LogFile); err == nil && !info.Mode().IsRegular() {
		return
	}
	_ = hooklog.Append(cfg.LogFile, msg, fields)
}
func startWorker() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "hook", agentName, "worker")
	cmd.SysProcAttr = detachedAttributes()
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
