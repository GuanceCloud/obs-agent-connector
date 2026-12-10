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
	entries, err := prepareCopilotProfiles(home, "linux", executable, configFile, []string{profile}, nil)
	if err != nil || len(entries) != 1 {
		t.Fatalf("profile preparation: %v", err)
	}
	entry := entries[0]
	if bytes.Contains(entry.Block, []byte("export OTEL_")) || !bytes.Contains(entry.Block, []byte("hook copilot launch")) {
		t.Fatal("profile changes global telemetry or does not use the scoped launcher")
	}
	writeCopilotTestFile(t, profile, entry.Installed)
	again, err := prepareCopilotProfiles(home, "linux", executable, configFile, nil, entries)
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
		want := []string{"hook", "copilot", "launch", "--config", configFile, "--", "--model", "value with spaces", ""}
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
		if _, err := prepareCopilotProfiles(home, "linux", "/connector", "/config", []string{profile}, nil); err == nil {
			t.Fatalf("conflicting profile accepted: %s", body)
		}
		if string(readCopilotTestFile(t, profile)) != body {
			t.Fatal("conflict modified the user's profile")
		}
	}
	writeCopilotTestFile(t, profile, nil)
	entries, err := prepareCopilotProfiles(home, "linux", "/connector", "/config", []string{profile}, nil)
	if err != nil {
		t.Fatal(err)
	}
	edited := bytes.Replace(entries[0].Installed, []byte("/connector"), []byte("/user-choice"), 1)
	writeCopilotTestFile(t, profile, edited)
	if _, err := prepareCopilotProfiles(home, "linux", "/connector", "/config", nil, entries); err == nil {
		t.Fatal("update overwrote an edited launcher")
	}
	if err := removeCopilotProfiles(entries); err != nil || !bytes.Equal(edited, readCopilotTestFile(t, profile)) {
		t.Fatal("removal overwrote the edited launcher")
	}
}

func TestCopilotProfileCreationAndPowerShellQuoting(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, "profile.ps1")
	entries, err := prepareCopilotProfiles(home, "windows", `C:\User's Files\connector.exe`, `C:\User's Files\gtrace.json`, []string{profile}, nil)
	if err != nil || len(entries) != 1 {
		t.Fatal(err)
	}
	if !bytes.Contains(entries[0].Installed, []byte(`& 'C:\User''s Files\connector.exe' hook copilot launch`)) || !bytes.Contains(entries[0].Installed, []byte(" -- @args")) {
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

func TestCopilotEnvironmentProfilePreservesCommandAndLiteralValues(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	home := t.TempDir()
	profile := filepath.Join(home, ".bashrc")
	baseline := []byte("copilot() { printf 'user-function\\000'; }\nalias user_alias='echo unchanged'\n")
	writeCopilotTestFile(t, profile, baseline)
	sentinel := filepath.Join(home, "must-not-exist")
	value := filepath.Join(home, "native file'with $HOME $(touch "+sentinel+") `touch "+sentinel+"`.jsonl")
	values := map[string]string{"COPILOT_OTEL_FILE_EXPORTER_PATH": value, "COPILOT_OTEL_EXPORTER_TYPE": "file"}
	entries, err := prepareCopilotEnvironmentProfiles(home, "linux", values, []string{profile}, nil)
	if err != nil || len(entries) != 1 {
		t.Fatalf("prepare environment profile: %v", err)
	}
	entry := entries[0]
	if !bytes.HasPrefix(entry.Installed, baseline) || bytes.Contains(entry.Block, []byte("copilot()")) || bytes.Contains(entry.Block, []byte("hook copilot")) || bytes.Contains(entry.Block, []byte("export OTEL_")) {
		t.Fatal("environment block changed the command or exported generic OTel configuration")
	}
	if bytes.Index(entry.Block, []byte("EXPORTER_TYPE")) > bytes.Index(entry.Block, []byte("FILE_EXPORTER_PATH")) {
		t.Fatal("environment variables are not sorted")
	}
	writeCopilotTestFile(t, profile, entry.Installed)
	again, err := prepareCopilotEnvironmentProfiles(home, "linux", values, nil, entries)
	if err != nil || len(again) != 1 || !bytes.Equal(again[0].Installed, entry.Installed) {
		t.Fatalf("reinstall changed the environment block: %v", err)
	}
	probe := filepath.Join(home, "renamed-copilot")
	writeCopilotTestFile(t, probe, []byte("#!/bin/sh\nprintf '%s\\000' \"$COPILOT_OTEL_EXPORTER_TYPE\" \"$COPILOT_OTEL_FILE_EXPORTER_PATH\" \"$@\"\n"))
	if err := os.Chmod(probe, 0o700); err != nil {
		t.Fatal(err)
	}
	want := []string{"user-function", "file", value, "literal argument", ""}
	for _, shell := range []string{"bash", "zsh"} {
		t.Run(shell, func(t *testing.T) {
			executable, err := exec.LookPath(shell)
			if err != nil {
				t.Skipf("%s is not installed", shell)
			}
			arguments := []string{"-f", "-c"}
			if shell == "bash" {
				arguments = []string{"--noprofile", "--norc", "-c"}
			}
			arguments = append(arguments, `. "$1"; copilot; "$2" 'literal argument'`, "test", profile, probe)
			command := exec.Command(executable, arguments...)
			command.Env = []string{"PATH=/usr/bin:/bin"}
			output, err := command.Output()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(strings.Split(string(output), "\x00"), want) {
				t.Fatalf("environment or command was changed: %q", output)
			}
		})
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatal("profile evaluated a command embedded in an environment value")
	}
}

func TestCopilotEnvironmentProfileMigratesLauncherAndRestoresLaterEdits(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, ".bashrc")
	baseline := []byte("export KEEP=original")
	writeCopilotTestFile(t, profile, baseline)
	old, err := prepareCopilotProfiles(home, "linux", "/connector", "/config", []string{profile}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeCopilotTestFile(t, profile, old[0].Installed)
	values := map[string]string{"COPILOT_OTEL_EXPORTER_TYPE": "file", "COPILOT_OTEL_FILE_EXPORTER_PATH": filepath.Join(home, "native.jsonl")}
	entries, err := prepareCopilotEnvironmentProfiles(home, "linux", values, nil, old)
	if err != nil || len(entries) != 1 {
		t.Fatalf("migrate launcher: %v", err)
	}
	if bytes.Contains(entries[0].Installed, []byte("hook copilot launch")) || bytes.Count(entries[0].Installed, []byte(copilotProfileBegin)) != 1 {
		t.Fatal("migration kept or duplicated the launcher")
	}
	later := []byte("\nexport LATER=user\n")
	writeCopilotTestFile(t, profile, append(append([]byte(nil), entries[0].Installed...), later...))
	if err := removeCopilotProfiles(entries); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readCopilotTestFile(t, profile), append(baseline, later...)) {
		t.Fatal("removal restored the old launcher or lost unrelated edits")
	}
}

func TestCopilotEnvironmentProfilePreservesAliasesAndEditedBlocks(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, ".zshrc")
	values := map[string]string{"COPILOT_OTEL_EXPORTER_TYPE": "file", "COPILOT_OTEL_FILE_EXPORTER_PATH": filepath.Join(home, "native.jsonl")}
	for _, baseline := range []string{"alias copilot='my-custom-copilot'\n", "function copilot { echo user; }\n", "Set-Alias -Name copilot custom\n"} {
		writeCopilotTestFile(t, profile, []byte(baseline))
		entries, err := prepareCopilotEnvironmentProfiles(home, "linux", values, []string{profile}, nil)
		if err != nil || !bytes.HasPrefix(entries[0].Installed, []byte(baseline)) {
			t.Fatalf("user command definition prevented environment setup: %v", err)
		}
	}
	writeCopilotTestFile(t, profile, nil)
	entries, err := prepareCopilotEnvironmentProfiles(home, "linux", values, []string{profile}, nil)
	if err != nil {
		t.Fatal(err)
	}
	edited := bytes.Replace(entries[0].Installed, []byte("='file'"), []byte("='user-choice'"), 1)
	writeCopilotTestFile(t, profile, edited)
	if _, err := prepareCopilotEnvironmentProfiles(home, "linux", values, nil, entries); err == nil {
		t.Fatal("reinstall overwrote a user-edited telemetry block")
	}
	if err := removeCopilotProfiles(entries); err != nil || !bytes.Equal(edited, readCopilotTestFile(t, profile)) {
		t.Fatal("removal overwrote a user-edited telemetry block")
	}
}

func TestCopilotEnvironmentProfilePowerShellAndRemoval(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, "profile.ps1")
	values := map[string]string{"COPILOT_OTEL_EXPORTER_TYPE": "file", "COPILOT_OTEL_FILE_EXPORTER_PATH": "C:\\User's Files\\$HOME `literal`.jsonl"}
	entries, err := prepareCopilotEnvironmentProfiles(home, "windows", values, []string{profile}, nil)
	if err != nil || len(entries) != 1 {
		t.Fatalf("prepare PowerShell environment: %v", err)
	}
	if !bytes.Contains(entries[0].Block, []byte("$env:COPILOT_OTEL_FILE_EXPORTER_PATH = 'C:\\User''s Files\\$HOME `literal`.jsonl'")) || bytes.Contains(entries[0].Block, []byte("function")) || bytes.Contains(entries[0].Block, []byte("$env:OTEL_")) {
		t.Fatal("PowerShell environment lost literal quoting or changed command resolution")
	}
	writeCopilotTestFile(t, profile, entries[0].Installed)
	if err := removeCopilotProfiles(entries); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatal("unchanged connector-created profile remains after removal")
	}
}

func TestCopilotEnvironmentProfileSupportsExplicitDisable(t *testing.T) {
	home := t.TempDir()
	values := map[string]string{"COPILOT_OTEL_EXPORTER_TYPE": "file", "COPILOT_OTEL_FILE_EXPORTER_PATH": filepath.Join(home, "native.jsonl"), "COPILOT_OTEL_ENABLED": "false"}
	entries, err := prepareCopilotEnvironmentProfiles(home, "linux", values, []string{filepath.Join(home, ".bashrc")}, nil)
	if err != nil || len(entries) != 1 {
		t.Fatalf("prepare disabled environment: %v", err)
	}
	if !bytes.Contains(entries[0].Block, []byte("export COPILOT_OTEL_ENABLED='false'")) {
		t.Fatal("disabled telemetry was not exported")
	}
}

func TestCopilotEnvironmentProfileRecoversBeforeMigrationWrite(t *testing.T) {
	for _, originalExists := range []bool{false, true} {
		t.Run(map[bool]string{false: "created", true: "existing"}[originalExists], func(t *testing.T) {
			home := t.TempDir()
			profile := filepath.Join(home, ".bashrc")
			var baseline []byte
			if originalExists {
				baseline = []byte("export KEEP=original\n")
				writeCopilotTestFile(t, profile, baseline)
			}
			old, err := prepareCopilotProfiles(home, "linux", "/connector", "/config", []string{profile}, nil)
			if err != nil {
				t.Fatal(err)
			}
			writeCopilotTestFile(t, profile, old[0].Installed)
			values := map[string]string{"COPILOT_OTEL_EXPORTER_TYPE": "file", "COPILOT_OTEL_FILE_EXPORTER_PATH": filepath.Join(home, "native.jsonl")}
			pending, err := prepareCopilotEnvironmentProfiles(home, "linux", values, nil, old)
			if err != nil || !bytes.Equal(pending[0].BeforeBlock, old[0].Block) {
				t.Fatalf("migration did not retain its prior block: %v", err)
			}
			// The receipt was saved, but the profile still contains the old block.
			retried, err := prepareCopilotEnvironmentProfiles(home, "linux", values, nil, pending)
			if err != nil || !bytes.Equal(retried[0].Installed, pending[0].Installed) {
				t.Fatalf("interrupted migration could not be retried: %v", err)
			}
			if err := removeCopilotProfiles(pending); err != nil {
				t.Fatal(err)
			}
			if originalExists {
				if !bytes.Equal(readCopilotTestFile(t, profile), baseline) {
					t.Fatal("interrupted migration lost the original profile")
				}
			} else if _, err := os.Stat(profile); !os.IsNotExist(err) {
				t.Fatal("interrupted migration left the old launcher profile")
			}
		})
	}
}

func TestCopilotEnvironmentProfileDoesNotRecreateDeletedProfileOnRemoval(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, ".bashrc")
	values := map[string]string{"COPILOT_OTEL_EXPORTER_TYPE": "file", "COPILOT_OTEL_FILE_EXPORTER_PATH": filepath.Join(home, "native.jsonl")}
	first, err := prepareCopilotEnvironmentProfiles(home, "linux", values, []string{profile}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A stale receipt remains after the user removed the managed profile.
	second, err := prepareCopilotEnvironmentProfiles(home, "linux", values, nil, first)
	if err != nil || second[0].OriginalExists {
		t.Fatalf("a removed profile was recorded as preexisting: %v", err)
	}
	writeCopilotTestFile(t, profile, second[0].Installed)
	if err := removeCopilotProfiles(second); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatal("removal recreated a user-deleted profile")
	}
}

func TestCopilotEnvironmentProfileRejectsUnsafeVariablesAndValues(t *testing.T) {
	for _, values := range []map[string]string{
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://localhost"},
		{"COPILOT_OTEL_EXPORTER_TYPE;touch /tmp/file": "file"},
		{"COPILOT_OTEL_EXPORTER_TYPE": "file\nmalicious"},
		{"COPILOT_OTEL_FILE_EXPORTER_PATH": "file\x00.jsonl"},
	} {
		home := t.TempDir()
		profile := filepath.Join(home, ".bashrc")
		if _, err := prepareCopilotEnvironmentProfiles(home, "linux", values, []string{profile}, nil); err == nil {
			t.Fatalf("unsafe environment accepted: %#v", values)
		}
		if _, err := os.Stat(profile); !os.IsNotExist(err) {
			t.Fatal("validation wrote a profile")
		}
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
