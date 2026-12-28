package install

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCopilotWindowsRejectsExplicitBatchTargets(t *testing.T) {
	for _, extension := range []string{".cmd", ".BAT"} {
		for _, selection := range []string{"option", "environment", "harness"} {
			t.Run(extension+"/"+selection, func(t *testing.T) {
				home := t.TempDir()
				batch := filepath.Join(home, "copilot"+extension)
				native := filepath.Join(home, "copilot-runtime.exe")
				writeCopilotTestFile(t, batch, []byte("@echo off\r\n"))
				writeCopilotTestFile(t, native, []byte("isolated native target"))
				for _, path := range []string{batch, native} {
					if err := os.Chmod(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("COPILOT_BINARY", "")
				options := CopilotOptions{Target: "copilot-cli", CodexOptions: CodexOptions{Home: home}, GOOS: "windows", CLICommand: native, HarnessCommand: native}
				switch selection {
				case "option":
					options.CLICommand = batch
				case "environment":
					options.CLICommand = ""
					t.Setenv("COPILOT_BINARY", batch)
				case "harness":
					options.Target = "copilot-vscode"
					options.HarnessCommand = batch
				}
				if _, _, err := prepareCopilotTargets(options, copilotRegistration{}, nil); err == nil || !strings.Contains(err.Error(), "native") || !strings.Contains(err.Error(), ".cmd and .bat") {
					t.Fatal("explicit batch launcher was accepted or did not explain the native executable requirement", err)
				}
			})
		}
	}
}

func TestCopilotWindowsPathBatchDoesNotDisableNativeHarness(t *testing.T) {
	home := t.TempDir()
	batch := filepath.Join(home, "copilot.cmd")
	native := filepath.Join(home, "copilot-runtime.exe")
	writeCopilotTestFile(t, batch, []byte("@echo off\r\n"))
	writeCopilotTestFile(t, native, []byte("isolated native target"))
	for _, path := range []string{batch, native} {
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOOS == "windows" {
		t.Setenv("PATHEXT", ".CMD;.EXE")
	} else if err := os.Symlink(batch, filepath.Join(home, "copilot")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", home)
	t.Setenv("COPILOT_BINARY", "")
	options := CopilotOptions{Target: "copilot-vscode", CodexOptions: CodexOptions{Home: home}, GOOS: "windows", HarnessCommand: native}
	cli, harness, err := prepareCopilotTargets(options, copilotRegistration{}, nil)
	if err != nil || cli != nil || harness == nil || harness.Path != native {
		t.Fatal("PATH batch wrapper blocked an available native Harness", cli, harness, err)
	}
	options.Target = "copilot-cli"
	options.HarnessCommand = ""
	t.Setenv("COPILOT_VSCODE_APP", filepath.Join(home, "missing-editor"))
	if _, _, err := prepareCopilotTargets(options, copilotRegistration{}, nil); err == nil || !strings.Contains(err.Error(), "Windows .exe") {
		t.Fatal("batch-only discovery did not explain the required native executable", err)
	}
}

func TestCopilotNonWindowsScriptTargetsRemainSupported(t *testing.T) {
	home := t.TempDir()
	script := filepath.Join(home, "renamed-copilot.cmd")
	writeCopilotTestFile(t, script, []byte("#!/bin/sh\nexit 0\n"))
	if err := os.Chmod(script, 0700); err != nil {
		t.Fatal(err)
	}
	options := CopilotOptions{Target: "copilot-cli", CodexOptions: CodexOptions{Home: home}, GOOS: "linux", CLICommand: script, HarnessCommand: script}
	cli, harness, err := prepareCopilotTargets(options, copilotRegistration{}, nil)
	if err != nil || cli == nil || harness != nil || cli.Path != script {
		t.Fatal("Windows batch restriction affected non-Windows script targets", err)
	}
}
