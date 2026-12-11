package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCopilotDefinitionAndVersionBaseline(t *testing.T) {
	for _, name := range []string{"copilot-cli", "copilot-vscode"} {
		p := Get(name)
		if p.Name != name || !p.IsBuiltin() || len(p.ConfigFiles) != 1 || p.ConfigFiles[0] != "~/.obs-agent-connector/"+name+"/gtrace.json" {
			t.Fatalf("missing independent Copilot definition: %#v", p)
		}
	}
	if _, err := Select("copilot"); err == nil {
		t.Fatal("unified Copilot target remained registered")
	}
	p := Get("copilot-vscode")
	if p.Name != "copilot-vscode" || !p.IsBuiltin() || p.ResolveInstall == nil || p.ResolveDiscovery == nil || p.ResolveInstalled == nil {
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
	if _, ok := resolveCopilotDiscovery(Get("copilot-vscode")); ok {
		t.Fatal("old Local files qualified as the new Copilot runtime")
	}
	if _, err := resolveCopilotInstall(Get("copilot-vscode")); err == nil {
		t.Fatal("missing supported products accepted")
	}
}

func TestCopilotCLIVersionOutputWithTrailingPeriod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	home := t.TempDir()
	command := filepath.Join(home, "copilot-vscode")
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
	resolved, ok := resolveCopilotDiscovery(Get("copilot-vscode"))
	if !ok || resolved.AgentCommand != filepath.Join(dir, "bin", "code") {
		t.Fatalf("new VS Code not discovered: %#v %t", resolved, ok)
	}
	if _, ok := resolveCopilotDiscovery(Get("copilot-cli")); ok {
		t.Fatal("VS Code qualified as an installed Copilot CLI")
	}
}

func TestCopilotSharedReceiptKeepsRemovalRetryableAfterActivationCleanup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	managed := filepath.Join(home, ".obs-agent-connector", "copilot-vscode")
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
		"version": 2, "target": "copilot-vscode", "executable": executable, "configFile": configFile,
		"sharedReceiverConfig": sharedConfig,
		"activationVersion":    1,
		"activationFile":       filepath.Join(managed, "activation.json"),
	})
	if err := os.WriteFile(receipt, body, 0600); err != nil {
		t.Fatal(err)
	}
	selected, err := SelectInstalled("copilot-vscode")
	if err != nil || len(selected) != 1 {
		t.Fatal("retained shared receipt could not be selected for a removal retry", err)
	}
	if path, installed := InstalledMarker(Get("copilot-vscode")); !installed || path != receipt {
		t.Fatal("generated activation cleanup hid the retained ownership receipt")
	}
}
