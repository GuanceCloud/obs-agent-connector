package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func TestNativeExporterEnvironmentCannotEnableOrRouteUploader(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{
		"COPILOT_OTEL_ENABLED": "true", "COPILOT_OTEL_EXPORTER_TYPE": "file", "COPILOT_OTEL_FILE_EXPORTER_PATH": "/native-provider/otel.jsonl",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "https://native-collector.invalid", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "https://native-collector.invalid/traces",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "https://native-collector.invalid/metrics", "OTEL_EXPORTER_OTLP_HEADERS": "Authorization=synthetic-provider-token",
		"OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT": "SPAN_ONLY", "COPILOT_OTEL_CAPTURE_CONTENT": "true",
		"COPILOT_BASE_URL": "https://model-provider.invalid", "COPILOT_API_KEY": "synthetic-model-key",
	}
	cfg := Resolve(ResolveOptions{Home: home, Env: env})
	if cfg.Enabled || cfg.Transport.Endpoint != "" || cfg.Transport.TraceURL != "" || cfg.Transport.MetricsURL != "" || len(cfg.Transport.Headers) != 0 {
		t.Fatalf("native/model environment leaked into upload configuration: %#v", cfg)
	}
	if cfg.CaptureContent != "preview" || !reflect.DeepEqual(cfg.NativeFiles, managedNativeFiles(home)) {
		t.Fatalf("native capture/file variables overrode managed configuration: %#v", cfg)
	}
	writeConfig(t, agentfiles.ConfigPath(home, "copilot"), map[string]any{"enabled": true, "endpoint": "https://managed.invalid"})
	env["COPILOT_OTEL_ENABLED"] = "false"
	cfg = Resolve(ResolveOptions{Home: home, Env: env})
	if !cfg.Enabled || cfg.Transport.Endpoint != "https://managed.invalid" {
		t.Fatalf("native exporter flag disabled managed uploader: %#v", cfg)
	}
}

func TestManagedConfigurationAndExplicitCopilotEnvironmentPrecedence(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, agentfiles.ConfigPath(home, "copilot"), map[string]any{
		"enabled": false, "endpoint": "https://managed.invalid", "captureContent": "none", "maxChars": 999,
		"tracePath": "v1/write/otel-llm", "timeoutMs": 1000,
		"headers":            map[string]any{"X-Token": "managed-token", "X-Keep": "keep"},
		"resourceAttributes": map[string]any{"team": "managed", "keep": true},
		"stateDir":           "~/custom-state", "nativeFiles": []string{"~/custom/cli.jsonl", "~/custom/vscode.jsonl"},
	})
	cfg := Resolve(ResolveOptions{Home: home, Env: map[string]string{
		"OBS_COPILOT_ENABLED": "true", "OBS_COPILOT_ENDPOINT": "https://override.invalid/", "GTRACE_ENDPOINT": "https://generic.invalid",
		"OBS_COPILOT_HEADERS":             `{"X-Token":"override-token","X-Extra":"extra"}`,
		"OBS_COPILOT_RESOURCE_ATTRIBUTES": `{"team":"explicit","deploy":"local"}`,
		"OBS_COPILOT_CAPTURE_CONTENT":     "full", "GTRACE_CAPTURE_CONTENT": "none", "OBS_COPILOT_MAX_CHARS": "1234",
		"OBS_COPILOT_TIMEOUT_MS": "321", "OBS_COPILOT_TRACES_ENDPOINT": "https://traces.invalid/",
		"OBS_COPILOT_METRICS_ENDPOINT": "https://metrics.invalid/",
	}})
	if !cfg.Enabled || cfg.Transport.Endpoint != "https://override.invalid" || cfg.Transport.TraceURL != "https://traces.invalid" || cfg.Transport.MetricsURL != "https://metrics.invalid" || cfg.Transport.Timeout != 321*time.Millisecond {
		t.Fatalf("explicit environment did not override managed upload settings: %#v", cfg)
	}
	if cfg.Transport.TracePath != "v1/write/otel-llm" || cfg.Transport.MetricsPath != "v1/write/otel-metrics" || cfg.CaptureContent != "full" || cfg.MaxChars != 1234 {
		t.Fatalf("path or capture precedence mismatch: %#v", cfg)
	}
	if !reflect.DeepEqual(cfg.Transport.Headers, map[string]string{"X-Token": "override-token", "X-Keep": "keep", "X-Extra": "extra"}) || cfg.ResourceAttributes["team"] != "explicit" || cfg.ResourceAttributes["keep"] != true || cfg.ResourceAttributes["deploy"] != "local" {
		t.Fatalf("nested managed configuration was overwritten: %#v", cfg)
	}
	if cfg.StateDir != filepath.Join(home, "custom-state") || !reflect.DeepEqual(cfg.NativeFiles, []string{filepath.Join(home, "custom", "cli.jsonl"), filepath.Join(home, "custom", "vscode.jsonl")}) {
		t.Fatalf("managed home-relative paths were not expanded: %#v", cfg)
	}
}

func TestCopilotConfigDoesNotReadProjectOrLegacyLocalConfiguration(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	writeConfig(t, filepath.Join(home, ".copilot", "gtrace.json"), map[string]any{"enabled": true, "endpoint": "https://legacy-home.invalid"})
	writeConfig(t, filepath.Join(cwd, ".copilot", "gtrace.json"), map[string]any{"enabled": true, "endpoint": "https://project.invalid"})
	cfg := Resolve(ResolveOptions{Home: home, Cwd: cwd, Env: map[string]string{}})
	if cfg.Enabled || cfg.Transport.Endpoint != "" {
		t.Fatalf("project or legacy configuration was used: %#v", cfg)
	}
	managed := agentfiles.Directory(home, "copilot")
	if cfg.StateDir != filepath.Join(managed, "state") || cfg.LogFile != filepath.Join(managed, "gtrace-hooks.json") || !reflect.DeepEqual(cfg.NativeFiles, managedNativeFiles(home)) {
		t.Fatalf("default managed runtime paths mismatch: %#v", cfg)
	}
}

func TestExplicitDisabledAndCaptureBoundsSurviveExporterEnvironment(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, agentfiles.ConfigPath(home, "copilot"), map[string]any{"enabled": false, "endpoint": "https://managed.invalid", "captureContent": "none", "nativeFiles": []any{nil, "", 42}})
	cfg := Resolve(ResolveOptions{Home: home, Env: map[string]string{"COPILOT_OTEL_ENABLED": "true", "OBS_COPILOT_MAX_CHARS": "-1"}})
	if cfg.Enabled || cfg.CaptureContent != "none" || cfg.MaxChars != DefaultMaxChars || !reflect.DeepEqual(cfg.NativeFiles, managedNativeFiles(home)) {
		t.Fatalf("disabled/capture config or invalid paths changed unexpectedly: %#v", cfg)
	}
	cfg = Resolve(ResolveOptions{Home: home, Env: map[string]string{"OBS_COPILOT_ENABLED": "false", "OBS_COPILOT_CAPTURE_CONTENT": "invalid", "OBS_COPILOT_MAX_CHARS": "100001"}})
	if cfg.Enabled || cfg.CaptureContent != "preview" || cfg.MaxChars != DefaultMaxChars {
		t.Fatalf("invalid capture values were not bounded: %#v", cfg)
	}
}

func managedNativeFiles(home string) []string {
	root := filepath.Join(agentfiles.Directory(home, "copilot"), "native")
	return []string{filepath.Join(root, "copilot.jsonl")}
}

func TestExplicitReceiverConfigDoesNotReadDefaultConfig(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "custom", "gtrace.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"enabled":true,"endpoint":"https://example.invalid","receiver":{"enabled":true,"listen":"127.0.0.1:43199","endpoint":"https://127.0.0.1:43199","caFile":"~/tls/ca.pem","certFile":"~/tls/server.pem","keyFile":"~/tls/key.pem","token":"synthetic-local"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Resolve(ResolveOptions{Home: home, Env: map[string]string{}, ConfigFile: path})
	if !cfg.Enabled || !cfg.Receiver.Enabled || cfg.Receiver.Listen != "127.0.0.1:43199" || cfg.Receiver.Endpoint != "https://127.0.0.1:43199" || cfg.Receiver.CAFile != filepath.Join(home, "tls", "ca.pem") || cfg.Receiver.Token != "synthetic-local" {
		t.Fatalf("explicit receiver config not resolved: %#v", cfg.Receiver)
	}
}

func writeConfig(t *testing.T, path string, value map[string]any) {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResolveBoundedSnapshotDoesNotReadConfigFile(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "gtrace.json")
	writeConfig(t, path, map[string]any{"enabled": true, "endpoint": "https://file.invalid"})
	snapshot := []byte(`{"enabled":true,"endpoint":"https://snapshot.invalid","tracePath":"v1/write/otel-llm","headers":{"X-Token":"snapshot-token"}}`)
	cfg := Resolve(ResolveOptions{Home: home, ConfigFile: path, ConfigJSON: snapshot, Env: map[string]string{}})
	if !cfg.Enabled || cfg.Transport.Endpoint != "https://snapshot.invalid" || cfg.Transport.Headers["X-Token"] != "snapshot-token" || cfg.Transport.MetricsPath != "v1/write/otel-metrics" {
		t.Fatalf("bounded snapshot was replaced by a file reread: %#v", cfg)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	cfg = Resolve(ResolveOptions{Home: home, ConfigFile: path, ConfigJSON: snapshot, Env: map[string]string{"OBS_COPILOT_ENDPOINT": "https://explicit.invalid"}})
	if cfg.Transport.Endpoint != "https://explicit.invalid" || cfg.Transport.Headers["X-Token"] != "snapshot-token" {
		t.Fatalf("snapshot lost existing explicit-environment precedence: %#v", cfg)
	}
}
