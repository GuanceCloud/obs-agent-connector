package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCopilotDefinitionAndVersionBaseline(t *testing.T) {
	p := Get("copilot")
	if p.Name != "copilot" || !p.IsBuiltin() || p.ResolveInstall == nil || p.ResolveDiscovery == nil || p.ResolveInstalled == nil {
		t.Fatalf("incomplete Copilot definition: %#v", p)
	}
	for _, goos := range []string{"darwin", "linux", "windows"} {
		if !SupportsPlatform(p, goos) {
			t.Fatalf("unsupported platform %s", goos)
		}
	}
	for _, test := range []struct {
		version, minimum string
		want             bool
	}{
		{"1.0.116", MinimumCopilotCLIVersion, false}, {"1.0.117", MinimumCopilotCLIVersion, true},
		{"1.1.0", MinimumCopilotCLIVersion, true}, {"1.147.9", MinimumCopilotVSCodeVersion, false},
		{"1.148.0", MinimumCopilotVSCodeVersion, true}, {"invalid", MinimumCopilotVSCodeVersion, false},
		{"1.149.0-insider", MinimumCopilotVSCodeVersion, true},
	} {
		if got := copilotVersionAtLeast(test.version, test.minimum); got != test.want {
			t.Fatalf("%s >= %s = %t", test.version, test.minimum, got)
		}
	}
}

func TestCopilotOldLocalDirectoryDoesNotQualify(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("COPILOT_BINARY", filepath.Join(home, "missing-copilot"))
	t.Setenv("COPILOT_VSCODE_APP", filepath.Join(home, "missing-code.app"))
	if err := os.MkdirAll(filepath.Join(home, ".vscode", "extensions", "github.copilot-chat-legacy"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, ok := resolveCopilotDiscovery(Get("copilot")); ok {
		t.Fatal("old Local files qualified as the new Copilot runtime")
	}
	if _, err := resolveCopilotInstall(Get("copilot")); err == nil {
		t.Fatal("missing supported products accepted")
	}
}

func TestCopilotCLIVersionOutputWithTrailingPeriod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	home := t.TempDir()
	command := filepath.Join(home, "copilot")
	if err := os.WriteFile(command, []byte("#!/bin/sh\nprintf 'GitHub Copilot CLI 1.0.117.\\nRun copilot update.\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !copilotCommandVersionAtLeast(command, MinimumCopilotCLIVersion) {
		t.Fatal("actual CLI version output not recognized")
	}
}

func TestCopilotDiscoverNewVSCodeWithoutCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("COPILOT_BINARY", filepath.Join(home, "missing"))
	app := filepath.Join(home, "Code.app")
	t.Setenv("COPILOT_VSCODE_APP", app)
	dir := filepath.Join(app, "Contents", "Resources", "app")
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"version":"1.148.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "code"), []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, ok := resolveCopilotDiscovery(Get("copilot"))
	if !ok || resolved.AgentCommand != filepath.Join(dir, "bin", "code") {
		t.Fatalf("new VS Code not discovered: %#v %t", resolved, ok)
	}
}

func TestCopilotInstalledRequiresReceiptHooksAndActivation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	managed := filepath.Join(home, ".obs-agent-connector", "copilot")
	if err := os.MkdirAll(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(home, "runtime with'space")
	if err := os.WriteFile(executable, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	hooksFile := filepath.Join(managed, "fixture-hooks.json")
	registration, _ := json.Marshal(map[string]any{"version": 1, "executable": executable, "hooksFile": hooksFile})
	if err := os.WriteFile(filepath.Join(managed, "registration.json"), registration, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := InstalledMarker(Get("copilot")); ok {
		t.Fatal("receipt alone considered installed")
	}
	hooks := map[string]any{}
	for _, event := range []string{"userPromptSubmitted", "agentStop", "sessionEnd"} {
		hooks[event] = []any{map[string]any{"type": "command", "powershell": "& '" + strings.ReplaceAll(executable, "'", "''") + "' hook copilot " + event}}
	}
	body, _ := json.Marshal(map[string]any{"version": 1, "hooks": hooks})
	if err := os.WriteFile(hooksFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	name := "activate.sh"
	if runtime.GOOS == "windows" {
		name = "activate.ps1"
	}
	if err := os.WriteFile(filepath.Join(managed, name), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if path, ok := InstalledMarker(Get("copilot")); !ok || path != hooksFile {
		t.Fatal("valid registration not detected")
	}
}

func TestCopilotInstalledMatchesReceiptConfigExactly(t *testing.T) {
	for _, test := range []struct {
		name, shell, change string
		want                bool
	}{
		{"bash", "bash", "", true},
		{"powershell", "powershell", "", true},
		{"legacy-bash", "bash", "legacy", true},
		{"legacy-powershell", "powershell", "legacy", true},
		{"wrong-config", "bash", "wrong-config", false},
		{"wrong-powershell-config", "powershell", "wrong-config", false},
		{"suffix-command", "bash", "suffix", false},
		{"missing-receipt-config", "bash", "missing-config", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			managed := filepath.Join(home, ".obs-agent-connector", "copilot")
			if err := os.MkdirAll(managed, 0o700); err != nil {
				t.Fatal(err)
			}
			executable := filepath.Join(home, "runtime with'space")
			configFile := filepath.Join(home, "config with'space", "gtrace.json")
			hooksFile := filepath.Join(managed, "fixture-hooks.json")
			for _, path := range []string{executable, filepath.Join(managed, "activate.sh"), filepath.Join(managed, "activate.ps1")} {
				if err := os.WriteFile(path, []byte("fixture"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			receiptConfig := configFile
			if test.change == "missing-config" {
				receiptConfig = ""
			}
			registration, _ := json.Marshal(map[string]any{"version": 1, "executable": executable, "hooksFile": hooksFile, "configFile": receiptConfig})
			if err := os.WriteFile(filepath.Join(managed, "registration.json"), registration, 0o600); err != nil {
				t.Fatal(err)
			}
			hooks := map[string]any{}
			for _, event := range []string{"userPromptSubmitted", "agentStop", "sessionEnd"} {
				quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
				prefix := ""
				if test.shell == "powershell" {
					quote = func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
					prefix = "& "
				}
				command := prefix + quote(executable) + " hook copilot " + event
				if test.change != "legacy" {
					commandConfig := configFile
					if test.change == "wrong-config" {
						commandConfig += ".other"
					}
					command += " --config " + quote(commandConfig)
				}
				if test.change == "suffix" {
					command += " && echo unrelated"
				}
				hooks[event] = []any{map[string]any{"type": "command", test.shell: command}}
			}
			body, _ := json.Marshal(map[string]any{"version": 1, "hooks": hooks})
			if err := os.WriteFile(hooksFile, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, got := InstalledMarker(Get("copilot")); got != test.want {
				t.Fatalf("installed = %t, want %t", got, test.want)
			}
		})
	}
}

func TestCopilotSharedReceiptKeepsRemovalRetryableAfterActivationCleanup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	managed := filepath.Join(home, ".obs-agent-connector", "copilot")
	if err := os.MkdirAll(managed, 0700); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(home, "obs-agent-connector")
	configFile := filepath.Join(managed, "gtrace.json")
	sharedConfig := filepath.Join(home, "shared-receiver.json")
	for _, path := range []string{executable, configFile, sharedConfig} {
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	receipt := filepath.Join(managed, "registration.json")
	body, _ := json.Marshal(map[string]any{
		"version": 2, "executable": executable, "configFile": configFile,
		"sharedReceiverConfig": sharedConfig,
		"environmentFiles":     []string{filepath.Join(managed, "otel-env.sh"), filepath.Join(managed, "otel-env.ps1")},
	})
	if err := os.WriteFile(receipt, body, 0600); err != nil {
		t.Fatal(err)
	}
	selected, err := SelectInstalled("copilot")
	if err != nil || len(selected) != 1 {
		t.Fatal("retained shared receipt could not be selected for a removal retry", err)
	}
	if path, installed := InstalledMarker(Get("copilot")); !installed || path != receipt {
		t.Fatal("generated activation cleanup hid the retained ownership receipt")
	}
}
