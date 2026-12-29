package integration_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/antigravity"
	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	cursorconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/cursor/config"
	cursorhook "github.com/GuanceCloud/obs-agent-connector/internal/adapters/cursor/hook"
	"github.com/GuanceCloud/obs-agent-connector/internal/agent"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

const (
	scopeSession = "builtin-privacy-session"
	scopePrompt  = "synthetic-secret user"
	scopeReply   = "fixture-assistant-content"
	scopeResult  = "fixture-tool-result"
	scopeCommand = "fixture-tool-command"
	scopeTime    = int64(1791440460000)
)

var scopeFixtures = map[string]func(*builtinPrivacyRun){
	"antigravity": (*builtinPrivacyRun).antigravity,
	"codebuddy":   (*builtinPrivacyRun).codebuddy,
	"cursor":      (*builtinPrivacyRun).cursor,
	"dcode":       (*builtinPrivacyRun).dcode,
	"grok":        (*builtinPrivacyRun).grok,
	"devin":       (*builtinPrivacyRun).devin,
	"kiro":        (*builtinPrivacyRun).kiro,
	"qwenwork-cn": (*builtinPrivacyRun).qwenwork,
	"workbuddy":   (*builtinPrivacyRun).workbuddy,
}

func TestAllBuiltinRegistrationsHavePrivacyScenarios(t *testing.T) {
	// These targets exercise their product-specific boundaries in
	// TestClaudePrivacyOTLP, TestPrivacyOTLP, TestPrivacyNativeBridge, and
	// TestCopilotPrivacyOTLP (public embedded native-OTLP consumer).
	covered := []string{"claude", "claude-desktop", "codex", copilottarget.CLI, copilottarget.VSCode, "omp", "pi"}
	for name := range scopeFixtures {
		covered = append(covered, name)
	}
	slices.Sort(covered)
	if registered := agent.BuiltinNames(); !reflect.DeepEqual(registered, covered) {
		t.Fatalf("registered built-ins %v differ from privacy scenarios %v", registered, covered)
	}
}

func TestBuiltinCollectorPrivacyOTLP(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "obs-agent-connector")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.Command("go", "build", "-o", binary, "../../cmd/obs-agent-connector")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build connector: %v\n%s", err, out)
	}
	for _, name := range agent.BuiltinNames() {
		scenario := scopeFixtures[name]
		if scenario == nil {
			continue
		}
		t.Run(name, func(t *testing.T) {
			for _, policy := range []bool{false, true} {
				label := "legacy"
				if policy {
					label = "policy"
				}
				t.Run(label, func(t *testing.T) {
					fixture, requests := newBuiltinPrivacyRun(t, binary, name, policy)
					scenario(fixture)
					got := fixture.waitUploads(requests)
					got.check(t, name, policy)
					if policy {
						fixture.checkState()
					}
				})
			}
		})
	}
}

type builtinPrivacyRun struct {
	t                          *testing.T
	binary, agent, home, state string
	policy                     bool
	workerJoined               bool
}

func newBuiltinPrivacyRun(t *testing.T, binary, name string, policy bool) (*builtinPrivacyRun, func() []request) {
	t.Helper()
	home := t.TempDir()
	for key, value := range map[string]string{
		"HOME": home, "USERPROFILE": home, "CODEX_HOME": filepath.Join(home, "codex"),
		"XDG_CONFIG_HOME": filepath.Join(home, "xdg-config"), "XDG_DATA_HOME": filepath.Join(home, "xdg-data"),
		"XDG_STATE_HOME": filepath.Join(home, "xdg-state"), "XDG_CACHE_HOME": filepath.Join(home, "xdg-cache"),
		"APPDATA": filepath.Join(home, "appdata"), "LOCALAPPDATA": filepath.Join(home, "localappdata"),
		"KIRO_SESSION_DIR": filepath.Join(home, "kiro-sessions"), "DCODE_OTEL_PYTHON": filepath.Join(home, "unused-python"),
		"OBS_AGENT_CONNECTOR_CONFIG": filepath.Join(home, "connector.json"),
	} {
		t.Setenv(key, value)
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key == "TRACE_TO_GTRACE" || key == "X_TOKEN" || strings.HasPrefix(key, "OTEL_") ||
			strings.HasPrefix(key, "GTRACE_") || strings.Contains(key, "_OTEL_") && key != "DCODE_OTEL_PYTHON" ||
			strings.HasPrefix(key, "WORKBUDDY_") || strings.HasPrefix(key, "QWENWORK_") {
			t.Setenv(key, "")
		}
	}
	endpoint, requests := startReceiver(t, false, nil)
	f := &builtinPrivacyRun{t: t, binary: binary, agent: name, home: home, state: filepath.Join(home, "state"), policy: policy}
	config := agentfiles.ConfigPath(home, name)
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	f.jsonFile(config, map[string]any{
		"enabled": true, "endpoint": endpoint, "tracePath": tracePath, "metricsPath": metricsPath,
		"captureContent": "full", "captureThinking": true, "stateDir": f.state, "resourceAttributes": fixtureResource(),
	})
	if policy {
		commandPath := "gen_ai.tool.call.arguments.command"
		if name == "antigravity" {
			commandPath = "gen_ai.tool.call.arguments.CommandLine"
		}
		f.jsonFile(os.Getenv("OBS_AGENT_CONNECTOR_CONFIG"), map[string]any{
			"privacy": map[string]any{
				"defaults": map[string]any{
					"categories": map[string]bool{"userInput": false, "assistantOutput": false, "toolResults": false, "systemInstructions": false, "attachments": false},
					"rules": []map[string]string{
						{"id": "fixture-user", "category": "userInput", "pattern": "synthetic-secret", "action": "replace", "replacement": "synthetic-secret-safe", "riskType": "fixture_user"},
						{"id": "fixture-command", "category": "toolArguments", "fieldPath": commandPath, "pattern": scopeCommand, "action": "mask", "riskType": "fixture_command"},
						{"id": "fixture-output", "pattern": scopeReply, "action": "keep", "riskType": "fixture_output"},
					},
				},
				"agents": map[string]any{name: map[string]any{"categories": map[string]bool{"userInput": true}}},
			},
		})
	}
	return f, requests
}

func (f *builtinPrivacyRun) jsonFile(path string, values ...map[string]any) {
	f.t.Helper()
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	for _, value := range values {
		if err := encoder.Encode(value); err != nil {
			f.t.Fatal(err)
		}
	}
	writeFile(f.t, path, body.Bytes())
}

func (f *builtinPrivacyRun) hook(event string, payload map[string]any) {
	f.t.Helper()
	args := []string{"hook", f.agent}
	switch f.agent {
	case "codebuddy", "qwenwork-cn", "workbuddy":
		payload["hook_event_name"] = event
	default:
		args = append(args, event)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		f.t.Fatal(err)
	}
	if f.agent == "antigravity" {
		var output bytes.Buffer
		code := antigravity.RunCLIWithOptions(args[2:], antigravity.RunOptions{
			ConfigOptions: antigravity.ConfigOptions{Home: f.home},
			Input:         bytes.NewReader(encoded), Output: &output,
			StartWorker: func(root, id string) error {
				cmd := exec.Command(f.binary, "hook", f.agent, "--config-root", root, "worker", id)
				cmd.Dir = f.home
				if out, err := cmd.CombinedOutput(); err != nil {
					f.t.Fatalf("Antigravity worker: %v\n%s", err, out)
				}
				f.workerJoined = true
				return nil
			},
		})
		if code != 0 || output.String() != "{}" {
			f.t.Fatalf("Antigravity hook exit = %d, output = %q", code, output.String())
		}
		return
	}
	cmd := exec.Command(f.binary, args...)
	cmd.Dir = f.home
	cmd.Stdin = bytes.NewReader(encoded)
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("%s hook %s: %v\n%s", f.agent, event, err, out)
	}
}

func (f *builtinPrivacyRun) antigravity() {
	path := filepath.Join(f.home, "antigravity-cli", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	f.jsonFile(path,
		map[string]any{"step_index": 0, "type": "USER_INPUT", "source": "USER_EXPLICIT", "status": "DONE", "content": scopePrompt},
		map[string]any{"step_index": 1, "type": "PLANNER_RESPONSE", "status": "DONE", "model": "gemini-fixture",
			"input_tokens": 42, "tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]string{"CommandLine": scopeCommand}}}},
		map[string]any{"step_index": 2, "type": "GENERIC", "status": "DONE", "content": scopeResult},
		map[string]any{"step_index": 3, "type": "PLANNER_RESPONSE", "status": "DONE", "model": "gemini-fixture", "output_tokens": 17, "content": scopeReply},
	)
	f.hook("Stop", map[string]any{"conversationId": scopeSession, "transcriptPath": path, "terminationReason": "NO_TOOL_CALL"})
}

func (f *builtinPrivacyRun) codebuddy() {
	path := filepath.Join(f.home, "codebuddy.jsonl")
	body, err := os.ReadFile("../adapters/codebuddy/parse/testdata/normal.jsonl")
	if err != nil {
		f.t.Fatal(err)
	}
	replacer := strings.NewReplacer("Inspect the synthetic project", scopePrompt, "Synthetic inspection completed.", scopeReply,
		"synthetic fixture passed", scopeResult, "npm test", scopeCommand)
	writeFile(f.t, path, []byte(replacer.Replace(string(body))))
	f.hook("Stop", map[string]any{"session_id": scopeSession, "transcript_path": path, "generation_id": "generation-1", "cwd": f.home})
}

func (f *builtinPrivacyRun) cursor() {
	cfg := cursorconfig.Resolve(cursorconfig.ResolveOptions{Home: f.home, Cwd: f.home})
	for _, event := range []struct {
		name string
		body map[string]any
	}{
		{"beforeSubmitPrompt", map[string]any{"prompt": scopePrompt}},
		{"preToolUse", map[string]any{"tool_use_id": "tool-1", "tool_name": "shell", "tool_input": map[string]any{"command": scopeCommand}}},
		{"postToolUse", map[string]any{"tool_use_id": "tool-1", "tool_output": scopeResult}},
		{"afterAgentResponse", map[string]any{"text": scopeReply, "input_tokens": 42.0, "output_tokens": 17.0}},
		{"stop", map[string]any{"status": "completed"}},
	} {
		if event.name == "stop" && f.policy {
			f.checkState()
		}
		event.body["conversation_id"], event.body["cwd"] = scopeSession, f.home
		if err := cursorhook.ProcessEvent(event.name, event.body, cursorhook.RunOptions{Config: &cfg}); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *builtinPrivacyRun) dcode() {
	path := filepath.Join(f.home, "dcode.jsonl")
	f.jsonFile(path,
		map[string]any{"schema_version": 1, "record_id": "user-1", "thread_id": scopeSession, "role": "system", "content": "fixture-system-content"},
		map[string]any{"schema_version": 1, "record_id": "user-2", "thread_id": scopeSession, "role": "user", "content": scopePrompt},
		map[string]any{"schema_version": 1, "record_id": "assistant-1", "thread_id": scopeSession, "role": "assistant", "content": scopeReply})
	base := func() map[string]any {
		return map[string]any{"session_id": scopeSession, "prompt_id": "turn-1", "transcript_path": path, "cwd": f.home}
	}
	user, pre, post, stop := base(), base(), base(), base()
	user["prompt"] = scopePrompt
	pre["tool_use_id"], pre["tool_name"], pre["tool_input"] = "tool-1", "shell", map[string]any{"command": scopeCommand}
	post["tool_use_id"], post["tool_response"] = "tool-1", scopeResult
	stop["last_assistant_message"] = scopeReply
	f.hook("UserPromptSubmit", user)
	f.hook("PreToolUse", pre)
	f.hook("PostToolUse", post)
	if f.policy {
		f.checkState()
	}
	f.hook("Stop", stop)
}

func (f *builtinPrivacyRun) devin() {
	// Devin owns a private SQLite journal under its managed directory.
	f.state = filepath.Join(agentfiles.Directory(f.home, "devin"), "state")
	f.t.Setenv("DEVIN_SESSION_STORE", "files")
	f.t.Setenv("DEVIN_SESSIONS_DIR", f.home)
	f.t.Setenv("DEVIN_CLOUD_CONNECTOR_ID", "")
	f.t.Setenv("DEVIN_OUTPOST_DESKTOP", "")
	send := func(event string, data map[string]any) {
		data["hook_event_name"] = event
		data["session_id"] = scopeSession
		data["prompt_id"] = "p"
		f.hook(event, data)
	}
	send("UserPromptSubmit", map[string]any{"prompt": scopePrompt})
	tool := map[string]any{"tool_name": "exec", "tool_use_id": "call", "tool_input": map[string]string{"command": scopeCommand}}
	send("PreToolUse", tool)
	tool["tool_response"] = map[string]any{"success": true, "output": scopeResult}
	send("PostToolUse", tool)
	send("Stop", map[string]any{"last_assistant_message": scopeReply})
}

func (f *builtinPrivacyRun) grok() {
	base := func() map[string]any {
		return map[string]any{"sessionId": scopeSession, "promptId": "prompt-1", "cwd": f.home}
	}
	user, pre, post, stop := base(), base(), base(), base()
	user["prompt"] = scopePrompt
	pre["toolUseId"], pre["toolName"], pre["toolInput"] = "tool-1", "shell", map[string]any{"command": scopeCommand}
	post["toolUseId"], post["toolResult"] = "tool-1", scopeResult
	stop["reason"], stop["lastAssistantMessage"] = "user_interrupt", scopeReply
	f.hook("UserPromptSubmit", user)
	f.hook("PreToolUse", pre)
	f.hook("PostToolUse", post)
	if f.policy {
		f.checkState()
	}
	f.hook("StopCancelled", stop)
}

func (f *builtinPrivacyRun) kiro() {
	dir := os.Getenv("KIRO_SESSION_DIR")
	if err := os.MkdirAll(dir, 0700); err != nil {
		f.t.Fatal(err)
	}
	f.jsonFile(filepath.Join(dir, scopeSession+".json"), map[string]any{
		"session_id": scopeSession, "cwd": f.home, "updated_at": time.UnixMilli(scopeTime).Format(time.RFC3339Nano),
		"session_state": map[string]any{"conversation_metadata": map[string]any{"user_turn_metadatas": []any{
			map[string]any{"end_reason": "UserTurnEnd", "end_timestamp": time.UnixMilli(scopeTime).Format(time.RFC3339Nano),
				"turn_duration": map[string]int{"secs": 1}, "input_token_count": 42, "output_token_count": 17, "message_ids": []string{"message-1"}},
		}}},
	})
	f.jsonFile(filepath.Join(dir, scopeSession+".jsonl"),
		map[string]any{"kind": "Prompt", "data": map[string]any{"content": []any{map[string]any{"kind": "text", "data": scopePrompt}}}},
		map[string]any{"kind": "AssistantMessage", "data": map[string]any{"message_id": "call-1", "content": []any{map[string]any{
			"kind": "toolUse", "data": map[string]any{"toolUseId": "tool-1", "name": "shell", "input": map[string]any{"command": scopeCommand}},
		}}}},
		map[string]any{"kind": "ToolResults", "data": map[string]any{"content": []any{
			map[string]any{"kind": "toolResult", "data": map[string]any{"toolUseId": "tool-1", "content": []any{map[string]any{"kind": "text", "data": scopeResult}}}},
		}}},
		map[string]any{"kind": "AssistantMessage", "data": map[string]any{"message_id": "message-1", "content": []any{map[string]any{"kind": "text", "data": scopeReply}}}})
	f.hook("Stop", map[string]any{"session_id": scopeSession, "cwd": f.home, "assistant_response": scopeReply})
}

func (f *builtinPrivacyRun) qwenwork() {
	block := func(kind, key, value string) map[string]any { return map[string]any{"type": kind, key: value} }
	path := filepath.Join(f.home, "qwenwork.jsonl")
	f.jsonFile(path,
		map[string]any{"uuid": "u", "requestSetId": "turn-1", "timestamp": scopeTime, "type": "user", "humanInput": map[string]any{"text": scopePrompt}},
		map[string]any{"uuid": "a", "parentUuid": "u", "timestamp": scopeTime + 100, "type": "assistant",
			"message": map[string]any{"id": "llm-1", "model": "fixture", "content": []any{
				block("thinking", "thinking", "fixture-reasoning-content"),
				map[string]any{"type": "tool_use", "id": "tool-1", "name": "shell", "input": map[string]any{"command": scopeCommand}},
			}}},
		map[string]any{"uuid": "tool", "parentUuid": "a", "timestamp": scopeTime + 200, "type": "user", "message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "tool-1", "content": []any{block("text", "text", scopeResult),
				map[string]any{"type": "image", "source": map[string]any{"data": "fixture-attachment-content"}}}},
		}}},
		map[string]any{"uuid": "finish", "parentUuid": "tool", "timestamp": scopeTime + 1000, "type": "assistant", "message": map[string]any{
			"id": "llm-2", "model": "fixture", "content": []any{block("text", "text", scopeReply)},
		}})
	f.hook("Stop", map[string]any{"session_id": scopeSession, "parent_request_set_id": "turn-1", "transcript_path": path, "cwd": f.home})
}

func (f *builtinPrivacyRun) workbuddy() {
	path := filepath.Join(f.home, "workbuddy.jsonl")
	f.jsonFile(path,
		map[string]any{"id": "u", "timestamp": scopeTime, "type": "message", "role": "user", "content": scopePrompt},
		map[string]any{"id": "tool", "timestamp": scopeTime + 100, "type": "function_call", "name": "shell", "arguments": map[string]any{"command": scopeCommand}},
		map[string]any{"id": "tool", "timestamp": scopeTime + 200, "type": "function_call_result", "output": scopeResult},
		map[string]any{"id": "a", "timestamp": scopeTime + 1000, "type": "message", "role": "assistant", "status": "completed", "content": scopeReply,
			"providerData": map[string]any{"model": "fixture", "usage": map[string]int{"input_tokens": 42, "output_tokens": 17}}})
	f.hook("Stop", map[string]any{"session_id": scopeSession, "transcript_path": path, "cwd": f.home})
}

func (f *builtinPrivacyRun) checkState() {
	f.t.Helper()
	err := filepath.WalkDir(f.state, func(path string, entry fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil || entry.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return nil
		}
		for _, marker := range []string{scopePrompt, scopeReply, scopeResult, scopeCommand, "fixture-system-content", "fixture-reasoning-content"} {
			if bytes.Contains(body, []byte(marker)) {
				f.t.Errorf("raw fixture marker %q in retained %s state", marker, filepath.Base(path))
			}
		}
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

type builtinUpload struct {
	traces, metrics []byte
}

func (f *builtinPrivacyRun) waitUploads(requests func() []request) builtinUpload {
	t := f.t
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		var result builtinUpload
		for _, request := range requests() {
			switch request.path {
			case tracePath:
				result.traces = request.body
			case metricsPath:
				result.metrics = request.body
			}
		}
		// Receiving the HTTP bodies precedes the collector's response handling,
		// completion ledger, final log, and queue cleanup. Wait for that terminal
		// state before assertions and TempDir teardown race with detached workers.
		if result.traces != nil && result.metrics != nil && f.workersFinished() {
			return result
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("uploads and worker cleanup did not finish: %d requests", len(requests()))
	return builtinUpload{}
}

func (f *builtinPrivacyRun) workersFinished() bool {
	t := f.t
	t.Helper()
	if f.agent == "devin" {
		// Devin commits both receipts to SQLite before logging completion.
		// Wait for the final connection to close and remove its WAL files.
		log, err := os.ReadFile(agentfiles.HookLogPath(f.home, f.agent))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(log, []byte(`"message":"turn uploaded"`)) {
			return false
		}
		entries, err := os.ReadDir(f.state)
		if err != nil {
			t.Fatal(err)
		}
		return len(entries) == 1 && entries[0].Name() == "devin.db" && entries[0].Type().IsRegular()
	}
	completed, active := false, false
	err := filepath.WalkDir(f.state, func(path string, entry fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil || entry.IsDir() {
			return err
		}
		name := entry.Name()
		completed = completed || name == "completed.json"
		// Antigravity retains advisory-lock files after release. Its fixture
		// joins the real worker before inspecting state; all other fixtures
		// still require lock removal after the worker's final writes. A queue
		// without a lock may still be waiting to start, so require it gone.
		if name == "claim.json" || (!f.workerJoined && strings.HasSuffix(name, ".lock")) ||
			filepath.Base(filepath.Dir(path)) == "queue" {
			active = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return completed && !active
}

func (got builtinUpload) check(t *testing.T, agent string, policy bool) {
	t.Helper()
	trace, err := proto.DecodeExportTraceServiceRequest(got.traces)
	if err != nil || len(trace.ResourceSpans) != 1 {
		t.Fatalf("invalid trace: %v", err)
	}
	metric, err := proto.DecodeExportMetricsServiceRequest(got.metrics)
	if err != nil || len(metric.ResourceMetrics) != 1 {
		t.Fatalf("invalid metrics: %v", err)
	}
	resource := trace.ResourceSpans[0]
	if host := attribute(resource.Resource.Attributes, "host").StringValue; host == nil || *host != fixtureResource()["host"] {
		t.Fatal("host metadata was lost")
	}
	markers := map[string]bool{
		scopePrompt: !policy, scopeReply: !policy, "synthetic-secret-safe user": policy,
		"synthetic-secret-safe-safe": false, "fixture_output": false,
		scopeResult: !policy, scopeCommand: !policy,
		"fixture_command":            policy,
		"fixture-system-content":     !policy && agent == "dcode",
		"fixture-reasoning-content":  !policy && agent == "qwenwork-cn",
		"fixture-attachment-content": !policy && agent == "qwenwork-cn",
	}
	for marker, want := range markers {
		if bytes.Contains(got.traces, []byte(marker)) != want {
			t.Errorf("trace marker %q present = %t, want %t", marker, !want, want)
		}
		if bytes.Contains(got.metrics, []byte(marker)) {
			t.Errorf("content marker %q in metrics", marker)
		}
	}
	var root, found bool
	for _, scope := range resource.ScopeSpans {
		for _, span := range scope.Spans {
			if span.StartTimeUnixNano >= span.EndTimeUnixNano || len(span.TraceID) != 16 || len(span.SpanID) != 8 {
				t.Error("invalid span duration or identity")
			}
			if span.Name == "invoke_agent" {
				session := attribute(span.Attributes, "session_id").StringValue
				root = session != nil && *session == scopeSession
			}
			risk := attribute(span.Attributes, findingsKey).StringValue
			if risk == nil {
				continue
			}
			var findings []map[string]string
			if err := json.Unmarshal([]byte(*risk), &findings); err != nil || len(findings) == 0 {
				t.Fatal("invalid finding array")
			}
			for _, finding := range findings {
				if len(finding) != 6 || finding["trace_id"] != hex.EncodeToString(span.TraceID) || finding["span_id"] != hex.EncodeToString(span.SpanID) {
					t.Error("finding does not reference its emitted span")
				}
				found = found || finding["rule_id"] == "fixture-user"
			}
		}
	}
	if !root || found != policy {
		t.Errorf("root metadata or user finding did not match scenario")
	}
}
