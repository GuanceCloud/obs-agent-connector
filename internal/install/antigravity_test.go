package install

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/antigravity"
)

func TestAntigravityHookSchemaAndQuoting(t *testing.T) {
	unixPath := "/fixture/O'Brien & tools/$connector"
	windowsPath := `C:\Fixture & Tools (x64)\obs-agent-connector.exe`
	for _, test := range []struct{ goos, path, command string }{
		{"linux", unixPath, `'/fixture/O'"'"'Brien & tools/$connector' hook antigravity Stop`},
		{"windows", windowsPath, `""C:\Fixture & Tools (x64)\obs-agent-connector.exe" hook antigravity Stop"`},
	} {
		t.Run(test.goos, func(t *testing.T) {
			body, err := antigravityHookEntry(test.path, test.goos)
			if err != nil {
				t.Fatal(err)
			}
			var events map[string]json.RawMessage
			if err := json.Unmarshal(body, &events); err != nil || len(events) != 5 {
				t.Fatal("expected five hook events")
			}
			for _, event := range []string{"PreInvocation", "PostInvocation", "Stop"} {
				var handlers []antigravityHandler
				if err := json.Unmarshal(events[event], &handlers); err != nil || len(handlers) != 1 ||
					handlers[0].Type != "command" || handlers[0].Timeout != 5 || handlers[0].Command == "" {
					t.Fatalf("%s needs a flat command handler array", event)
				}
				if event == "Stop" && handlers[0].Command != test.command {
					t.Fatalf("Stop command = %q, want %q", handlers[0].Command, test.command)
				}
			}
			for _, event := range []string{"PreToolUse", "PostToolUse"} {
				var groups []struct {
					Matcher string               `json:"matcher"`
					Hooks   []antigravityHandler `json:"hooks"`
				}
				if err := json.Unmarshal(events[event], &groups); err != nil || len(groups) != 1 ||
					groups[0].Matcher != "*" || len(groups[0].Hooks) != 1 || groups[0].Hooks[0].Type != "command" {
					t.Fatalf("%s needs a matcher group for every tool", event)
				}
			}
		})
	}
	for _, path := range []string{`C:\path%PATH%\obs.exe`, `C:\path!name!\obs.exe`} {
		if _, err := antigravityHookEntry(path, "windows"); err == nil {
			t.Fatal("cmd expansion characters were accepted in the hook path")
		}
	}
}

func TestAntigravityPOSIXHookExecutesLiteralPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	path := filepath.Join(t.TempDir(), "O'Brien & $connector")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := antigravityHookEntry(path, runtime.GOOS)
	if err != nil {
		t.Fatal(err)
	}
	var entry struct{ Stop []antigravityHandler }
	if err := json.Unmarshal(body, &entry); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", "-c", entry.Stop[0].Command).CombinedOutput()
	if err != nil || string(out) != "hook\nantigravity\nStop\n" {
		t.Fatalf("command failed to preserve literal path and arguments: %v, %q", err, out)
	}
}

func TestAntigravityInstallPreservesNamedHooksAndWritesNoBOM(t *testing.T) {
	home := t.TempDir()
	path := antigravity.HooksPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	const userHook = `{"enabled":false,"Stop":[{"command":"fixture-command"}],"future":{"number":9007199254740993}}`
	if err := os.WriteFile(path, []byte("\uFEFF"+`{"orca-status":`+userHook+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	options := CodexOptions{Home: home, SourceExecutable: filepath.Join(t.TempDir(), "obs-agent-connector.exe"), NoConfig: true}
	var first []byte
	for i := range 2 {
		if err := InstallAntigravity(options); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var hooks map[string]json.RawMessage
		if err := json.Unmarshal(body, &hooks); err != nil || len(hooks) != 2 || hooks[antigravity.ManagedHookName] == nil {
			t.Fatal("installation did not create valid BOM-free registration")
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, hooks["orca-status"]); err != nil || compact.String() != userHook {
			t.Fatal("an unrelated entry changed")
		}
		if i == 0 {
			first = body
		} else if !bytes.Equal(first, body) {
			t.Fatal("reinstall changed equivalent registration")
		}
	}
}

func TestAntigravityInstallRefusesInvalidHooks(t *testing.T) {
	home := t.TempDir()
	path := antigravity.HooksPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	const invalid = `{"orca-status":`
	if err := os.WriteFile(path, []byte(invalid), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := InstallAntigravity(CodexOptions{Home: home, Endpoint: "https://fixture.invalid"}); err == nil {
		t.Fatal("invalid hooks were accepted")
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != invalid {
		t.Fatal("invalid existing hooks were overwritten")
	}
}
