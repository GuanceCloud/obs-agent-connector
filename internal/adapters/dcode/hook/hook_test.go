package hook

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	dcodeconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/dcode/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

func TestProcessQueueUploadsDcodeTurn(t *testing.T) {
	var mu sync.Mutex
	requests := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		mu.Lock()
		requests[request.URL.Path]++
		mu.Unlock()
		response.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	cfg := testConfig(t, server.URL)
	transcript := writeDcodeTranscript(t, "session-1", "hello", "world")
	payloads := []struct {
		event   string
		payload map[string]any
	}{
		{"UserPromptSubmit", map[string]any{"session_id": "session-1", "prompt_id": "prompt-1", "cwd": "/workspace", "transcript_path": transcript, "prompt": "hello"}},
		{"Stop", map[string]any{"session_id": "session-1", "prompt_id": "prompt-1", "cwd": "/workspace", "transcript_path": transcript, "last_assistant_message": "world"}},
	}
	for _, item := range payloads {
		if err := RecordEvent(item.event, item.payload, cfg); err != nil {
			t.Fatal(err)
		}
	}
	queuePath, err := enqueueStop(payloads[1].payload, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := ProcessQueue(queuePath, RunOptions{Config: &cfg, HTTPClient: server.Client()}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests["/v1/traces"] != 1 || requests["/v1/metrics"] != 1 {
		t.Fatalf("unexpected upload requests: %#v", requests)
	}
	if _, err := os.Stat(queuePath); !os.IsNotExist(err) {
		t.Fatalf("completed queue file remains: %v", err)
	}
}

func TestProcessQueueRetriesOnlyFailedMetricsSignal(t *testing.T) {
	var mu sync.Mutex
	traceRequests := 0
	metricRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch request.URL.Path {
		case "/v1/traces":
			traceRequests++
			response.WriteHeader(http.StatusOK)
		case "/v1/metrics":
			metricRequests++
			if metricRequests == 1 {
				response.WriteHeader(http.StatusInternalServerError)
				return
			}
			response.WriteHeader(http.StatusOK)
		default:
			response.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	cfg := testConfig(t, server.URL)
	transcript := writeDcodeTranscript(t, "session-2", "hello", "world")
	for _, item := range []struct {
		event   string
		payload map[string]any
	}{
		{"UserPromptSubmit", map[string]any{"session_id": "session-2", "prompt_id": "prompt-2", "cwd": "/workspace", "transcript_path": transcript, "prompt": "hello"}},
		{"Stop", map[string]any{"session_id": "session-2", "prompt_id": "prompt-2", "cwd": "/workspace", "transcript_path": transcript, "last_assistant_message": "world"}},
	} {
		if err := RecordEvent(item.event, item.payload, cfg); err != nil {
			t.Fatal(err)
		}
	}
	stop := map[string]any{"session_id": "session-2", "prompt_id": "prompt-2", "cwd": "/workspace", "transcript_path": transcript, "last_assistant_message": "world"}
	queuePath, err := enqueueStop(stop, cfg)
	if err != nil {
		t.Fatal(err)
	}
	options := RunOptions{Config: &cfg, HTTPClient: server.Client()}
	if err := ProcessQueue(queuePath, options); err == nil {
		t.Fatal("expected the first metrics upload to fail")
	}
	queued, err := readQueue(queuePath)
	if err != nil || queued.Turn == nil {
		t.Fatalf("normalized turn was not persisted for retry: %#v err=%v", queued, err)
	}
	if err := ProcessQueue(queuePath, options); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if traceRequests != 1 || metricRequests != 2 {
		t.Fatalf("partial signal recovery failed: traces=%d metrics=%d", traceRequests, metricRequests)
	}
}

func TestProcessQueueUploadsFailedSessionEndWithoutStop(t *testing.T) {
	var mu sync.Mutex
	requests := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		mu.Lock()
		requests[request.URL.Path]++
		mu.Unlock()
		response.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	cfg := testConfig(t, server.URL)
	cfg.CaptureContent = "none"
	transcript := writeDcodeTranscript(t, "session-error", "hello", "")
	user := map[string]any{
		"session_id": "session-error", "prompt_id": "prompt-error", "cwd": "/workspace",
		"transcript_path": transcript, "prompt": "hello",
	}
	terminal := map[string]any{
		"session_id": "session-error", "prompt_id": "prompt-error", "cwd": "/workspace",
		"transcript_path": transcript, "reason": "other",
	}
	for _, item := range []struct {
		event   string
		payload map[string]any
	}{{"UserPromptSubmit", user}, {"SessionEnd", terminal}} {
		if err := RecordEvent(item.event, item.payload, cfg); err != nil {
			t.Fatal(err)
		}
	}
	queuePath, err := enqueueSessionEnd(terminal, cfg)
	if err != nil || queuePath == "" {
		t.Fatalf("failed SessionEnd was not queued: path=%q err=%v", queuePath, err)
	}
	if err := ProcessQueue(queuePath, RunOptions{Config: &cfg, HTTPClient: server.Client()}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests["/v1/traces"] != 1 || requests["/v1/metrics"] != 1 {
		t.Fatalf("unexpected failed SessionEnd uploads: %#v", requests)
	}
}

func TestSessionEndQueueRequiresFailureWithoutStop(t *testing.T) {
	cfg := testConfig(t, "https://example.invalid")
	transcript := writeDcodeTranscript(t, "session-terminal", "hello", "")
	base := map[string]any{
		"session_id": "session-terminal", "prompt_id": "prompt-terminal", "cwd": "/workspace",
		"transcript_path": transcript, "prompt": "hello",
	}
	if err := RecordEvent("UserPromptSubmit", base, cfg); err != nil {
		t.Fatal(err)
	}
	normal := map[string]any{
		"session_id": "session-terminal", "prompt_id": "prompt-terminal", "cwd": "/workspace",
		"transcript_path": transcript, "reason": "prompt_input_exit",
	}
	if path, err := enqueueSessionEnd(normal, cfg); err != nil || path != "" {
		t.Fatalf("normal SessionEnd without Stop must not be queued: path=%q err=%v", path, err)
	}
	stop := map[string]any{
		"session_id": "session-terminal", "prompt_id": "prompt-terminal", "cwd": "/workspace",
		"transcript_path": transcript,
	}
	if err := RecordEvent("Stop", stop, cfg); err != nil {
		t.Fatal(err)
	}
	failed := map[string]any{
		"session_id": "session-terminal", "prompt_id": "prompt-terminal", "cwd": "/workspace",
		"transcript_path": transcript, "reason": "other",
	}
	if err := RecordEvent("SessionEnd", failed, cfg); err != nil {
		t.Fatal(err)
	}
	if path, err := enqueueSessionEnd(failed, cfg); err != nil || path != "" {
		t.Fatalf("SessionEnd after Stop must not create a duplicate queue item: path=%q err=%v", path, err)
	}
}

func TestPayloadForStorageHonorsCaptureModeAndRedactsSecrets(t *testing.T) {
	payload := map[string]any{
		"session_id": "session-3", "prompt_id": "prompt-3", "cwd": "/workspace",
		"transcript_path": "/tmp/transcript.jsonl", "prompt": "secret prompt",
		"tool_input": map[string]any{"X-Token": "agent_secret", "command": "go test ./..."},
	}
	storage := func(mode string) map[string]any {
		cfg := dcodeconfig.Config{CaptureContent: mode, MaxChars: 20_000}
		content := privacy.NewCollector("dcode", mode, cfg.MaxChars).ProtectJournal(payload, journalFields)
		return content.Payload(payloadForStorage(payload, cfg), journalFields)
	}
	disabled := storage("none")
	if disabled["session_id"] != "session-3" || disabled["prompt_id"] != "prompt-3" || disabled["prompt"] != nil || disabled["tool_input"] != nil {
		t.Fatalf("capture=none retained content or removed identity: %#v", disabled)
	}
	enabled := storage("preview")
	toolInput := enabled["tool_input"].(map[string]any)
	if toolInput["X-Token"] != "[REDACTED]" || toolInput["command"] != "go test ./..." {
		t.Fatalf("tool input was not sanitized: %#v", toolInput)
	}
}

func testConfig(t *testing.T, endpoint string) dcodeconfig.Config {
	t.Helper()
	root := t.TempDir()
	return dcodeconfig.Config{
		Enabled: true, CaptureContent: "preview", MaxChars: 20_000,
		StateDir: filepath.Join(root, "state"), LogFile: filepath.Join(root, "gtrace-hooks.json"),
		ResourceAttributes: map[string]any{"service.name": "gtrace-dcode"},
		Transport:          transport.Config{Endpoint: endpoint, TracePath: "v1/traces", MetricsPath: "v1/metrics", Timeout: time.Second},
	}
}

func writeDcodeTranscript(t *testing.T, sessionID, prompt, response string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), sessionID+".jsonl")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(file)
	records := []map[string]any{
		{"schema_version": 1, "sequence": 0, "record_id": "user-1", "thread_id": sessionID, "role": "user", "message_id": "user-1", "content": prompt},
	}
	if response != "" {
		records = append(records, map[string]any{"schema_version": 1, "sequence": 1, "record_id": "assistant-1", "thread_id": sessionID, "role": "assistant", "message_id": "assistant-1", "content": response})
	}
	for index, value := range records {
		value["sequence"] = index
		if err := encoder.Encode(value); err != nil {
			_ = file.Close()
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPrivacyReplayScrubsLegacyNormalizedQueue(t *testing.T) {
	const marker = "synthetic stale content"
	var mu sync.Mutex
	requests := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reader io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer gz.Close()
			reader = gz
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		requests[r.URL.Path] = body
		mu.Unlock()
	}))
	defer server.Close()
	cfg := testConfig(t, server.URL)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	policy := filepath.Join(home, "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policy)
	if err := os.WriteFile(policy, []byte(`{"privacy":{"defaults":{"categories":{"userInput":false,"assistantOutput":false,"toolResults":false}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	queued := filepath.Join(home, "turn.json")
	turn := model.Turn{
		SessionID: "synthetic-session", TurnID: "synthetic-turn", FinalStatus: model.FinalStatusCompleted,
		StartUnixNano: 1_000_000_000, EndUnixNano: 2_000_000_000, InputLength: len(marker), InputPreview: marker,
		LLMCalls: []model.LLMCall{{CallID: "llm-1", Usage: model.Usage{InputTokens: 7}, InputMessages: marker,
			ExtraAttributes: map[string]any{"dcode.input.messages": marker, "input.source": "checkpoint"}}},
		ToolCalls: []model.ToolCall{{CallID: "tool-1", Name: "fixture", Result: marker, Reason: marker}},
	}
	if err := writeQueue(queued, queuedTurn{SessionID: turn.SessionID, TurnID: turn.TurnID, Turn: &turn}); err != nil {
		t.Fatal(err)
	}
	if err := ProcessQueue(queued, RunOptions{Config: &cfg, HTTPClient: server.Client()}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	trace, metrics := requests["/v1/traces"], requests["/v1/metrics"]
	if !bytes.Contains(trace, []byte(turn.SessionID)) || !bytes.Contains(trace, []byte("checkpoint")) ||
		!bytes.Contains(metrics, []byte("gen_ai.client.token.usage")) {
		t.Fatal("legacy queue retry lost trace metadata or token metrics")
	}
	if bytes.Contains(trace, []byte(marker)) || bytes.Contains(trace, []byte("dcode.input.messages")) ||
		bytes.Contains(metrics, []byte(marker)) {
		t.Fatal("legacy queued content was replayed")
	}
}
