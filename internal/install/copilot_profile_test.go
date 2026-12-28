package install

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestCopilotProfileIsScopedAndRestoresUserEdits(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, ".bashrc")
	baseline := []byte("export KEEP=untouched")
	writeCopilotTestFile(t, profile, baseline)
	executable := filepath.Join(home, "connector with'quotes")
	configFile := filepath.Join(home, "config with'quotes.json")
	entries, err := prepareCopilotScopedProfiles(home, "linux", executable, configFile, "/vendor/copilot", []string{profile}, nil)
	if err != nil || len(entries) != 1 {
		t.Fatalf("profile preparation: %v", err)
	}
	entry := entries[0]
	if bytes.Contains(entry.Block, []byte("export OTEL_")) || !bytes.Contains(entry.Block, []byte("internal copilot-launch")) {
		t.Fatal("profile changes global telemetry or does not use the scoped launcher")
	}
	writeCopilotTestFile(t, profile, entry.Installed)
	again, err := prepareCopilotScopedProfiles(home, "linux", executable, configFile, "/vendor/copilot", nil, entries)
	if err != nil || len(again) != 1 || !bytes.Equal(again[0].Installed, entry.Installed) {
		t.Fatal("reinstall duplicated or changed the launcher")
	}
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(executable, []byte("#!/bin/sh\nprintf '%s\\000' \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		command := exec.Command("bash", "-c", `. "$1"; copilot --model 'value with spaces'`, "test", profile)
		command.Env = []string{"PATH=/usr/bin:/bin"}
		output, err := command.Output()
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"internal", "copilot-launch", "--activation", configFile, "--surface", "cli", "--fallback", "/vendor/copilot", "--", "--model", "value with spaces", ""}
		if !reflect.DeepEqual(strings.Split(string(output), "\x00"), want) {
			t.Fatalf("profile interpreted literal arguments: %q", output)
		}
	}
	later := []byte("\nexport LATER=preserved\n")
	writeCopilotTestFile(t, profile, append(append([]byte(nil), entry.Installed...), later...))
	if err := removeCopilotProfiles(entries); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readCopilotTestFile(t, profile), append(baseline, later...)) {
		t.Fatal("removal lost subsequent profile edits")
	}
}

func TestCopilotProfileConflictsAndEditedBlocksArePreserved(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, ".zshrc")
	for _, body := range []string{"copilot() { echo user; }\n", "function copilot { echo user; }\n", "alias copilot='echo user'\n", "Set-Alias -Name copilot user\n"} {
		writeCopilotTestFile(t, profile, []byte(body))
		if _, err := prepareCopilotScopedProfiles(home, "linux", "/connector", "/config", "/vendor/copilot", []string{profile}, nil); err == nil {
			t.Fatalf("conflicting profile accepted: %s", body)
		}
		if string(readCopilotTestFile(t, profile)) != body {
			t.Fatal("conflict modified the user's profile")
		}
	}
	writeCopilotTestFile(t, profile, nil)
	entries, err := prepareCopilotScopedProfiles(home, "linux", "/connector", "/config", "/vendor/copilot", []string{profile}, nil)
	if err != nil {
		t.Fatal(err)
	}
	edited := bytes.Replace(entries[0].Installed, []byte("/connector"), []byte("/user-choice"), 1)
	writeCopilotTestFile(t, profile, edited)
	if _, err := prepareCopilotScopedProfiles(home, "linux", "/connector", "/config", "/vendor/copilot", nil, entries); err == nil {
		t.Fatal("update overwrote an edited launcher")
	}
	if err := removeCopilotProfiles(entries); err != nil || !bytes.Equal(edited, readCopilotTestFile(t, profile)) {
		t.Fatal("removal overwrote the edited launcher")
	}
}

func TestCopilotProfileCreationAndPowerShellQuoting(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, "profile.ps1")
	entries, err := prepareCopilotScopedProfiles(home, "windows", `C:\User's Files\connector.exe`, `C:\User's Files\gtrace.json`, "/vendor/copilot", []string{profile}, nil)
	if err != nil || len(entries) != 1 {
		t.Fatal(err)
	}
	if !bytes.Contains(entries[0].Installed, []byte(`& 'C:\User''s Files\connector.exe' internal copilot-launch`)) || !bytes.Contains(entries[0].Installed, []byte(" -- @args")) {
		t.Fatal("PowerShell launcher lost literal quoting or argument forwarding")
	}
	writeCopilotTestFile(t, profile, entries[0].Installed)
	if err := removeCopilotProfiles(entries); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatal("unchanged connector-created profile remains after removal")
	}
}

func TestCopilotZshProfileRespectsIsolatedZdotdir(t *testing.T) {
	home := t.TempDir()
	directory := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("ZDOTDIR", directory)
	if got := defaultCopilotProfiles(home, "darwin"); !reflect.DeepEqual(got, []string{filepath.Join(directory, ".zshrc")}) {
		t.Fatalf("absolute ZDOTDIR was ignored: %v", got)
	}
	otherHome := t.TempDir()
	if got := defaultCopilotProfiles(otherHome, "darwin"); !reflect.DeepEqual(got, []string{filepath.Join(otherHome, ".zshrc")}) {
		t.Fatalf("isolated home inherited another user's ZDOTDIR: %v", got)
	}
	t.Setenv("ZDOTDIR", "relative")
	if got := defaultCopilotProfiles(home, "darwin"); !reflect.DeepEqual(got, []string{filepath.Join(home, ".zshrc")}) {
		t.Fatalf("relative ZDOTDIR was used: %v", got)
	}
}
