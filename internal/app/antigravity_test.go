package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/antigravity"
	claudeconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/config"
	claudehook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/hook"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
	telemetryinstall "github.com/GuanceCloud/obs-agent-connector/internal/install"
)

func TestAntigravityLifecycle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", filepath.Join(home, "connector.json"))
	executable := filepath.Join(home, "first connector.exe")
	previous := currentExecutable
	currentExecutable = func() (string, error) { return executable, nil }
	t.Cleanup(func() { currentExecutable = previous })
	hookFile := antigravity.HooksPath(home)
	config := agentfiles.ConfigPath(home, "antigravity")

	var requests atomic.Int64
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	runInstall := func() {
		t.Helper()
		if err := install([]string{"antigravity", "--yes", "--endpoint", receiver.URL,
			"--x-token", "agent_fixture", "--tag", "env=fixture", "--capture-content", "none"}); err != nil {
			t.Fatal(err)
		}
	}
	readFile := func(path string) []byte {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}

	runInstall()
	firstHook := readFile(hookFile)
	if !bytes.Contains(firstHook, []byte("first connector.exe")) || !bytes.Contains(firstHook, []byte("hook antigravity Stop")) {
		t.Fatal("install did not register the current executable")
	}
	hooks, err := antigravity.ReadHookSettings(hookFile)
	if err != nil {
		t.Fatal(err)
	}
	hooks["orca-status"] = json.RawMessage(`{"Stop":[{"command":"user status"}]}`)
	body, err := json.Marshal(hooks)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	settings := json.RawMessage(`{"enabled":true,"endpoint":"` + receiver.URL + `","headers":{"X-Token":"agent_fixture"},"resourceAttributes":{"env":"fixture"},"captureContent":"none","privacy":{"custom":"keep"}}
`)
	if err := os.WriteFile(config, settings, 0o600); err != nil {
		t.Fatal(err)
	}
	executable = filepath.Join(home, "updated connector.exe")
	if err := update([]string{"antigravity", "--no-config", "--yes"}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readFile(config), settings) {
		t.Fatal("update rewrote the Agent configuration")
	}
	installedHooks := readFile(hookFile)
	if !bytes.Contains(installedHooks, []byte("updated connector.exe")) || bytes.Contains(installedHooks, []byte("first connector.exe")) {
		t.Fatal("update did not refresh the runtime path")
	}
	if !bytes.Contains(installedHooks, []byte("user status")) {
		t.Fatal("update dropped the user's hook")
	}

	for _, operation := range []struct {
		run  func([]string) error
		want bool
	}{{disable, false}, {enable, true}} {
		if err := operation.run([]string{"antigravity"}); err != nil {
			t.Fatal(err)
		}
		got, found, err := readJSONBoolPath(config, []string{"enabled"})
		if err != nil || !found || got != operation.want || !bytes.Equal(readFile(hookFile), installedHooks) {
			t.Fatalf("toggle modified the wrong files or value: enabled=%v found=%v error=%v", got, found, err)
		}
	}

	t.Setenv("ANTIGRAVITY_OTEL_ENABLED", "true")
	t.Setenv("ANTIGRAVITY_OTEL_EXPORTER_OTLP_HEADERS", "Authorization=fixture-private-status-marker")
	snapshots := make(map[string]os.FileInfo)
	for _, path := range []string{hookFile, config, home, filepath.Dir(hookFile), filepath.Dir(config)} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		snapshots[path] = info
	}
	enabledConfig := readFile(config)
	output := captureStdout(t, func() {
		if err := status([]string{"antigravity"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(output, "duplicate traces") || !strings.Contains(output, "ANTIGRAVITY_OTEL_ENABLED") ||
		!strings.Contains(output, "Installed: yes") || strings.Contains(output, "agent_fixture") ||
		strings.Contains(output, "fixture-private-status-marker") {
		t.Fatalf("unexpected status output: %s", output)
	}
	if requests.Load() != 0 || !bytes.Equal(readFile(config), enabledConfig) || !bytes.Equal(readFile(hookFile), installedHooks) {
		t.Fatal("status side effects were observed")
	}
	for path, before := range snapshots {
		after, err := os.Stat(path)
		if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
			t.Fatal("status changed a managed file or directory")
		}
	}

	if err := remove([]string{"antigravity", "--yes"}); err != nil {
		t.Fatal(err)
	}
	hooks, err = antigravity.ReadHookSettings(hookFile)
	if err != nil || len(hooks) != 1 || hooks["orca-status"] == nil || !bytes.Equal(enabledConfig, readFile(config)) {
		t.Fatal("default removal must keep the config and unrelated hooks")
	}
	runInstall()
	state := filepath.Join(filepath.Dir(config), "state")
	journal := filepath.Join(state, "journal")
	if err := os.MkdirAll(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(journal, strings.Repeat("a", 64)+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := remove([]string{"antigravity", "--yes", "--purge-config"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{config, state} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("purge left managed config or upload state")
		}
	}
	hooks, err = antigravity.ReadHookSettings(hookFile)
	if err != nil || len(hooks) != 1 || hooks["orca-status"] == nil {
		t.Fatal("purge changed unrelated hooks")
	}
}

func TestAntigravityPurgePreservesClaudeReplay(t *testing.T) {
	home := t.TempDir()
	isolateUninstall(t, home, filepath.Join(home, "connector"))
	var traces, metrics atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			traces.Add(1)
		case "/v1/metrics":
			metrics.Add(1)
		default:
			t.Error("unexpected path")
		}
	}))
	defer server.Close()
	shared := filepath.Join(home, "shared")
	transcript := filepath.Join(home, "claude.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","uuid":"turn-1","timestamp":"2026-06-16T01:00:00Z","message":{"content":"fixture"}}
{"type":"assistant","timestamp":"2026-06-16T01:00:01Z","message":{"id":"msg-1","model":"test","stop_reason":"end_turn","content":[{"type":"text","text":"answer"}],"usage":{"input_tokens":4,"output_tokens":5}}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := claudehook.RunOptions{
		Config: &claudeconfig.Config{Enabled: true, StateDir: shared, HookLogFile: filepath.Join(home, "claude.log"), CaptureContent: "none",
			Transport: transport.Config{Endpoint: server.URL, TracePath: "v1/traces", MetricsPath: "v1/metrics", Timeout: time.Second}},
		Payload: map[string]any{"session_id": "sibling", "transcript_path": transcript, "hook_event_name": "Stop"}, SkipWait: true,
	}
	replay := func() {
		t.Helper()
		if err := claudehook.RunWithOptions(opts); err != nil {
			t.Fatal(err)
		}
		if traces.Load() != 1 || metrics.Load() != 1 {
			t.Errorf("Claude requests: traces=%d metrics=%d, want one each", traces.Load(), metrics.Load())
		}
	}
	replay()
	replay()
	files, err := filepath.Glob(filepath.Join(shared, "uploads", "*", "*.json"))
	if err != nil || len(files) != 3 {
		t.Fatalf("Claude ledger: %d markers, %v", len(files), err)
	}
	before := map[string][]byte{}
	for _, file := range files {
		before[file], err = os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := install([]string{"antigravity", "--yes", "--endpoint", server.URL, "--x-token", "agent_fixture"}); err != nil {
		t.Fatal(err)
	}
	config := agentfiles.ConfigPath(home, "antigravity")
	if err := os.WriteFile(config, []byte(`{"state_dir":"~/shared","enabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var id string
	input, _ := json.Marshal(map[string]any{"conversationId": "fixture", "transcriptPath": filepath.Join(home, "fixture.jsonl"), "terminationReason": "NO_TOOL_CALL"})
	antigravity.RunCLIWithOptions([]string{"Stop"}, antigravity.RunOptions{Input: bytes.NewReader(input), Output: &bytes.Buffer{}, StartWorker: func(_, job string) error { id = job; return nil }})
	if id == "" {
		t.Fatal("missing Antigravity job")
	}
	cfg, err := antigravity.ResolveConfig(antigravity.ConfigOptions{Home: home})
	if err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(cfg.StateDir, "queue", id)
	if err := remove([]string{"antigravity", "--yes"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(job); err != nil {
		t.Fatal("ordinary remove lost Antigravity state")
	}
	if err := telemetryinstall.InstallAntigravity(telemetryinstall.CodexOptions{Home: home, SourceExecutable: filepath.Join(home, "connector"), NoConfig: true}); err != nil {
		t.Fatal(err)
	}
	if err := remove([]string{"antigravity", "--purge-config", "--yes"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(job); !errors.Is(err, os.ErrNotExist) {
		t.Error("purge left Antigravity job")
	}
	for file, want := range before {
		if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, want) {
			t.Errorf("purge changed Claude %s", filepath.Base(file))
		}
	}
	replay()
}
