package hook

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/kiro/buildinfo"
	kiroconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/kiro/config"
	kiroparse "github.com/GuanceCloud/obs-agent-connector/internal/adapters/kiro/parse"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/semantic"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/state"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

const (
	stopWait     = 2 * time.Second
	recoveryWait = 30 * time.Minute
	queueLockTTL = 2 * time.Minute
)

type queuedTurn struct {
	privacy.QueuedTurn
	SessionID         string                   `json:"session_id"`
	Cwd               string                   `json:"cwd"`
	AssistantResponse string                   `json:"assistant_response,omitempty"`
	AgentVersion      string                   `json:"agent_version,omitempty"`
	Events            []kiroparse.JournalEvent `json:"events,omitempty"`
	PromptNano        int64                    `json:"prompt_unix_nano,omitempty"`
	Turn              *model.Turn              `json:"turn,omitempty"`
}

type RunOptions struct {
	Config     *kiroconfig.Config
	HTTPClient *http.Client
	SkipWait   bool
}

func RunCLI(args []string) int {
	if len(args) == 2 && args[0] == "worker" {
		if err := ProcessQueue(args[1], RunOptions{}); err != nil {
			return 1
		}
		return 0
	}
	if len(args) != 1 {
		return 0
	}
	cwd, _ := os.Getwd()
	cfg := kiroconfig.Resolve(kiroconfig.ResolveOptions{Cwd: cwd})
	if !cfg.Enabled {
		return 0
	}
	payload, err := readPayload(os.Stdin)
	if err != nil {
		return 0
	}
	if payloadCwd := stringValue(payload, "cwd"); payloadCwd != "" {
		cfg = kiroconfig.Resolve(kiroconfig.ResolveOptions{Cwd: payloadCwd})
		if !cfg.Enabled {
			return 0
		}
	}
	event := firstNonEmpty(args[0], stringValue(payload, "hook_event_name", "hookEventName"))
	if _, err := recordHook(event, payload, cfg); err != nil {
		appendLog(cfg, "hook failed", map[string]any{"event": event, "error": err.Error()})
		return 0
	}
	executable, err := os.Executable()
	if err == nil {
		err = startPendingWorkers(executable, cfg)
	}
	if err != nil {
		appendLog(cfg, "worker queue failed", map[string]any{"event": event, "error": err.Error()})
	}
	return 0
}

func recordHook(event string, payload map[string]any, cfg kiroconfig.Config) (string, error) {
	if !cfg.Enabled {
		return "", nil
	}
	event = firstNonEmpty(event, stringValue(payload, "hook_event_name", "hookEventName"))
	if event == "" {
		return "", errors.New("Kiro Hook event is required")
	}
	sessionID := stringValue(payload, "session_id", "sessionId")
	if sessionID == "" {
		return "", errors.New("Kiro Hook payload is missing session_id")
	}
	journal := journalPath(cfg.StateDir, sessionID)
	lock, err := acquireLock(journal + ".lock")
	if err != nil {
		return "", err
	}
	defer releaseLock(lock)
	policy := privacy.NewHookCollector("kiro", cfg.CaptureContent, cfg.MaxChars, cfg.LogFile)
	stored := kiroparse.JournalEvent{
		Event: event, RecordedNano: time.Now().UnixNano(), Payload: payloadForStorage(payload, cfg),
		Content: policy.ProtectJournal(payload, journalFields),
	}
	if strings.EqualFold(event, "UserPromptSubmit") {
		if prompt := stringValue(payload, "prompt"); prompt != "" {
			stored.Content.PromptDigest = privacy.PromptDigest(prompt)
		}
	}
	isPrompt := strings.EqualFold(event, "UserPromptSubmit")
	if isPrompt {
		if err := resetJournal(journal, stored); err != nil {
			return "", err
		}
	} else if err := appendJournal(journal, stored); err != nil {
		return "", err
	}
	appendLog(cfg, hooklog.HookInvoked, map[string]any{"event": event, "session_id_hash": shortHash(sessionID)})
	queued := queuedTurn{
		SessionID: sessionID, Cwd: stringValue(stored.Payload, "cwd"),
		AgentVersion: stringValue(stored.Payload, "version", "kiro_version"),
	}
	switch {
	case isPrompt:
		queued.PromptNano = stored.RecordedNano
		queued.Events = []kiroparse.JournalEvent{stored}
	case strings.EqualFold(event, "Stop"):
		events, err := readJournal(journal)
		if err != nil {
			return "", err
		}
		queued.Events = events[latestPromptIndex(events):]
	default:
		return "", nil
	}
	for index := range queued.Events {
		event := &queued.Events[index]
		event.Content, event.Payload = policy.CarryJournal(event.Content, event.Payload, journalFields)
	}
	return enqueueTurn(cfg.StateDir, queued)
}

func enqueueTurn(stateDir string, queued queuedTurn) (string, error) {
	queueDir := filepath.Join(stateDir, "queue")
	if err := os.MkdirAll(queueDir, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(queueDir, ".queue-*")
	if err != nil {
		return "", err
	}
	path := file.Name()
	defer os.Remove(path)
	if err := json.NewEncoder(file).Encode(queued); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	destination := filepath.Join(queueDir, "turn-"+strings.TrimPrefix(filepath.Base(path), ".queue-")+".json")
	return destination, os.Rename(path, destination)
}

func startPendingWorkers(executable string, cfg kiroconfig.Config) error {
	queueDir := filepath.Join(cfg.StateDir, "queue")
	entries, err := os.ReadDir(queueDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "turn-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(queueDir, entry.Name())
		if activeLock(path+".lock", queueLockTTL) {
			continue
		}
		command := exec.Command(executable, "hook", "kiro", "worker", path)
		command.SysProcAttr = workerProcessAttributes()
		command.Stdin, command.Stdout, command.Stderr = devNull, devNull, devNull
		if err := command.Start(); err != nil {
			return err
		}
		_ = command.Process.Release()
	}
	return nil
}

func ProcessQueue(queuePath string, options RunOptions) error {
	lock, err := acquireLock(queuePath + ".lock")
	if err != nil {
		return err
	}
	defer releaseLock(lock)
	queued, err := readQueue(queuePath)
	if err != nil {
		return err
	}
	cfg := kiroconfig.Resolve(kiroconfig.ResolveOptions{Cwd: queued.Cwd})
	if options.Config != nil {
		cfg = *options.Config
	}
	if !cfg.Enabled {
		return os.Remove(queuePath)
	}
	policy := privacy.NewHookCollector("kiro", cfg.CaptureContent, cfg.MaxChars, cfg.LogFile)
	if queued.Turn == nil {
		turn, ok, err := waitForTurn(queued, cfg, options, lock.Name(), policy)
		if err != nil {
			return err
		}
		if !ok {
			return os.Remove(queuePath)
		}
		policy = privacy.NewHookCollector("kiro", cfg.CaptureContent, cfg.MaxChars, cfg.LogFile)
		queued.QueuedTurn.Protect(policy, &turn)
		queued.Turn = &turn
		queued.Events = nil
		queued.AssistantResponse = ""
		if err := writeQueue(queuePath, queued); err != nil {
			return err
		}
	}
	if options.Config == nil && !kiroconfig.Resolve(kiroconfig.ResolveOptions{Cwd: queued.Cwd}).Enabled {
		return os.Remove(queuePath)
	}
	stale := queued.PrivacyRevision != policy.Revision()
	found := queued.QueuedTurn.Current(policy, queued.Turn)
	if stale {
		queued.Events = nil
		queued.AssistantResponse = ""
		if err := writeQueue(queuePath, queued); err != nil {
			return err
		}
	}
	if err := exportTurn(cfg, *queued.Turn, found, options.HTTPClient); err != nil {
		return err
	}
	if err := os.Remove(queuePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func waitForTurn(queued queuedTurn, cfg kiroconfig.Config, run RunOptions, lockPath string, policy privacy.Collector) (model.Turn, bool, error) {
	deadline := time.Now().Add(stopWait)
	interval := 125 * time.Millisecond
	readTurn := kiroparse.ReadLatestTurn
	if queued.PromptNano > 0 {
		deadline = time.Unix(0, queued.PromptNano).Add(recoveryWait)
		interval = time.Second
		readTurn = kiroparse.ReadModernTurn
	}
	refreshAt := time.Now().Add(queueLockTTL / 2)
	events := openEvents(queued.Events, policy)
	assistant := policy.OpenJournal(privacy.JournalContent{}, map[string]any{"assistant_response": queued.AssistantResponse}, journalFields)
	assistantResponse, assistantSource := assistant.TextSource(nil, "assistant_response")
	for _, event := range events {
		if strings.EqualFold(event.Event, "Stop") {
			if text, source := event.Content.TextSource(event.Payload, "assistant_response", "assistantResponse"); source != nil {
				assistantResponse, assistantSource = text, source
			}
		}
	}
	parseOptions := kiroparse.Options{
		SessionDir: cfg.SessionDir, SessionID: queued.SessionID, Cwd: queued.Cwd,
		AssistantResponse: assistantResponse, AssistantSource: assistantSource, AgentVersion: queued.AgentVersion,
		CaptureContent: cfg.CaptureContent, MaxChars: privacy.RawContent,
		ResourceAttributes: cfg.ResourceAttributes, Events: events,
	}
	for {
		now := time.Now()
		stopped := false
		if queued.PromptNano > 0 {
			if now.After(refreshAt) {
				if err := os.Chtimes(lockPath, now, now); err != nil {
					return model.Turn{}, false, err
				}
				refreshAt = now.Add(queueLockTTL / 2)
			}
			stopped = updateRecoveryEvents(&parseOptions, cfg.StateDir, queued.PromptNano, policy)
			if parseOptions.BeforePromptNano > 0 {
				grace := time.Unix(0, parseOptions.BeforePromptNano).Add(stopWait)
				if grace.Before(deadline) {
					deadline = grace
				}
			}
		}
		turn, ok, err := readTurn(parseOptions)
		if errors.Is(err, kiroparse.ErrLegacySession) {
			return model.Turn{}, false, nil
		}
		if err == nil && ok {
			// Let Stop supply the final response and tool data when it is available.
			if queued.PromptNano == 0 || stopped || turn.FinalStatus == model.FinalStatusCancelled || run.SkipWait ||
				now.Sub(time.Unix(0, turn.EndUnixNano)) >= stopWait {
				return turn, true, nil
			}
		}
		if run.SkipWait || now.After(deadline) {
			return model.Turn{}, false, err
		}
		time.Sleep(interval)
	}
}

func updateRecoveryEvents(options *kiroparse.Options, stateDir string, promptNano int64, policy privacy.Collector) bool {
	events, err := readJournal(journalPath(stateDir, options.SessionID))
	if err != nil {
		return false
	}
	stopped := false
	for _, event := range events {
		if strings.EqualFold(event.Event, "UserPromptSubmit") && event.RecordedNano > promptNano {
			options.BeforePromptNano = event.RecordedNano
			break
		}
	}
	if active := events[latestPromptIndex(events):]; len(active) > 0 && active[0].RecordedNano == promptNano {
		options.Events = openEvents(active, policy)
		for _, event := range options.Events {
			if strings.EqualFold(event.Event, "Stop") {
				options.AssistantResponse, options.AssistantSource = event.Content.TextSource(event.Payload, "assistant_response", "assistantResponse")
				stopped = true
			}
		}
	}
	return stopped
}

func exportTurn(cfg kiroconfig.Config, turn model.Turn, found privacy.TurnFindings, httpClient *http.Client) error {
	spans := (semantic.Builder{ScopeName: "gtrace-kiro-collector", ScopeVersion: buildinfo.Version}).Build(turn)
	found.Attach(spans)
	if len(spans) == 0 {
		return nil
	}
	manager := state.Manager{Root: filepath.Join(cfg.StateDir, "uploads"), StaleAfter: 10 * time.Minute}
	claim, err := manager.Claim(turn.SessionID, turn.TurnID, fingerprint(turn))
	if errors.Is(err, state.ErrAlreadyCompleted) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("claim Kiro turn: %w", err)
	}
	if claim == nil {
		return errors.New("Kiro turn upload is already in progress")
	}
	completed := false
	defer func() {
		if !completed {
			_ = claim.Release()
		}
	}()
	// A concurrent worker can complete between Claim's initial check and lock acquisition.
	if done, err := manager.Completed(turn.SessionID, turn.TurnID); err != nil || done {
		return err
	}
	uploader := transport.Client{Config: cfg.Transport, HTTPClient: httpClient}
	if !claim.SignalWasUploaded("traces") {
		payload := proto.EncodeExportTraceServiceRequest(otlp.SpansToProtoRequest(spans))
		result, uploadErr := uploader.Upload("traces", payload)
		if uploadErr != nil {
			return uploadErr
		}
		if err := claim.MarkSignalUploaded("traces", map[string]any{"status": result.StatusCode, "bytes": len(payload)}); err != nil {
			return err
		}
		appendLog(cfg, hooklog.UploadedSpans, map[string]any{"status": result.StatusCode, "spans": len(spans)})
	}
	required := []string{"traces"}
	builtMetrics := metrics.Build(spans)
	hasMetricsEndpoint := cfg.Transport.MetricsURL != "" || cfg.Transport.Endpoint != ""
	if len(builtMetrics) > 0 && hasMetricsEndpoint {
		required = append(required, "metrics")
		if !claim.SignalWasUploaded("metrics") {
			payload := proto.EncodeExportMetricsServiceRequest(otlp.MetricsToProtoRequest(builtMetrics))
			result, uploadErr := uploader.Upload("metrics", payload)
			if uploadErr != nil {
				return uploadErr
			}
			if err := claim.MarkSignalUploaded("metrics", map[string]any{"status": result.StatusCode, "bytes": len(payload)}); err != nil {
				return err
			}
			appendLog(cfg, hooklog.UploadedMetrics, map[string]any{"status": result.StatusCode, "metrics": len(builtMetrics)})
		}
	}
	if err := claim.Complete(required...); err != nil {
		return err
	}
	completed = true
	appendLog(cfg, "turn uploaded", map[string]any{"session_id_hash": shortHash(turn.SessionID), "turn_id_hash": shortHash(turn.TurnID)})
	return nil
}

func payloadForStorage(payload map[string]any, cfg kiroconfig.Config) map[string]any {
	metadataKeys := []string{
		"hook_event_name", "hookEventName", "session_id", "sessionId", "cwd", "tool_name", "toolName",
		"tool_use_id", "toolUseId", "tool_call_id", "toolCallId", "version", "kiro_version", "is_error", "isError",
	}
	out := map[string]any{}
	for _, key := range metadataKeys {
		if value := payload[key]; value != nil {
			out[key] = privacy.Sanitize(value, cfg.MaxChars)
		}
	}

	return out
}

var journalFields = map[string]privacy.Field{
	"prompt":             {Category: privacy.UserInput, Path: privacy.InputText},
	"assistant_response": {Category: privacy.AssistantOutput, Path: privacy.OutputText},
	"assistantResponse":  {Category: privacy.AssistantOutput, Path: privacy.OutputText},
	"tool_input":         {Category: privacy.ToolArguments, Path: privacy.Arguments},
	"toolInput":          {Category: privacy.ToolArguments, Path: privacy.Arguments},
	"tool_response":      {Category: privacy.ToolResults, Path: privacy.Result},
	"toolResponse":       {Category: privacy.ToolResults, Path: privacy.Result},
	"tool_output":        {Category: privacy.ToolResults, Path: privacy.Result},
	"toolOutput":         {Category: privacy.ToolResults, Path: privacy.Result},
}

func openEvents(events []kiroparse.JournalEvent, policy privacy.Collector) []kiroparse.JournalEvent {
	out := append([]kiroparse.JournalEvent(nil), events...)
	for i := range out {
		event := &out[i]
		event.Content = policy.OpenJournal(event.Content, event.Payload, journalFields)
		event.Payload = event.Content.Payload(event.Payload, journalFields)
	}
	return out
}

func readPayload(reader io.Reader) (map[string]any, error) {
	var value map[string]any
	if err := json.NewDecoder(io.LimitReader(reader, 4*1024*1024)).Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

func appendJournal(path string, event kiroparse.JournalEvent) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(file).Encode(event)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func readJournal(path string) ([]kiroparse.JournalEvent, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	events := make([]kiroparse.JournalEvent, 0)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var event kiroparse.JournalEvent
		if json.Unmarshal(scanner.Bytes(), &event) == nil {
			events = append(events, event)
		}
	}
	return events, scanner.Err()
}

func latestPromptIndex(events []kiroparse.JournalEvent) int {
	for index := len(events) - 1; index >= 0; index-- {
		if strings.EqualFold(events[index].Event, "UserPromptSubmit") {
			return index
		}
	}
	return 0
}

func resetJournal(path string, prompt kiroparse.JournalEvent) error {
	events, err := readJournal(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".journal-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	encoder := json.NewEncoder(file)
	cutoff := prompt.RecordedNano - int64(recoveryWait)
	for _, event := range events {
		if strings.EqualFold(event.Event, "UserPromptSubmit") && event.RecordedNano >= cutoff {
			// Keep only the timing boundary for pending workers from earlier prompts.
			event.Payload = nil
			if err := encoder.Encode(event); err != nil {
				return err
			}
		}
	}
	if err := encoder.Encode(prompt); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func journalPath(stateDir, sessionID string) string {
	return filepath.Join(stateDir, "journal", derivedID("kiro", sessionID)+".jsonl")
}

func readQueue(path string) (queuedTurn, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return queuedTurn{}, err
	}
	var value queuedTurn
	err = json.Unmarshal(body, &value)
	return value, err
}

func writeQueue(path string, value queuedTurn) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	body = append(body, '\n')
	temp := path + ".tmp"
	if err := os.WriteFile(temp, body, 0o600); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

func acquireLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(time.Second)
	for {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(file, "%d\n", os.Getpid())
			return file, nil
		}
		if errors.Is(err, os.ErrExist) && !activeLock(path, queueLockTTL) {
			continue
		}
		if !errors.Is(err, os.ErrExist) || time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func activeLock(path string, staleAfter time.Duration) bool {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	if staleAfter > 0 && time.Since(info.ModTime()) > staleAfter {
		removeErr := os.Remove(path)
		if removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func releaseLock(file *os.File) {
	if file == nil {
		return
	}
	path := file.Name()
	_ = file.Close()
	_ = os.Remove(path)
}

func appendLog(cfg kiroconfig.Config, message string, extra map[string]any) {
	_ = hooklog.Append(cfg.LogFile, message, extra)
}

func fingerprint(value model.Turn) string {
	body, _ := json.Marshal(value)
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func derivedID(values ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(values, "\x00")))
	return hex.EncodeToString(sum[:12])
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:6])
}

func stringValue(value map[string]any, keys ...string) string {
	for _, key := range keys {
		if text, ok := value[key].(string); ok && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
