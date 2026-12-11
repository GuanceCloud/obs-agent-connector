package install

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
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

func TestCopilotSettingsReceiptRecoversInterruptedReconcile(t *testing.T) {
	oldBody := []byte(`{"editor.fontSize":14,"chat.agentHost.copilot.runtimePath":"before-shim"}`)
	entry := copilotManagedSettings{Path: "fixture", Original: []byte(`{"editor.fontSize":14}`), OriginalExists: true,
		Installed: []byte(`{"editor.fontSize":14,"chat.agentHost.copilot.runtimePath":"after-shim"}`),
		Keys:      map[string]copilotSettingValue{"chat.agentHost.copilot.runtimePath": {Installed: json.RawMessage(`"after-shim"`), Before: json.RawMessage(`"before-shim"`)}}}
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
}
