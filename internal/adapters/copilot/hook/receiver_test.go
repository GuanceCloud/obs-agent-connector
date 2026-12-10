package hook

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/transport"
)

func TestReceiverEnvironmentUsesLocalTLSAndClearsFileExporter(t *testing.T) {
	cfg := config.Config{Enabled: true, CaptureContent: "none", Transport: transport.Config{Headers: map[string]string{"X-Token": "upstream-must-not-leak"}},
		Receiver: config.ReceiverConfig{Enabled: true, Endpoint: "https://127.0.0.1:43199", CAFile: "/synthetic/CA's root.pem", Token: "local-token"}}
	for _, shell := range []string{"sh", "powershell"} {
		var output bytes.Buffer
		if err := WriteEnvironment(&output, shell, cfg); err != nil {
			t.Fatal(err)
		}
		text := output.String()
		for _, value := range []string{"otlp-http", "http/json", "OTEL_EXPORTER_OTLP_CERTIFICATE", "OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE", "OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", "https://127.0.0.1:43199/v1/traces", "X-Obs-Copilot-Token=local-token", "X-Obs-Copilot-Entrypoint=cli"} {
			if !strings.Contains(text, value) {
				t.Fatalf("missing %q in %s activation", value, shell)
			}
		}
		if strings.Contains(text, "upstream-must-not-leak") || strings.Contains(text, "export COPILOT_OTEL_FILE_EXPORTER_PATH=") || strings.Contains(text, "$env:COPILOT_OTEL_FILE_EXPORTER_PATH =") {
			t.Fatal("activation leaked upstream headers or enabled FILE output")
		}
	}
}

func TestReceiverEnvironmentRejectsNonLoopbackAndMalformedToken(t *testing.T) {
	cfg := config.Config{Enabled: true, Receiver: config.ReceiverConfig{Enabled: true, Endpoint: "https://remote.example:443", CAFile: "/synthetic/ca.pem", Token: "local"}}
	var output bytes.Buffer
	if err := WriteEnvironment(&output, "sh", cfg); err == nil || output.Len() != 0 {
		t.Fatal("remote endpoint produced activation")
	}
	cfg.Receiver.Endpoint = "https://127.0.0.1:43199"
	cfg.Receiver.Token = "one,two"
	if err := WriteEnvironment(&output, "sh", cfg); err == nil || output.Len() != 0 {
		t.Fatal("invalid local token produced activation")
	}
}

func TestReceiverPromptStartsReceiverWithoutLegacyWorkerState(t *testing.T) {
	home := t.TempDir()
	configFile := filepath.Join(home, "custom-gtrace.json")
	stateDir := filepath.Join(home, "state")
	body, err := json.Marshal(map[string]any{"enabled": true, "endpoint": "https://synthetic.invalid", "stateDir": stateDir, "receiver": map[string]any{"enabled": true}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(configFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	ensure := func(path, executable string) error {
		calls++
		if path != configFile || executable == "" {
			t.Fatal("receiver start lost config path or executable")
		}
		return nil
	}
	for _, event := range []string{"agentStop", "userPromptSubmitted", "worker"} {
		if code := runCLI([]string{event, "--config", configFile}, ensure); code != 0 {
			t.Fatalf("%s hook exited with %d", event, code)
		}
	}
	if calls != 1 {
		t.Fatalf("receiver start attempts = %d, want 1", calls)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("native OTLP hook created legacy worker state: %v", err)
	}
}
