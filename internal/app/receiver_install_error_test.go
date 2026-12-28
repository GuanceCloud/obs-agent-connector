package app

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/agent"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
)

func TestReceiverInstallPortHintMatchesPlatform(t *testing.T) {
	checks := map[string]string{
		"darwin":  "lsof -nP -iTCP:14318 -sTCP:LISTEN",
		"linux":   "ss -ltnp 'sport = :14318'",
		"windows": "Get-NetTCPConnection -LocalPort 14318 -State Listen | Select-Object LocalAddress, LocalPort, OwningProcess",
	}
	for platform, check := range checks {
		t.Run(platform, func(t *testing.T) {
			cause := &receiver.ListenAddressError{Address: "127.0.0.1:14318", Err: syscall.EADDRINUSE}
			got, ok := receiverInstallPortHint(fmt.Errorf("start shared Copilot ingress: %w", cause), "copilot-cli", platform, false)
			if !ok {
				t.Fatal("missing listener recovery hint")
			}
			for _, want := range []string{
				"shared receiver cannot start because 127.0.0.1:14318 is already in use.",
				"Copilot CLI installation failed.", check,
				"obs-agent-connector receiver configure --listen 127.0.0.1:24318 --enabled=false",
				"obs-agent-connector install copilot-cli",
				"24318 is an example. Choose an available port on your machine.",
				"Reuse your original upload options",
			} {
				if !strings.Contains(got.Error(), want) {
					t.Errorf("missing %q in:\n%s", want, got)
				}
			}
			for other, command := range checks {
				if other != platform && strings.Contains(got.Error(), command) {
					t.Errorf("included %s command on %s", other, platform)
				}
			}
			var bind *receiver.ListenAddressError
			if !errors.As(got, &bind) || bind != cause || !errors.Is(got, syscall.EADDRINUSE) {
				t.Fatal("recovery hint lost the original error chain")
			}
		})
	}
}

func TestReceiverInstallPortHintRetainsCustomAddressAndConfiguration(t *testing.T) {
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", filepath.Join(t.TempDir(), "connector", "config.json"))
	configPath := filepath.Join(t.TempDir(), "receiver space's $() `literal`", "config.json")
	for _, platform := range []string{"darwin", "linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			cause := &receiver.ListenAddressError{Address: "[::1]:24318", ConfigPath: configPath, Err: syscall.EADDRINUSE}
			got, ok := receiverInstallPortHint(cause, "copilot-vscode", platform, true)
			if !ok {
				t.Fatal("missing listener recovery hint")
			}
			quote := shellQuote
			if platform == "windows" {
				quote = powershellSingleQuote
			}
			for _, want := range []string{
				"--config " + quote(configPath), "--listen " + quote("[::1]:24319"),
				"Copilot for VS Code update failed.", "obs-agent-connector update copilot-vscode",
				"24319 is an example.",
			} {
				if !strings.Contains(got.Error(), want) {
					t.Errorf("missing %q in:\n%s", want, got)
				}
			}
			if strings.Contains(got.Error(), "obs-agent-connector install ") || strings.Contains(got.Error(), "original upload options") {
				t.Fatal("update failure suggested a configuration-changing installation")
			}
		})
	}
}

func TestReceiverInstallPortHintUsesDefaultConfigurationImplicitly(t *testing.T) {
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	configPath, err := receiver.DefaultConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	got, ok := receiverInstallPortHint(&receiver.ListenAddressError{
		Address: "127.0.0.1:14318", ConfigPath: configPath, Err: syscall.EADDRINUSE,
	}, "copilot-cli", "linux", false)
	if !ok || strings.Contains(got.Error(), "--config") {
		t.Fatalf("default configuration added an unnecessary override: %v", got)
	}
}

func TestReceiverInstallPortHintKeepsOtherFailuresAccurate(t *testing.T) {
	cause := &receiver.ListenAddressError{Address: "127.0.0.1:14318", Err: syscall.EACCES}
	got, ok := receiverInstallPortHint(cause, "copilot-cli", "windows", false)
	if !ok || !strings.Contains(got.Error(), "permissions") || strings.Contains(got.Error(), "already in use") {
		t.Fatalf("permission failure was mislabeled as a port conflict: %v", got)
	}
	rollback := errors.New("restore managed settings failed")
	combined := fmt.Errorf("start shared Copilot ingress: %w; rollback: %w", cause, rollback)
	got, ok = receiverInstallPortHint(combined, "copilot-cli", "linux", false)
	if !ok || !strings.Contains(got.Error(), rollback.Error()) || !errors.Is(got, rollback) {
		t.Fatalf("recovery hint hid the rollback failure: %v", got)
	}
	for _, unrelated := range []error{nil, errors.New("invalid TLS certificate"), errors.New("service manager unavailable")} {
		if got, ok := receiverInstallPortHint(unrelated, "copilot-cli", "linux", false); ok || got != nil {
			t.Fatalf("unrelated startup failure received a port hint: %v", got)
		}
	}
}

func TestCopilotInstallPortFailureRestoresManagedFiles(t *testing.T) {
	for _, target := range []string{"copilot-cli", "copilot-vscode"} {
		t.Run(target, func(t *testing.T) {
			home, settings, _ := copilotAppTestEnvironment(t)
			t.Setenv("SHELL", "/bin/zsh")
			originals := map[string][]byte{
				settings:                      []byte("{\n // User preference.\n \"editor.fontSize\": 18\n}\n"),
				filepath.Join(home, ".zshrc"): []byte("# User shell configuration\n"),
				filepath.Join(home, ".obs-agent-connector", "claude", "gtrace.json"): []byte(`{"endpoint":"https://other-agent.invalid","enabled":true}`),
			}
			for path, body := range originals {
				writeCopilotAppTestFile(t, path, body)
			}
			startCopilotReceiver = func(configFile, executable string) error {
				if !strings.HasPrefix(configFile, home+string(os.PathSeparator)) || !strings.HasPrefix(executable, home+string(os.PathSeparator)) {
					t.Fatal("startup escaped the isolated installation")
				}
				return &receiver.ListenAddressError{Address: "127.0.0.1:14318", ConfigPath: configFile, Err: syscall.EADDRINUSE}
			}
			var installErr error
			output := captureStdout(t, func() {
				installErr = installOne(pluginDownloadConfig{}, agent.Get(target), installInput{
					Endpoint: "https://collector.invalid", XToken: "synthetic-not-for-output",
					AgentID: "synthetic-port-test", AgentName: "Port Test",
				})
			})
			if installErr == nil || !strings.Contains(installErr.Error(), "obs-agent-connector install "+target) {
				t.Fatalf("installation did not return target-specific recovery: %v", installErr)
			}
			if strings.Contains(output, "installed") || strings.Contains(output+installErr.Error(), "synthetic-not-for-output") {
				t.Fatalf("installation claimed success or exposed upload credentials: %s\n%v", output, installErr)
			}
			for path, body := range originals {
				if !bytes.Equal(readCopilotAppTestFile(t, path), body) {
					t.Errorf("failed installation changed %s", path)
				}
			}
			if _, err := os.Stat(filepath.Join(home, ".obs-agent-connector", target, "registration.json")); !os.IsNotExist(err) {
				t.Fatalf("failed installation retained target registration: %v", err)
			}
		})
	}
}
