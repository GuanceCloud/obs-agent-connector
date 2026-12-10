package install

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func copilotTestOptions(t *testing.T) CopilotOptions {
	t.Helper()
	home := t.TempDir()
	source := filepath.Join(home, "source space's", "obs-agent-connector")
	if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("test binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	return CopilotOptions{CodexOptions: CodexOptions{
		Home: home, SourceExecutable: source, DestinationExecutable: source,
		Endpoint: "https://example.invalid", XToken: "fixture-token", CaptureContent: "preview",
	}, CopilotHome: filepath.Join(home, "copilot custom"), VSCodeSettingsFiles: []string{filepath.Join(home, "vscode", "settings.json")}}
}

func writeCopilotTestFile(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readCopilotTestFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestCopilotInstallAndRemoveRestoreJSONCAndKeepLocal(t *testing.T) {
	options := copilotTestOptions(t)
	settings := options.VSCodeSettingsFiles[0]
	original := []byte("{\n // keep comment and old Local settings\n \"github.copilot.chat.otel.enabled\": false,\n \"chat.agentHost.otel.enabled\": false,\n \"theme\": {\"url\": \"https://example.invalid/a//b\",},\n}\n")
	writeCopilotTestFile(t, settings, original)
	cliFile := filepath.Join(options.Home, ".obs-agent-connector", "copilot", "native", "copilot.jsonl")
	writeCopilotTestFile(t, cliFile, []byte("existing native data\n"))
	result, err := installCopilotLegacy(options)
	if err != nil {
		t.Fatal(err)
	}
	if result.ConfigFile != filepath.Join(options.Home, ".obs-agent-connector", "copilot", "gtrace.json") || !result.Configured {
		t.Fatalf("unexpected result: %#v", result)
	}
	if len(result.HooksFiles) != 2 || result.HooksFiles[1] != filepath.Join(options.Home, ".copilot", "hooks", "obs-agent-connector.json") {
		t.Fatalf("custom CLI home did not register default VS Code home: %v", result.HooksFiles)
	}
	next := readCopilotTestFile(t, settings)
	if !bytes.Contains(next, []byte("keep comment")) || !bytes.Contains(next, []byte(`"github.copilot.chat.otel.enabled": false`)) {
		t.Fatalf("unrelated JSONC/Local settings changed: %s", next)
	}
	_, values, _, _, err := copilotJSONC(next)
	if err != nil || string(values["chat.agentHost.otel.enabled"]) != "true" {
		t.Fatalf("new Harness settings not written: %s, %v", next, err)
	}
	if string(readCopilotTestFile(t, cliFile)) != "existing native data\n" {
		t.Fatal("install truncated native file")
	}
	activation := readCopilotTestFile(t, result.CLIActivationFile)
	if !bytes.Contains(activation, []byte("hook copilot env sh")) || bytes.Contains(activation, []byte("fixture-token")) {
		t.Fatalf("activation must dynamically load safe native flags: %s", activation)
	}
	hooks, err := readJSONObject(result.HooksFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range copilotHookEvents {
		entry := hooks["hooks"].(map[string]any)[event].([]any)[0].(map[string]any)
		if entry["bash"] != copilotHookCommand(result.Executable, event, result.ConfigFile) || entry["powershell"] != copilotPowerShellHookCommand(result.Executable, event, result.ConfigFile) {
			t.Fatalf("platform commands not safely quoted: %#v", entry)
		}
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(cliFile)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("native file mode %o", info.Mode().Perm())
		}
	}
	removed, err := RemoveAdapter("copilot", options.Home, RemoveOptions{PurgeManaged: true})
	if err != nil {
		t.Fatal(err)
	}
	if !removed.HookRemoved || !removed.ManagedFilesRemoved {
		t.Fatalf("unexpected remove result: %#v", removed)
	}
	if got := readCopilotTestFile(t, settings); !bytes.Equal(got, original) {
		t.Fatalf("unmodified settings did not restore byte-for-byte:\n%s", got)
	}
	if _, err := os.Stat(result.HooksFile); !os.IsNotExist(err) {
		t.Fatal("managed Hook file remains")
	}
	for _, path := range result.HooksFiles {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("registered Hook remains after removal: %s", path)
		}
	}
	if _, err := os.Stat(filepath.Dir(result.ConfigFile)); !os.IsNotExist(err) {
		t.Fatal("managed directory remains")
	}
}

func TestCopilotUpdateNoConfigPreservesSettingsAndCredentials(t *testing.T) {
	options := copilotTestOptions(t)
	writeCopilotTestFile(t, options.VSCodeSettingsFiles[0], []byte("{\n // comment\n \"editor.fontSize\": 14,\n}\n"))
	first, err := installCopilotLegacy(options)
	if err != nil {
		t.Fatal(err)
	}
	configBefore := readCopilotTestFile(t, first.ConfigFile)
	settingsBefore := readCopilotTestFile(t, options.VSCodeSettingsFiles[0])
	options.NoConfig = true
	options.Endpoint = "https://ignored.invalid"
	options.XToken = "ignored-token"
	options.CaptureContent = "none"
	for i := 0; i < 2; i++ {
		result, err := installCopilotLegacy(options)
		if err != nil || result.Configured {
			t.Fatalf("update: %#v %v", result, err)
		}
	}
	if !bytes.Equal(configBefore, readCopilotTestFile(t, first.ConfigFile)) || !bytes.Equal(settingsBefore, readCopilotTestFile(t, options.VSCodeSettingsFiles[0])) {
		t.Fatal("no-config changed runtime settings")
	}
	hooks, _ := readJSONObject(first.HooksFile)
	for _, event := range copilotHookEvents {
		if count := len(hooks["hooks"].(map[string]any)[event].([]any)); count != 1 {
			t.Fatalf("duplicate Hook %s: %d", event, count)
		}
	}
}

func TestCopilotReconcileAndRemovePreserveLaterUserEdits(t *testing.T) {
	options := copilotTestOptions(t)
	settings := options.VSCodeSettingsFiles[0]
	writeCopilotTestFile(t, settings, []byte("{\n // initial\n \"editor.fontSize\": 14\n}\n"))
	result, err := installCopilotLegacy(options)
	if err != nil {
		t.Fatal(err)
	}
	body := readCopilotTestFile(t, settings)
	custom := json.RawMessage(`"/user/chosen/native.jsonl"`)
	fontSize := json.RawMessage(`18`)
	body, err = patchCopilotJSONC(body, map[string]*json.RawMessage{"chat.agentHost.otel.outfile": &custom, "editor.fontSize": &fontSize})
	if err != nil {
		t.Fatal(err)
	}
	writeCopilotTestFile(t, settings, body)
	config, _, _ := readJSONObjectIfExists(result.ConfigFile)
	config["captureContent"], config["enabled"] = "none", false
	if err := writeJSONAtomic(result.ConfigFile, config); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileCopilotSettings(options.Home); err != nil {
		t.Fatal(err)
	}
	_, values, _, _, err := copilotJSONC(readCopilotTestFile(t, settings))
	if err != nil || string(values["chat.agentHost.otel.outfile"]) != string(custom) || string(values["chat.agentHost.otel.enabled"]) != "false" || string(values["chat.agentHost.otel.captureContent"]) != "false" {
		t.Fatalf("reconcile changed user edits or did not disable: %#v %v", values, err)
	}
	if _, err := RemoveAdapter("copilot", options.Home, RemoveOptions{PurgeManaged: true}); err != nil {
		t.Fatal(err)
	}
	body = readCopilotTestFile(t, settings)
	_, values, _, _, err = copilotJSONC(body)
	if err != nil || string(values["chat.agentHost.otel.outfile"]) != string(custom) || string(values["editor.fontSize"]) != "18" || !bytes.Contains(body, []byte("initial")) {
		t.Fatalf("remove lost user edits/comments: %s %v", body, err)
	}
	if _, exists := values["chat.agentHost.otel.enabled"]; exists {
		t.Fatal("managed enabled setting remains")
	}
}

func TestCopilotInvalidSettingsFailsBeforeRegistration(t *testing.T) {
	options := copilotTestOptions(t)
	bad := []byte("{ /* unterminated")
	writeCopilotTestFile(t, options.VSCodeSettingsFiles[0], bad)
	if _, err := installCopilotLegacy(options); err == nil {
		t.Fatal("invalid JSONC accepted")
	}
	if !bytes.Equal(readCopilotTestFile(t, options.VSCodeSettingsFiles[0]), bad) {
		t.Fatal("invalid settings changed")
	}
	if _, err := os.Stat(filepath.Join(options.CopilotHome, "hooks", "obs-agent-connector.json")); !os.IsNotExist(err) {
		t.Fatal("Hooks registered despite invalid settings")
	}
}

func TestCopilotUnrelatedHooksAndReinstallEditsSurvive(t *testing.T) {
	options := copilotTestOptions(t)
	settings := options.VSCodeSettingsFiles[0]
	writeCopilotTestFile(t, settings, []byte(`{"editor.fontSize":14}`))
	hooksFile := filepath.Join(options.CopilotHome, "hooks", "obs-agent-connector.json")
	writeCopilotTestFile(t, hooksFile, []byte(`{"version":1,"owner":"user","hooks":{"agentStop":[{"type":"command","bash":"echo user-hook"}],"otherEvent":[{"type":"command","bash":"echo other"}]}}`))
	result, err := installCopilotLegacy(options)
	if err != nil {
		t.Fatal(err)
	}
	body := readCopilotTestFile(t, settings)
	fontSize := json.RawMessage(`18`)
	body, err = patchCopilotJSONC(body, map[string]*json.RawMessage{"editor.fontSize": &fontSize})
	if err != nil {
		t.Fatal(err)
	}
	writeCopilotTestFile(t, settings, body)
	if _, err := installCopilotLegacy(options); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveAdapter("copilot", options.Home, RemoveOptions{PurgeManaged: true}); err != nil {
		t.Fatal(err)
	}
	_, values, _, _, err := copilotJSONC(readCopilotTestFile(t, settings))
	if err != nil || len(values) != 1 || string(values["editor.fontSize"]) != "18" {
		t.Fatalf("reinstall lost user modifications: %#v %v", values, err)
	}
	hooks, err := readJSONObject(result.HooksFile)
	if err != nil || hooks["owner"] != "user" {
		t.Fatalf("user Hook metadata lost: %#v %v", hooks, err)
	}
	if count := len(hooks["hooks"].(map[string]any)["agentStop"].([]any)); count != 1 {
		t.Fatal("user Hook removed or managed Hook remains")
	}
}

func TestCopilotSettingsReceiptRecoversInterruptedReconcile(t *testing.T) {
	oldBody := []byte(`{"editor.fontSize":14,"chat.agentHost.otel.enabled":true}`)
	entry := copilotManagedSettings{Path: "fixture", Original: []byte(`{"editor.fontSize":14}`), OriginalExists: true,
		Installed: []byte(`{"editor.fontSize":14,"chat.agentHost.otel.enabled":false}`),
		Keys:      map[string]copilotSettingValue{"chat.agentHost.otel.enabled": {Installed: json.RawMessage(`false`), Before: json.RawMessage(`true`)}}}
	// The receipt was committed, but the application settings write did not run.
	restored, _, err := restoreCopilotSettings(oldBody, entry)
	if err != nil {
		t.Fatal(err)
	}
	_, values, _, _, err := copilotJSONC(restored)
	if err != nil || len(values) != 1 || string(values["editor.fontSize"]) != "14" {
		t.Fatalf("old owned value could not be restored: %s %v", restored, err)
	}
}

func TestCopilotConflictingSecondaryHookIsPreserved(t *testing.T) {
	options := copilotTestOptions(t)
	writeCopilotTestFile(t, options.VSCodeSettingsFiles[0], []byte(`{}`))
	path := filepath.Join(options.Home, ".copilot", "hooks", "obs-agent-connector.json")
	original := []byte(`{"version":1,"hooks":{"agentStop":{"user":"unexpected schema"}}}`)
	writeCopilotTestFile(t, path, original)
	if _, err := installCopilotLegacy(options); err == nil {
		t.Fatal("conflicting Hook file was overwritten")
	}
	if !bytes.Equal(original, readCopilotTestFile(t, path)) {
		t.Fatal("conflicting user Hook changed")
	}
	if _, err := os.Stat(copilotRegistrationPath(options.Home)); !os.IsNotExist(err) {
		t.Fatal("registration written before all Hooks validated")
	}
}

func TestCopilotJSONCPatches(t *testing.T) {
	for _, body := range []string{`{}`, `{"first":1}`, `{"first":1,}`, "{\n// note\n\"first\": {\"nested\": [1,2,],}, /* tail */\n}", `{"first":"https://x.invalid/a//b"}`} {
		t.Run(body, func(t *testing.T) {
			value := json.RawMessage(`true`)
			next, err := patchCopilotJSONC([]byte(body), map[string]*json.RawMessage{"new": &value})
			if err != nil {
				t.Fatalf("add: %s %v", next, err)
			}
			next, err = patchCopilotJSONC(next, map[string]*json.RawMessage{"first": nil, "new": nil})
			if err != nil {
				t.Fatalf("delete: %s %v", next, err)
			}
			_, values, _, _, err := copilotJSONC(next)
			if err != nil || len(values) != 0 {
				t.Fatalf("not empty: %s %v", next, err)
			}
		})
	}
	for _, invalid := range []string{`null`, `[]`, `{"a":1,"a":2}`, `{"a":`, `/*`, `{ /*`} {
		if _, _, _, _, err := copilotJSONC([]byte(invalid)); err == nil {
			t.Fatalf("invalid document accepted: %s", invalid)
		}
	}
	body, err := patchCopilotJSONC([]byte("{\"keep\":1,\n // preserve intervening comment\n \"managed\":true}"), map[string]*json.RawMessage{"managed": nil})
	if err != nil || !bytes.Contains(body, []byte("preserve intervening comment")) {
		t.Fatalf("deleting final managed key lost comment: %s %v", body, err)
	}
}

func TestCopilotSettingsRedirectAndExplicitHomeIsolation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	redirect := filepath.Join(home, "redirect")
	t.Setenv("XDG_CONFIG_HOME", redirect)
	path := filepath.Join(redirect, "Code", "User", "settings.json")
	writeCopilotTestFile(t, path, []byte("{}"))
	paths := CopilotVSCodeSettingsFiles(home, "linux")
	if len(paths) != 1 || paths[0] != path {
		t.Fatalf("XDG config not discovered: %v", paths)
	}
	if got := CopilotVSCodeSettingsFiles(t.TempDir(), "linux"); len(got) != 0 {
		t.Fatalf("explicit test home escaped into actual redirected config: %v", got)
	}
	t.Setenv("APPDATA", redirect)
	paths = CopilotVSCodeSettingsFiles(home, "windows")
	if len(paths) != 1 || paths[0] != path {
		t.Fatalf("APPDATA config not discovered: %v", paths)
	}
	if command := copilotPowerShellHookCommand(`C:\User's Files\obs-agent-connector.exe`, "agentStop"); !strings.Contains(command, "& 'C:\\User''s Files") {
		t.Fatalf("PowerShell path not quoted: %s", command)
	}
}
