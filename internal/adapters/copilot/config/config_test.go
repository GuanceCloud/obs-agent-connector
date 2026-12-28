package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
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
	cfg := Resolve(ResolveOptions{Target: target.CLI, Home: home, Env: env})
	if cfg.Enabled || cfg.Transport.Endpoint != "" || cfg.Transport.TraceURL != "" || cfg.Transport.MetricsURL != "" || len(cfg.Transport.Headers) != 0 {
		t.Fatalf("native/model environment leaked into upload configuration: %#v", cfg)
	}
	if cfg.CaptureContent != "preview" {
		t.Fatalf("native capture/file variables overrode managed configuration: %#v", cfg)
	}
	writeConfig(t, agentfiles.ConfigPath(home, target.CLI), map[string]any{"enabled": true, "endpoint": "https://managed.invalid"})
	env["COPILOT_OTEL_ENABLED"] = "false"
	cfg = Resolve(ResolveOptions{Target: target.CLI, Home: home, Env: env})
	if !cfg.Enabled || cfg.Transport.Endpoint != "https://managed.invalid" {
		t.Fatalf("native exporter flag disabled managed uploader: %#v", cfg)
	}
}

func TestManagedConfigurationAndExplicitCopilotEnvironmentPrecedence(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, agentfiles.ConfigPath(home, target.CLI), map[string]any{
		"enabled": false, "endpoint": "https://managed.invalid", "captureContent": "none", "maxChars": 999,
		"tracePath": "v1/write/otel-llm", "timeoutMs": 1000,
		"headers":            map[string]any{"X-Token": "managed-token", "X-Keep": "keep"},
		"resourceAttributes": map[string]any{"team": "managed", "keep": true},
	})
	cfg := Resolve(ResolveOptions{Target: target.CLI, Home: home, Env: map[string]string{
		"OBS_COPILOT_CLI_ENABLED": "true", "OBS_COPILOT_CLI_ENDPOINT": "https://override.invalid/", "GTRACE_ENDPOINT": "https://generic.invalid",
		"OBS_COPILOT_CLI_HEADERS":             `{"X-Token":"override-token","X-Extra":"extra"}`,
		"OBS_COPILOT_CLI_RESOURCE_ATTRIBUTES": `{"team":"explicit","deploy":"local"}`,
		"OBS_COPILOT_CLI_CAPTURE_CONTENT":     "full", "GTRACE_CAPTURE_CONTENT": "none", "OBS_COPILOT_CLI_MAX_CHARS": "1234",
		"OBS_COPILOT_CLI_TIMEOUT_MS": "321", "OBS_COPILOT_CLI_TRACES_ENDPOINT": "https://traces.invalid/",
		"OBS_COPILOT_CLI_METRICS_ENDPOINT": "https://metrics.invalid/",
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

}

func TestCopilotConfigUsesOnlyManagedConfiguration(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	writeConfig(t, filepath.Join(home, ".copilot", "gtrace.json"), map[string]any{"enabled": true, "endpoint": "https://unmanaged-home.invalid"})
	writeConfig(t, filepath.Join(cwd, ".copilot", "gtrace.json"), map[string]any{"enabled": true, "endpoint": "https://project.invalid"})
	cfg := Resolve(ResolveOptions{Target: target.CLI, Home: home, Cwd: cwd, Env: map[string]string{}})
	if cfg.Enabled || cfg.Transport.Endpoint != "" {
		t.Fatalf("unmanaged product or project configuration was used: %#v", cfg)
	}

}

func TestExplicitDisabledAndCaptureBoundsSurviveExporterEnvironment(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, agentfiles.ConfigPath(home, target.CLI), map[string]any{"enabled": false, "endpoint": "https://managed.invalid", "captureContent": "none"})
	cfg := Resolve(ResolveOptions{Target: target.CLI, Home: home, Env: map[string]string{"COPILOT_OTEL_ENABLED": "true", "OBS_COPILOT_CLI_MAX_CHARS": "-1"}})
	if cfg.Enabled || cfg.CaptureContent != "none" || cfg.MaxChars != DefaultMaxChars {
		t.Fatalf("disabled/capture config or invalid paths changed unexpectedly: %#v", cfg)
	}
	cfg = Resolve(ResolveOptions{Target: target.CLI, Home: home, Env: map[string]string{"OBS_COPILOT_CLI_ENABLED": "false", "OBS_COPILOT_CLI_CAPTURE_CONTENT": "invalid", "OBS_COPILOT_CLI_MAX_CHARS": "100001"}})
	if cfg.Enabled || cfg.CaptureContent != "preview" || cfg.MaxChars != DefaultMaxChars {
		t.Fatalf("invalid capture values were not bounded: %#v", cfg)
	}
}

func TestReceiverReferenceCannotRouteUploader(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "custom", "gtrace.json")
	writeConfig(t, path, map[string]any{
		"enabled": true, "endpoint": "https://upload.invalid",
		"receiver": map[string]any{"configFile": "/shared/config.json", "endpoint": "https://127.0.0.1:14318/agents/copilot-cli"},
	})
	cfg := Resolve(ResolveOptions{Target: target.CLI, Home: home, Env: map[string]string{}, ConfigFile: path})
	if !cfg.Enabled || cfg.Transport.Endpoint != "https://upload.invalid" {
		t.Fatal("shared ingress metadata overrode the independent cloud uploader")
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
	cfg := Resolve(ResolveOptions{Target: target.CLI, Home: home, ConfigFile: path, ConfigJSON: snapshot, Env: map[string]string{}})
	if !cfg.Enabled || cfg.Transport.Endpoint != "https://snapshot.invalid" || cfg.Transport.Headers["X-Token"] != "snapshot-token" || cfg.Transport.MetricsPath != "v1/write/otel-metrics" {
		t.Fatalf("bounded snapshot was replaced by a file reread: %#v", cfg)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	cfg = Resolve(ResolveOptions{Target: target.CLI, Home: home, ConfigFile: path, ConfigJSON: snapshot, Env: map[string]string{"OBS_COPILOT_CLI_ENDPOINT": "https://explicit.invalid"}})
	if cfg.Transport.Endpoint != "https://explicit.invalid" || cfg.Transport.Headers["X-Token"] != "snapshot-token" {
		t.Fatalf("snapshot lost existing explicit-environment precedence: %#v", cfg)
	}
}

func TestTargetConfigurationAndEnvironmentAreIndependent(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{
		"OBS_COPILOT_CLI_ENDPOINT":    "https://cli-env.invalid",
		"OBS_COPILOT_VSCODE_ENDPOINT": "https://vscode-env.invalid",
	}
	for _, name := range []string{target.CLI, target.VSCode} {
		writeConfig(t, agentfiles.ConfigPath(home, name), map[string]any{
			"enabled": true, "endpoint": "https://" + name + ".invalid",
			"headers": map[string]any{"X-Token": name + "-credential"},
			"resourceAttributes": map[string]any{
				"agent_id": name + "-id", "agent_name": name + "-display",
				"agent_runtime": "spoofed", "copilot.entrypoint": "spoofed",
			},
		})
	}
	for _, name := range []string{target.CLI, target.VSCode} {
		cfg := Resolve(ResolveOptions{Target: name, Home: home, Env: map[string]string{}})
		if !cfg.Enabled || cfg.Target != name || cfg.Transport.Endpoint != "https://"+name+".invalid" || cfg.Transport.Headers["X-Token"] != name+"-credential" || cfg.ResourceAttributes["agent_id"] != name+"-id" || cfg.ResourceAttributes["agent_name"] != name+"-display" {
			t.Fatalf("target configuration leaked across profiles: %#v", cfg)
		}
		if cfg.ResourceAttributes["agent_runtime"] != name || cfg.ResourceAttributes["copilot.entrypoint"] != target.Entrypoint(name) || cfg.ResourceAttributes["service.name"] != "gtrace-"+name {
			t.Fatal("reserved target identity was overridden or lost")
		}
		cfg = Resolve(ResolveOptions{Target: name, Home: home, Env: env})
		if cfg.Transport.Endpoint != "https://"+target.Entrypoint(name)+"-env.invalid" {
			t.Fatal("target consumed the other target's environment override")
		}
	}
}

func TestMissingOrUnknownTargetCannotLoadAProfile(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "explicit.json")
	writeConfig(t, path, map[string]any{"enabled": true, "endpoint": "https://must-not-load.invalid"})
	for _, name := range []string{"", "copilot", "other-agent"} {
		cfg := Resolve(ResolveOptions{Target: name, Home: home, ConfigFile: path, Env: map[string]string{"GTRACE_ENDPOINT": "https://must-not-route.invalid"}})
		if cfg.Enabled || cfg.Transport.Endpoint != "" || len(cfg.ResourceAttributes) != 0 {
			t.Fatal("unknown target silently became a supported Copilot profile")
		}
	}
}
