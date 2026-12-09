package hook

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	kiroconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/kiro/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

func TestProcessQueueUploadsKiroTurn(t *testing.T) {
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
	writeSession(t, cfg.SessionDir, "session-1", "/workspace", "hello", "world")
	payloads := []struct {
		event   string
		payload map[string]any
	}{
		{"UserPromptSubmit", map[string]any{"session_id": "session-1", "cwd": "/workspace", "prompt": "hello"}},
		{"Stop", map[string]any{"session_id": "session-1", "cwd": "/workspace", "assistant_response": "world"}},
	}
	var queuePath string
	for _, item := range payloads {
		queuePath = recordTestHook(t, item.event, item.payload, cfg)
	}
	if err := ProcessQueue(queuePath, RunOptions{Config: &cfg, HTTPClient: server.Client(), SkipWait: true}); err != nil {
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
	writeSession(t, cfg.SessionDir, "session-2", "/workspace", "hello", "world")
	recordTestHook(t, "UserPromptSubmit", map[string]any{"session_id": "session-2", "cwd": "/workspace", "prompt": "hello"}, cfg)
	queuePath := recordTestHook(t, "Stop", map[string]any{"session_id": "session-2", "cwd": "/workspace", "assistant_response": "world"}, cfg)
	options := RunOptions{Config: &cfg, HTTPClient: server.Client(), SkipWait: true}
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

func TestModernHookQueuesRecoverConsecutiveAndCancelledTurns(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	path := filepath.Join(home, "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", path)
	if err := os.WriteFile(path, []byte(`{"privacy":{"agents":{"kiro":{"rules":[
		{"id":"modern-prompt","pattern":"repeat this question","action":"replace","replacement":"configured prompt","riskType":"fixture_prompt"}
	]}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	requests := map[string]int{}
	var traces [][]otlp.Span
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		mu.Lock()
		requests[request.URL.Path]++
		defer mu.Unlock()
		if request.URL.Path == "/v1/traces" {
			reader, err := gzip.NewReader(request.Body)
			if err != nil {
				t.Error(err)
				response.WriteHeader(http.StatusBadRequest)
				return
			}
			defer reader.Close()
			body, err := io.ReadAll(reader)
			if err != nil {
				t.Error(err)
				response.WriteHeader(http.StatusBadRequest)
				return
			}
			decoded, err := proto.DecodeExportTraceServiceRequest(body)
			if err != nil || len(decoded.ResourceSpans) != 1 || len(decoded.ResourceSpans[0].ScopeSpans) != 1 {
				t.Errorf("unexpected trace payload: %+v, %v", decoded, err)
				response.WriteHeader(http.StatusBadRequest)
				return
			}
			traces = append(traces, decoded.ResourceSpans[0].ScopeSpans[0].Spans)
		}
		response.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	cfg := testConfig(t, server.URL)
	sessionID := "sess_modern"
	directory := filepath.Join(cfg.SessionDir, "workspace-hash", sessionID)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(directory, "session.json"), map[string]any{"id": sessionID, "modelId": "auto"})
	journal := filepath.Join(directory, "messages.jsonl")
	payload := map[string]any{"session_id": sessionID, "cwd": "/workspace", "prompt": "repeat this question"}
	options := RunOptions{Config: &cfg, HTTPClient: server.Client(), SkipWait: true}
	firstRecovery := recordTestHook(t, "UserPromptSubmit", payload, cfg)
	queueBody, err := os.ReadFile(firstRecovery)
	if err != nil || strings.Contains(string(queueBody), "repeat this question") || !strings.Contains(string(queueBody), "configured prompt") {
		t.Fatalf("modern prompt was not filtered before queuing: %v", err)
	}
	appendModernRecords(t, journal, modernHookRecords("first", time.Now(), false))
	firstStop := recordTestHook(t, "Stop", payload, cfg)
	for _, queue := range []string{firstStop, firstRecovery} {
		if err := ProcessQueue(queue, options); err != nil {
			t.Fatal(err)
		}
	}
	secondRecovery := recordTestHook(t, "UserPromptSubmit", payload, cfg)
	secondRecords := modernHookRecords("second", time.Now(), false)
	secondStop := recordTestHook(t, "Stop", payload, cfg)
	// At Stop, only the first completed turn is visible to the connector.
	if err := ProcessQueue(secondStop, options); err != nil {
		t.Fatal(err)
	}
	appendModernRecords(t, journal, secondRecords)
	if err := ProcessQueue(secondRecovery, options); err != nil {
		t.Fatal(err)
	}
	cancelRecovery := recordTestHook(t, "UserPromptSubmit", payload, cfg)
	appendModernRecords(t, journal, modernHookRecords("cancelled", time.Now(), true))
	// A subsequent prompt may replace the hook journal before the worker wakes.
	recordTestHook(t, "UserPromptSubmit", payload, cfg)
	if err := ProcessQueue(cancelRecovery, options); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests["/v1/traces"] != 3 || requests["/v1/metrics"] != 3 || len(traces) != 3 {
		t.Fatalf("unexpected modern Kiro upload requests: %#v, traces=%d", requests, len(traces))
	}
	for i, want := range []string{"request-first", "request-second", "request-cancelled"} {
		spans := traces[i]
		if len(spans) < 2 || traceString(spans[1], "request_id") != want {
			t.Fatalf("trace %d did not carry request %q: %#v", i, want, spans)
		}
		root := spans[0]
		if preview := traceString(root, "input_preview"); preview != "configured prompt" || traceString(root, "gtrace.risk.findings") == "" {
			t.Fatalf("modern replay missed the filtered prompt or its finding: %q", preview)
		}
		credit := traceAttribute(root, "gen_ai.usage.credit").DoubleValue
		status := traceString(root, "final_status")
		if i == 2 {
			if status != "cancelled" || credit != nil || root.EndTimeUnixNano <= root.StartTimeUnixNano {
				t.Fatalf("cancelled turn has unexpected status, credits, or duration: %#v", root)
			}
		} else if status != "completed" || credit == nil || *credit != 0.45 {
			t.Fatalf("completed turn did not preserve credits: %#v", root)
		}
	}
	log, err := os.ReadFile(cfg.LogFile)
	if err != nil || strings.Count(string(log), "turn uploaded") != 3 {
		t.Fatalf("expected one success log per actual upload: %s, %v", log, err)
	}
}

func traceString(span otlp.Span, key string) string {
	if value := traceAttribute(span, key).StringValue; value != nil {
		return *value
	}
	return ""
}

func traceAttribute(span otlp.Span, key string) otlp.AnyValue {
	for _, attribute := range span.Attributes {
		if attribute.Key == key {
			return attribute.Value
		}
	}
	return otlp.AnyValue{}
}

func recordTestHook(t *testing.T, event string, payload map[string]any, cfg kiroconfig.Config) string {
	t.Helper()
	queue, err := recordHook(event, payload, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return queue
}

func TestPayloadForStorageHonorsCaptureModeAndRedactsSecrets(t *testing.T) {
	payload := map[string]any{
		"session_id": "session-3", "cwd": "/workspace", "prompt": "secret prompt",
		"tool_input": map[string]any{"X-Token": "agent_secret", "command": "go test ./..."},
	}
	storage := func(mode string) map[string]any {
		cfg := kiroconfig.Config{CaptureContent: mode, MaxChars: 20_000}
		content := privacy.NewCollector("kiro", mode, cfg.MaxChars).ProtectJournal(payload, journalFields)
		return content.Payload(payloadForStorage(payload, cfg), journalFields)
	}
	disabled := storage("none")
	if disabled["session_id"] != "session-3" || disabled["prompt"] != nil || disabled["tool_input"] != nil {
		t.Fatalf("capture=none retained content or removed identity: %#v", disabled)
	}
	enabled := storage("preview")
	toolInput := enabled["tool_input"].(map[string]any)
	if toolInput["X-Token"] != "[REDACTED]" || toolInput["command"] != "go test ./..." {
		t.Fatalf("tool input was not sanitized: %#v", toolInput)
	}
}

func testConfig(t *testing.T, endpoint string) kiroconfig.Config {
	t.Helper()
	root := t.TempDir()
	sessionDir := filepath.Join(root, "sessions")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return kiroconfig.Config{
		Enabled: true, CaptureContent: "preview", MaxChars: 20_000,
		StateDir: filepath.Join(root, "state"), SessionDir: sessionDir, LogFile: filepath.Join(root, "gtrace-hooks.json"),
		ResourceAttributes: map[string]any{"service.name": "gtrace-kiro"},
		Transport:          transport.Config{Endpoint: endpoint, TracePath: "v1/traces", MetricsPath: "v1/metrics", Timeout: time.Second},
	}
}

func writeSession(t *testing.T, sessionDir, sessionID, cwd, prompt, response string) {
	t.Helper()
	end := time.Now().UTC()
	sidecar := map[string]any{
		"session_id": sessionID, "cwd": cwd, "updated_at": end.Format(time.RFC3339Nano),
		"session_state": map[string]any{
			"rts_model_state": map[string]any{"model_info": map[string]any{"model_id": "claude-sonnet-4"}},
			"conversation_metadata": map[string]any{"user_turn_metadatas": []any{map[string]any{
				"end_reason": "UserTurnEnd", "end_timestamp": end.Format(time.RFC3339Nano), "turn_duration": map[string]any{"secs": float64(1)},
				"input_token_count": float64(4), "output_token_count": float64(2), "message_ids": []any{"message-1"},
			}}},
		},
	}
	writeJSONFile(t, filepath.Join(sessionDir, sessionID+".json"), sidecar)
	file, err := os.Create(filepath.Join(sessionDir, sessionID+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(file)
	for _, value := range []map[string]any{
		{"kind": "Prompt", "data": map[string]any{"content": []any{map[string]any{"kind": "text", "data": prompt}}}},
		{"kind": "AssistantMessage", "data": map[string]any{"message_id": "message-1", "content": []any{map[string]any{"kind": "text", "data": response}}}},
	} {
		if err := encoder.Encode(value); err != nil {
			_ = file.Close()
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func appendModernRecords(t *testing.T, journal string, records []map[string]any) {
	t.Helper()
	file, err := os.OpenFile(journal, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(file)
	for _, record := range records {
		if err := encoder.Encode(record); err != nil {
			_ = file.Close()
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func modernHookRecords(id string, end time.Time, cancelled bool) []map[string]any {
	record := func(offset time.Duration, kind string, payload map[string]any) map[string]any {
		payload["type"] = kind
		return map[string]any{"id": id + "-" + kind, "timestamp": end.Add(offset).Format(time.RFC3339Nano), "payload": payload}
	}
	status, reason := "success", "end_turn"
	credits := []any{map[string]any{"usage": 0.45, "unit": "credit"}}
	if cancelled {
		status, reason = "aborted", "cancelled"
		credits = []any{}
	}
	return []map[string]any{
		record(-4*time.Nanosecond, "user", map[string]any{"content": "repeat this question"}),
		record(-3*time.Nanosecond, "turn_start", map[string]any{"executionId": id}),
		record(-time.Nanosecond, "usage_summary", map[string]any{"executionId": id, "status": status, "requestIds": []string{"request-" + id}, "promptTurnSummaries": credits}),
		record(0, "turn_end", map[string]any{"executionId": id, "stopReason": reason}),
	}
}

func writeJSONFile(t *testing.T, path string, value any) {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}
