package install

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func windowsCopilotLayoutFixture(t *testing.T, root, payload, commandName string) (string, string) {
	t.Helper()
	app := filepath.Join(root, payload, "resources", "app")
	writeCopilotTestFile(t, filepath.Join(app, "out", "cli.js"), []byte("// Official launcher payload fixture.\n"))
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	native := filepath.Join(app, "node_modules.asar.unpacked", "@microsoft", "copilot-sdk-win32-"+arch, "prebuilds", "win32-"+arch, "copilot-runtime.exe")
	writeCopilotTestFile(t, native, []byte("synthetic native runtime "+payload))
	if err := os.Chmod(native, 0700); err != nil {
		t.Fatal(err)
	}
	command := filepath.Join(root, "bin", commandName)
	relative := `..\`
	if payload != "" {
		relative += payload + `\`
	}
	batch := "@echo off\r\n\"%~dp0..\\Code.exe\" \"%~dp0" + relative + "resources\\app\\out\\cli.js\" %*\r\n"
	writeCopilotTestFile(t, command, []byte(batch))
	return command, native
}

func TestCopilotWindowsSelectedCommandFindsOnlyActivePayload(t *testing.T) {
	t.Setenv("COPILOT_VSCODE_APP", "")
	home := t.TempDir()
	root := filepath.Join(home, "portable editor")
	_, stale := windowsCopilotLayoutFixture(t, root, "older-payload", "code.cmd")
	command, active := windowsCopilotLayoutFixture(t, root, "active-payload", "code.cmd")
	settings := filepath.Join(home, "AppData", "Roaming", "Code", "User", "settings.json")
	writeCopilotTestFile(t, settings, []byte(`{"editor.fontSize":14}`))
	options := CopilotOptions{Target: "copilot-vscode", GOOS: "windows", VSCodeCommand: command, CodexOptions: CodexOptions{Home: home}}
	selected := copilotScopedSettingsFiles(options, home, "windows", copilotRegistration{})
	if len(selected) != 1 || selected[0] != settings {
		t.Fatal("active portable editor did not select its existing settings", selected)
	}
	_, harness, err := prepareCopilotTargets(options, copilotRegistration{}, selected)
	if err != nil || harness == nil || harness.Path != active || harness.Path == stale {
		t.Fatal("selected command did not bind to its active runtime", harness, err)
	}
	if err := os.Remove(active); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(home, "default local")
	t.Setenv("LOCALAPPDATA", local)
	windowsCopilotLayoutFixture(t, filepath.Join(local, "Programs", "Microsoft VS Code"), "", "code.cmd")
	if found := discoverCopilotHarnessRuntime(home, "windows", selected, copilotRegistration{}, command); found != "" {
		t.Fatal("missing active runtime fell back to an unrelated or stale installation", found)
	}
}

func TestCopilotWindowsSelectedCommandSupportsLegacyPayload(t *testing.T) {
	t.Setenv("COPILOT_VSCODE_APP", "")
	home := t.TempDir()
	command, native := windowsCopilotLayoutFixture(t, filepath.Join(home, "editor"), "", "code.cmd")
	if found := discoverCopilotHarnessRuntime(home, "windows", nil, copilotRegistration{}, command); found != native {
		t.Fatal("legacy direct resources/app layout changed", found)
	}
}

func TestCopilotWindowsSelectedCommandPreservesExplicitAndReceiptTargets(t *testing.T) {
	t.Setenv("COPILOT_VSCODE_APP", "")
	home := t.TempDir()
	command, _ := windowsCopilotLayoutFixture(t, filepath.Join(home, "editor"), "active", "code.cmd")
	customer := filepath.Join(home, "customer-runtime.exe")
	settings := filepath.Join(home, "settings.json")
	body, _ := json.Marshal(map[string]string{copilotHarnessRuntimeKey: customer})
	writeCopilotTestFile(t, settings, body)
	if found := discoverCopilotHarnessRuntime(home, "windows", []string{settings}, copilotRegistration{}, command); found != customer {
		t.Fatal("selected editor replaced the customer's explicit runtime", found)
	}
	recorded := filepath.Join(home, "recorded-runtime.exe")
	previous := copilotRegistration{ActivationVersion: copilotScopedActivationVersion, HarnessCommand: recorded}
	if found := discoverCopilotHarnessRuntime(home, "windows", nil, previous, command); found != recorded {
		t.Fatal("selected editor changed receipt precedence", found)
	}
}

func TestCopilotWindowsSelectedCommandRejectsAmbiguousOrEscapingPayloads(t *testing.T) {
	for _, relative := range []string{
		`..\active\resources\app\out\cli.js" "%~dp0..\stale\resources\app\out\cli.js`,
		`..\..\outside\resources\app\out\cli.js`,
		`..\%OTHER%\resources\app\out\cli.js`,
	} {
		t.Run(relative, func(t *testing.T) {
			command := filepath.Join(t.TempDir(), "editor", "bin", "code.cmd")
			writeCopilotTestFile(t, command, []byte(`"%~dp0`+relative+`"`))
			if base, handled := windowsCopilotCommandAppBase(command); !handled || base != "" {
				t.Fatal("unsupported literal payload must not choose an arbitrary target", base, handled)
			}
		})
	}
}

func TestCopilotWindowsSelectedCommandKeepsEditorVariantAndNonWindowsBehavior(t *testing.T) {
	t.Setenv("COPILOT_VSCODE_APP", "")
	home := t.TempDir()
	command, _ := windowsCopilotLayoutFixture(t, filepath.Join(home, "editor"), "active", "code.cmd")
	insiders := filepath.Join(home, "AppData", "Roaming", "Code - Insiders", "User", "settings.json")
	if found := discoverCopilotHarnessRuntime(home, "windows", []string{insiders}, copilotRegistration{}, command); found != "" {
		t.Fatal("stable editor was assigned to an Insiders profile", found)
	}
	app := filepath.Join(home, "explicit mac app")
	t.Setenv("COPILOT_VSCODE_APP", app)
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	native := filepath.Join(app, "Contents", "Resources", "app", "node_modules", "@microsoft", "copilot-sdk-darwin-"+arch, "prebuilds", "darwin-"+arch, "copilot-runtime")
	writeCopilotTestFile(t, native, []byte("synthetic native runtime"))
	if found := discoverCopilotHarnessRuntime(home, "darwin", nil, copilotRegistration{}, command); found != native {
		t.Fatal("Windows command locator affected non-Windows discovery", found)
	}
	writeCopilotTestFile(t, command, []byte(strings.Repeat("x", 65<<10)))
	if base, handled := windowsCopilotCommandAppBase(command); !handled || base != "" {
		t.Fatal("oversized batch input was accepted", base, handled)
	}
}
