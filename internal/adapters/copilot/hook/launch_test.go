package hook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

func TestCopilotChildEnvironmentUsesOnlyLocalCredentials(t *testing.T) {
	cfg := config.Config{Enabled: true, CaptureContent: "none", Receiver: config.ReceiverConfig{Enabled: true, Endpoint: "http://127.0.0.1:43199", Token: "synthetic-local-token"}, Transport: transport.Config{Headers: map[string]string{"X-Token": "private-cloud-token"}}}
	inherited := []string{"UNRELATED=preserved", "OTEL_EXPORTER_OTLP_ENDPOINT=https://old.invalid", "OTEL_EXPORTER_OTLP_CERTIFICATE=/old-ca", "COPILOT_OTEL_FILE_EXPORTER_PATH=/old-native"}
	env, err := copilotChildEnvironment(inherited, cfg)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(env, "\n")
	for _, want := range []string{"UNRELATED=preserved", "COPILOT_OTEL_ENABLED=true", "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:43199", "X-Obs-Copilot-Token=synthetic-local-token", "X-Obs-Copilot-Entrypoint=cli"} {
		if !strings.Contains(text, want) {
			t.Fatalf("child environment is missing %s", want)
		}
	}
	for _, unwanted := range []string{"private-cloud-token", "old.invalid", "CERTIFICATE=", "FILE_EXPORTER_PATH="} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("child environment retained %s", unwanted)
		}
	}
	if inherited[1] != "OTEL_EXPORTER_OTLP_ENDPOINT=https://old.invalid" {
		t.Fatal("launcher modified its inherited environment")
	}
}

func TestCopilotLauncherForwardsArgumentsExitCodeAndScopesEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture; Windows environment construction is tested separately")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://outside.invalid")
	binary := filepath.Join(home, "copilot with'quotes")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' \"$COPILOT_OTEL_ENABLED\" \"$OTEL_EXPORTER_OTLP_ENDPOINT\" \"$OTEL_EXPORTER_OTLP_CERTIFICATE\" \"$@\"\nexit 23\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COPILOT_BINARY", binary)
	configFile := filepath.Join(home, "gtrace.json")
	body, _ := json.Marshal(map[string]any{"enabled": true, "endpoint": "https://upstream.invalid", "receiver": map[string]any{"enabled": true, "endpoint": "http://127.0.0.1:43199", "token": "synthetic-local-token"}})
	if err := os.WriteFile(configFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := os.CreateTemp(home, "launcher-output")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	originalStdout := os.Stdout
	os.Stdout = output
	defer func() { os.Stdout = originalStdout }()
	calls := 0
	code := runCLI([]string{"launch", "--config", configFile, "--", "--config", "client path", "literal $(untouched)"}, func(path, executable string) error {
		calls++
		if path != configFile || executable == "" {
			t.Fatal("receiver did not receive the connector config and executable")
		}
		return nil
	})
	if code != 23 || calls != 1 {
		t.Fatalf("launcher exit = %d, starts = %d", code, calls)
	}
	text, err := os.ReadFile(output.Name())
	if err != nil || string(text) != "true\nhttp://127.0.0.1:43199\n\n--config\nclient path\nliteral $(untouched)\n" {
		t.Fatalf("launcher changed child arguments or environment: %q %v", text, err)
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "https://outside.invalid" {
		t.Fatal("launcher changed the parent environment")
	}
}

func TestCopilotLauncherInvalidTelemetryDoesNotBlockCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://user-existing.invalid")
	t.Setenv("COPILOT_OTEL_ENABLED", "user-existing")
	binary := filepath.Join(home, "fake-copilot")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' \"$COPILOT_OTEL_ENABLED\" \"$OTEL_EXPORTER_OTLP_ENDPOINT\" \"$@\"\nexit 23\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COPILOT_BINARY", binary)
	configFile := filepath.Join(home, "gtrace.json")
	body, _ := json.Marshal(map[string]any{"enabled": true, "endpoint": "https://upstream-secret.invalid", "receiver": map[string]any{"enabled": true, "endpoint": "https://invalid-telemetry-endpoint.invalid:443", "token": "must-not-print-local-token"}})
	if err := os.WriteFile(configFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, err := os.CreateTemp(home, "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	stderr, err := os.CreateTemp(home, "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	originalStdout, originalStderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = stdout, stderr
	defer func() { os.Stdout, os.Stderr = originalStdout, originalStderr }()
	if code := runCLI([]string{"launch", "--config", configFile, "--", "literal argument"}, nil); code != 23 {
		t.Fatalf("invalid telemetry blocked CLI: exit %d", code)
	}
	output, _ := os.ReadFile(stdout.Name())
	if string(output) != "user-existing\nhttps://user-existing.invalid\nliteral argument\n" {
		t.Fatalf("fallback changed the CLI's original environment or arguments: %q", output)
	}
	warning, _ := os.ReadFile(stderr.Name())
	if !strings.Contains(string(warning), "continuing with the original environment") || strings.Contains(string(warning), "invalid-telemetry-endpoint") || strings.Contains(string(warning), "must-not-print") || strings.Contains(string(warning), "upstream-secret") {
		t.Fatalf("fallback warning is missing or disclosed telemetry configuration: %q", warning)
	}
}
