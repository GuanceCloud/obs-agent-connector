package antigravity

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
)

type RunOptions struct {
	ConfigOptions ConfigOptions
	Input         io.Reader
	Output        io.Writer
	HTTPClient    *http.Client
	Now           func() time.Time
	// StartWorker receives the connector config root and the private queue ID.
	StartWorker  func(configRoot, queueID string) error
	SkipWait     bool
	PollEvery    time.Duration
	MaxWait      time.Duration
	surfaceProbe *surfaceProbe
}

func RunCLI(args []string) int {
	return RunCLIWithOptions(args, RunOptions{})
}

// RunCLIWithOptions supplies the same fail-open hook contract as RunCLI.
func RunCLIWithOptions(args []string, options RunOptions) int {
	invocation, err := parseArgs(args, options.ConfigOptions)
	reader := options.Input
	if reader == nil {
		reader = os.Stdin
	}
	var body []byte
	var inputErr error
	if invocation.worker == "" {
		out := options.Output
		if out == nil {
			out = os.Stdout
		}
		if err == nil && invocation.event == "" {
			// Some hosts supply the event only in stdin. Identify it even when
			// telemetry is disabled, since the response depends on the event.
			body, inputErr = readHookBody(reader)
			var envelope struct {
				Event string `json:"hookEventName"`
			}
			if inputErr == nil && json.Unmarshal(body, &envelope) == nil {
				invocation.event = canonicalEvent(envelope.Event)
			}
		}
		response := "{}"
		if canonicalEvent(invocation.event) == preToolUse {
			response = `{"decision":"allow"}`
		}
		defer fmt.Fprint(out, response)
	}
	cfg, configErr := ResolveConfig(invocation.config)
	if configErr != nil {
		appendLog(cfg, "configuration unavailable", nil)
		return 0
	}
	if !cfg.Enabled {
		return 0
	}
	if err != nil {
		appendLog(cfg, "invalid hook arguments", nil)
		return 0
	}
	if invocation.worker != "" {
		if err := runWorker(cfg, invocation.worker, options); err != nil {
			appendLog(cfg, "worker deferred", map[string]any{"outcome": diagnosticOutcome(err)})
		}
		return 0
	}
	if body == nil && inputErr == nil {
		body, inputErr = readHookBody(reader)
	}
	in, err := parseHookInput(body, invocation.event, cfg.home)
	if inputErr != nil || err != nil {
		appendLog(cfg, "invalid hook input", nil)
		return 0
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	at := now()
	collector := cfg.collector(cfg.MaxChars)
	event := makeJournalEvent(in, collector, at)
	// Capture ancestry before the worker detaches from the host process tree.
	event.Surface = detectSurface(in.TranscriptPath, options.surfaceProbe)
	fields := map[string]any{"event": in.Event, "session_id_hash": shortHash(in.ConversationID)}
	if event.Surface != "" {
		fields["surface"] = string(event.Surface)
	}
	appendLog(cfg, hooklog.HookInvoked, fields)

	enqueue := in.Event == stop || (cfg.CancelRecovery && in.Event == preInvocation &&
		in.InvocationNum == 0 && in.TranscriptPath != "" && mayHavePreviousTurn(in))
	queueID, err := (localStore{root: cfg.StateDir}).ingest(in, event, enqueue)
	if err != nil {
		appendLog(cfg, "hook journal unavailable", map[string]any{"event": in.Event, "outcome": diagnosticOutcome(err)})
	}
	if queueID != "" {
		start := options.StartWorker
		if start == nil {
			start = startWorker
		}
		if err := start(cfg.root, queueID); err != nil {
			appendLog(cfg, "worker launch failed", map[string]any{"event": in.Event})
		}
	}
	return 0
}

func mayHavePreviousTurn(in hookInput) bool {
	// A prior explicit turn needs at least an input and a terminal step.
	return in.InitialNumSteps == nil || *in.InitialNumSteps >= 2
}

type hookCommand struct {
	config ConfigOptions
	event  string
	worker string
}

func parseArgs(args []string, config ConfigOptions) (hookCommand, error) {
	command := hookCommand{config: config}
	for index := 0; index < len(args); index++ {
		key, value, joined := strings.Cut(args[index], "=")
		switch key {
		case "--config-root", "--event":
			if !joined {
				index++
				if index == len(args) {
					return command, errHookInput
				}
				value = args[index]
			}
			if value == "" {
				return command, errHookInput
			}
			if key == "--config-root" {
				command.config.ConfigRoot = value
			} else {
				command.event = value
			}
		case "worker":
			if joined || index+2 != len(args) || command.event != "" {
				return command, errHookInput
			}
			command.worker = args[index+1]
			return command, nil
		default:
			if command.event != "" || canonicalEvent(args[index]) == "" {
				return command, errHookInput
			}
			command.event = args[index]
		}
	}
	if command.event != "" && canonicalEvent(command.event) == "" {
		return command, errHookInput
	}
	return command, nil
}

func startWorker(root, id string) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()
	command := exec.Command(executable, "hook", agentName, "--config-root", root, "worker", id)
	command.SysProcAttr = detachedAttributes()
	command.Stdin, command.Stdout, command.Stderr = devNull, devNull, devNull
	if err := command.Start(); err != nil {
		return err
	}
	return command.Process.Release()
}

func runWorker(cfg Config, id string, options RunOptions) error {
	s := localStore{root: cfg.StateDir}
	// Snapshot retained work before processing the requested event so a failed
	// export is retried by a later worker, rather than repeatedly in this one.
	pending := s.pendingJobs()
	_, err := s.job(id)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var result error
	if err == nil {
		result = processJob(s, cfg, id, options)
	}
	// Retry the least recently attempted jobs. Independent turns can progress
	// within a conversation, and each attempt still holds the conversation lock.
	sort.SliceStable(pending, func(i, j int) bool { return pending[i].retryOrder < pending[j].retryOrder })
	retried := 0
	for _, prior := range pending {
		if prior.id == id {
			continue
		}
		attempted, err := attemptJob(s, cfg, prior.id, 0, options)
		result = errors.Join(result, err)
		if attempted {
			retried++
		}
		if retried == 2 {
			break
		}
	}
	_ = s.prune()
	return result
}

func appendLog(cfg Config, message string, fields map[string]any) {
	_ = hooklog.Append(cfg.LogFile, message, fields)
}

func shortHash(value string) string {
	hash := digest(value)
	return hash[:min(len(hash), 12)]
}

func diagnosticOutcome(err error) string {
	switch {
	case errors.Is(err, errBusy):
		return "busy"
	case errors.Is(err, errSize):
		return "size_limit"
	case errors.Is(err, errPending):
		return "pending_transcript"
	case errors.Is(err, errUpload):
		return "upload_failed"
	case errors.Is(err, errMetricSnapshot):
		return "metrics_snapshot_unavailable"
	default:
		return "unavailable"
	}
}
