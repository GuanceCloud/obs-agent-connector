package antigravity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/hooklog"
)

var fixtureTime = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

const fixtureSession = "fixture-conversation"

func TestMain(m *testing.M) {
	// Re-exec this test binary to exercise the detached worker in isolation.
	if len(os.Args) >= 3 && os.Args[1] == "hook" && os.Args[2] == agentName {
		os.Exit(RunCLI(os.Args[3:]))
	}
	os.Exit(m.Run())
}

type harness struct {
	options ConfigOptions
	config  Config
	store   localStore
	home    string
	surface *surfaceProbe
}

func newHarness(t *testing.T, endpoint string, overrides map[string]any) harness {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", "")
	root := filepath.Join(t.TempDir(), "managed")
	values := map[string]any{"enabled": true, "endpoint": endpoint}
	for key, value := range overrides {
		values[key] = value
	}
	writeJSONFixture(t, filepath.Join(root, agentfiles.ConfigFileName), values)
	options := ConfigOptions{Home: home, ConfigRoot: root}
	cfg, err := ResolveConfig(options)
	if err != nil {
		t.Fatal(err)
	}
	return harness{options: options, config: cfg, store: localStore{root: cfg.StateDir}, home: home}
}

func writeJSONFixture(t *testing.T, path string, value any) {
	t.Helper()
	writeFixture(t, path, marshalFixture(t, value))
}

func marshalFixture(t *testing.T, value any) []byte {
	t.Helper()
	content, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func writeFixture(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func useFixture(t *testing.T, fixture, surface string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("testdata", fixture+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), surface, "transcript.jsonl")
	writeFixture(t, path, content)
	return path
}

func requestFixture(path, event string, fields map[string]any) map[string]any {
	request := map[string]any{
		"conversationId": fixtureSession, "transcriptPath": path, "hookEventName": event,
		"cwd": "/workspace/fixture", "workspacePaths": []string{"/workspace/fixture"},
		"artifactDirectoryPath": "/workspace/synthetic-artifacts",
	}
	for key, value := range fields {
		request[key] = value
	}
	return request
}

func (h harness) hook(t *testing.T, path, event string, ms int, fields map[string]any, args ...string) string {
	t.Helper()
	id, output, status, err := h.invoke(path, event, ms, fields, args...)
	want := "{}"
	if event == preToolUse {
		want = `{"decision":"allow"}`
	}
	if err != nil || status != 0 || output != want {
		t.Fatalf("hook %s: status %d, output %q, error %v", event, status, output, err)
	}
	return id
}

func (h harness) invoke(path, event string, ms int, fields map[string]any, args ...string) (id, stdout string, status int, err error) {
	request, err := json.Marshal(requestFixture(path, event, fields))
	if err != nil {
		return "", "", 0, err
	}
	var output bytes.Buffer
	status = RunCLIWithOptions(args, RunOptions{
		ConfigOptions: h.options,
		Input:         bytes.NewReader(request),
		Output:        &output,
		Now:           func() time.Time { return fixtureTime.Add(time.Duration(ms) * time.Millisecond) },
		surfaceProbe:  h.surface,
		StartWorker: func(root, queueID string) error {
			if root != h.config.root {
				return fmt.Errorf("wrong worker config root")
			}
			id = queueID
			return nil
		},
	})
	return id, output.String(), status, nil
}

func (h harness) stop(t *testing.T, path string, ms int, reason string) string {
	t.Helper()
	id := h.hook(t, path, stop, ms, map[string]any{"terminationReason": reason, "fullyIdle": true})
	if id == "" {
		t.Fatal("Stop did not enqueue a worker")
	}
	return id
}

func TestConfigAndFailOpen(t *testing.T) {
	h := newHarness(t, "", map[string]any{"enabled": false})
	configPath := filepath.Join(h.config.root, agentfiles.ConfigFileName)
	instrumented := &countReader{}
	for _, test := range []struct {
		name, config string
		read         bool
	}{
		{"disabled", `{"enabled":false}`, false},
		{"missing", "", false},
		{"malformed config", `{"enabled": true, "endpoint":`, false},
		{"wrong config type", `{"enabled":"true"}`, false},
		{"malformed stdin", `{"enabled": true}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.config == "" {
				_ = os.Remove(configPath)
			} else {
				writeFixture(t, configPath, []byte(test.config))
			}
			var stdout bytes.Buffer
			instrumented.read = false
			status := RunCLIWithOptions([]string{stop}, RunOptions{ConfigOptions: h.options, Input: instrumented, Output: &stdout})
			if status != 0 || stdout.String() != "{}" || instrumented.read != test.read {
				t.Fatalf("status=%d stdout=%q read=%v", status, stdout.String(), instrumented.read)
			}
			if _, err := os.Stat(h.config.StateDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("created state for invalid or disabled hook: %v", err)
			}
			if test.name == "disabled" {
				if _, err := os.Stat(h.config.LogFile); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("disabled hook created a log or could not check its absence: %v", err)
				}
			}
		})
	}
}

type countReader struct{ read bool }

func (r *countReader) Read([]byte) (int, error) {
	r.read = true
	return 0, io.ErrUnexpectedEOF
}

func TestDefaultConfigAndGTracePaths(t *testing.T) {
	h := newHarness(t, "", nil)
	configPath := agentfiles.ConfigPath(h.home, agentName)
	writeJSONFixture(t, configPath, map[string]any{
		"endpoint": "https://collector.invalid/", "headers": map[string]string{"X-Token": "fixture-config-token"},
		"trace_path": "/v1/write/otel-llm", "capture_content": "full", "maxChars": 1259,
		"stateDir": "~/fixture-state", "resourceAttributes": map[string]any{"agent_name": "Fixture Agent", "agent_runtime": "unrelated"},
	})
	cfg, err := ResolveConfig(ConfigOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || cfg.Transport.Endpoint != "https://collector.invalid" ||
		cfg.Transport.TracePath != "/v1/write/otel-llm" || cfg.Transport.MetricsPath != "v1/write/otel-metrics" ||
		cfg.Transport.Headers["X-Token"] != "fixture-config-token" || cfg.Resource["agent_name"] != "Fixture Agent" ||
		cfg.Resource["agent_runtime"] != agentName || cfg.StateDir != filepath.Join(h.home, "fixture-state", privateStateDir) ||
		cfg.CaptureContent != "full" || cfg.MaxChars != 1259 {
		t.Fatal("managed config or GTrace defaults did not resolve")
	}
}

func TestHookRoutingAndInputValidation(t *testing.T) {
	h := newHarness(t, "", nil)
	path := useFixture(t, "single-turn", "antigravity")
	h.hook(t, path, "", 100, map[string]any{
		"initialNumSteps": 1, "modelName": "gemini-4-neon-high", "lastUserInput": "What is two plus two?",
	}, "--event", preInvocation)
	h.hook(t, path, "", 300, nil, postInvocation)
	h.hook(t, path, preToolUse, 350, map[string]any{"toolCall": map[string]any{"id": "fixture-id", "name": "read_file"}, "stepIdx": 2})
	h.hook(t, path, postToolUse, 400, map[string]any{"toolCall": map[string]any{"id": "fixture-id", "name": "read_file"}, "stepIdx": 2})
	h.stop(t, path, 500, "NO_TOOL_CALL")
	events, err := h.store.events(fixtureSession, path)
	if err != nil || len(events) != 5 {
		t.Fatalf("events=%d error=%v", len(events), err)
	}
	for i, name := range []string{preInvocation, postInvocation, preToolUse, postToolUse, stop} {
		if events[i].Event != name {
			t.Fatalf("event %d = %s", i, events[i].Event)
		}
	}
	if events[0].Prompt == "" || events[0].Model != "gemini-4-neon-high" || events[2].Step != 2 ||
		events[4].FullyIdle == nil || !*events[4].FullyIdle {
		t.Fatal("protojson metadata did not reach the journal")
	}
	for _, invalid := range []string{
		`{"hookEventName":"Stop","conversationId":""}`,
		`{"hookEventName":"Stop","conversationId":"fixture","transcriptPath":"relative.jsonl"}`,
		`{"hookEventName":"unknown","conversationId":"fixture"}`,
		`{"hookEventName":"PostInvocation","conversationId":"fixture","invocationNum":-1}`,
		`{"hookEventName":"PostInvocation","conversationId":"fixture"}{}`,
		strings.Repeat("a", maxHookBytes+1),
	} {
		var stdout bytes.Buffer
		if status := RunCLIWithOptions(nil, RunOptions{
			ConfigOptions: h.options, Input: strings.NewReader(invalid), Output: &stdout,
		}); status != 0 || stdout.String() != "{}" {
			t.Fatalf("invalid input: %d %q", status, stdout.String())
		}
	}
	for _, entry := range events {
		if entry.At == 0 {
			t.Fatal("missing event time")
		}
	}
}

func TestIdleEvidenceSurvivesJournalAndQueue(t *testing.T) {
	h := newHarness(t, "", nil)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	for i, idle := range []any{nil, false, true} {
		fields := map[string]any{"terminationReason": "NO_TOOL_CALL"}
		if idle != nil {
			fields["fullyIdle"] = idle
		}
		id := h.hook(t, path, stop, 500+i, fields)
		job, err := h.store.job(id)
		if err != nil {
			t.Fatal(err)
		}
		events, err := h.store.events(fixtureSession, path)
		if err != nil || len(events) != i+1 {
			t.Fatalf("expected %d journal records, got %d: %v", i+1, len(events), err)
		}
		for _, got := range []*bool{job.Event.FullyIdle, events[i].FullyIdle} {
			if idle == nil && got != nil || idle != nil && (got == nil || *got != idle) {
				t.Fatalf("persisted idle value differs from input %v", idle)
			}
		}
	}
}

func TestHookInvocationDiagnostics(t *testing.T) {
	const prompt = "A private fixture prompt"
	const token = "fixture-diagnostic-token"
	const command = "printf fixture-command-argument"
	h := newHarness(t, "", map[string]any{"headers": map[string]string{"X-Token": token}})
	path := useFixture(t, "single-turn", "antigravity-ide")
	input := map[string]any{
		"initialNumSteps": 1, "lastUserInput": prompt,
		"toolCall": map[string]any{"id": "fixture-tool-id", "name": "run_command", "args": map[string]any{"CommandLine": command}},
	}
	var want []diagnosticLogEntry
	for i, event := range []string{preInvocation, postInvocation, preToolUse, postToolUse, stop} {
		h.hook(t, path, event, 100*(i+1), input)
		want = append(want, diagnosticLogEntry{hooklog.HookInvoked, map[string]any{
			"event": event, "session_id_hash": digest(fixtureSession)[:12], "surface": "ide",
		}})
	}
	h.hook(t, "", postInvocation, 600, nil)
	want = append(want, diagnosticLogEntry{hooklog.HookInvoked, map[string]any{
		"event": postInvocation, "session_id_hash": digest(fixtureSession)[:12],
	}})
	assertDiagnosticLog(t, h.config.LogFile, want, path, h.home, fixtureSession, prompt, token, command, "/workspace/fixture", "/workspace/synthetic-artifacts")
}

type diagnosticLogEntry struct {
	Message string         `json:"message"`
	Extra   map[string]any `json:"extra"`
}

func assertDiagnosticLog(t *testing.T, path string, want []diagnosticLogEntry, privateValues ...string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, value := range privateValues {
		encoded := marshalFixture(t, value)
		if bytes.Contains(body, encoded[1:len(encoded)-1]) {
			t.Errorf("diagnostics exposed private fixture value %d", i)
		}
	}
	lines := bytes.Split(bytes.TrimSpace(body), []byte{'\n'})
	if len(lines) != len(want) {
		t.Fatalf("got %d diagnostic records, want %d", len(lines), len(want))
	}
	for i, line := range lines {
		var got diagnosticLogEntry
		if json.Unmarshal(line, &got) != nil {
			t.Fatalf("diagnostic record %d is invalid JSON", i)
		}
		if !bytes.Equal(marshalFixture(t, got), marshalFixture(t, want[i])) {
			t.Errorf("diagnostic record %d did not match the expected event and fields for %q", i, want[i].Message)
		}
	}
}

func TestJournalRetentionAndHashedPaths(t *testing.T) {
	h := newHarness(t, "", nil)
	store := h.store
	dir := filepath.Join(store.root, "journal")
	expired := filepath.Join(dir, digest("expired")+".jsonl")
	writeFixture(t, expired, []byte("{}\n"))
	old := time.Now().Add(-storeTTL - time.Hour)
	if err := os.Chtimes(expired, old, old); err != nil {
		t.Fatal(err)
	}
	event := journalEvent{Event: preToolUse, At: fixtureTime.UnixNano()}
	for i := range maxStateFiles + 3 {
		if _, err := store.ingest(hookInput{ConversationID: fmt.Sprintf("fixture-%d", i)}, event, false); err != nil {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != maxStateFiles {
		t.Fatalf("retained %d files: %v", len(files), err)
	}
	if _, err := os.Stat(expired); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired journal remains: %v", err)
	}
	rotated := store.journalPath("fixture-rotation")
	large := bytes.Repeat([]byte{'x'}, maxJournalBytes-1)
	large = append(large, '\n')
	writeFixture(t, rotated, large)
	if _, err := store.ingest(hookInput{ConversationID: "fixture-rotation"}, event, false); err != nil {
		t.Fatal(err)
	}
	entries, err := store.events("fixture-rotation", "")
	if err != nil || len(entries) != 1 || entries[0].Event != preToolUse {
		t.Fatalf("rotated journal records: %d, %v", len(entries), err)
	}
	if _, err := store.job("../outside.json"); !errors.Is(err, errQueue) {
		t.Fatalf("queue ID accepted traversal: %v", err)
	}
}

func TestPreToolUseAlwaysAllows(t *testing.T) {
	h := newHarness(t, "", nil)
	path := filepath.Join(h.config.root, agentfiles.ConfigFileName)
	payload := string(marshalFixture(t, requestFixture("", preToolUse, nil)))
	for _, tc := range []struct {
		name, config, body string
		args               []string
	}{
		{"enabled", `{"enabled":true}`, payload, []string{preToolUse}},
		{"body-only", `{"enabled":false}`, payload, nil},
		{"body-only missing config", "", payload, nil},
		{"body-only invalid payload", `{"enabled":true}`, `{"hookEventName":"PreToolUse","invocationNum":"bad"}`, nil},
		{"disabled", `{"enabled":false}`, "", []string{"--event", preToolUse}},
		{"missing", "", "", []string{preToolUse}},
		{"invalid config", `{"enabled":`, "", []string{preToolUse}},
		{"malformed stdin", `{"enabled":true}`, "{", []string{preToolUse}},
		{"journal failure", `{"enabled":true,"stateDir":"gtrace.json"}`, payload, []string{preToolUse}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.config == "" {
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			} else {
				writeFixture(t, path, []byte(tc.config))
			}
			var out bytes.Buffer
			status := RunCLIWithOptions(tc.args, RunOptions{
				ConfigOptions: h.options, Input: strings.NewReader(tc.body), Output: &out,
			})
			if status != 0 || out.String() != `{"decision":"allow"}` {
				t.Fatalf("status %d, response %q", status, out.String())
			}
		})
	}
}
