package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/antigravity"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func TestAntigravityHookSchemaAndQuoting(t *testing.T) {
	for _, test := range []struct{ name, goos, path, quotedPath string }{
		{"linux", "linux", "/fixture/O'Brien & tools/$connector", `'/fixture/O'"'"'Brien & tools/$connector'`},
		{"windows spaces", "windows", `C:\Program Files\obs-agent-connector\obs-agent-connector.exe`, `"C:\Program Files\obs-agent-connector\obs-agent-connector.exe"`},
		{"windows shell characters", "windows", `C:\Fixture & Tools (x64)\obs-agent-connector.exe`, `"C:\Fixture & Tools (x64)\obs-agent-connector.exe"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := antigravityHookEntry(test.path, test.goos)
			if err != nil {
				t.Fatal(err)
			}
			var events map[string]json.RawMessage
			if err := json.Unmarshal(body, &events); err != nil || len(events) != 5 {
				t.Fatal("expected five hook events")
			}
			checkHandler := func(event string, handler antigravityHandler) {
				t.Helper()
				want := antigravityHandler{Type: "command", Command: test.quotedPath + " hook antigravity " + event, Timeout: 5}
				if handler != want {
					t.Errorf("%s handler = %+v, want %+v", event, handler, want)
				}
			}
			for _, event := range []string{"PreInvocation", "PostInvocation", "Stop"} {
				var handlers []antigravityHandler
				if err := json.Unmarshal(events[event], &handlers); err != nil || len(handlers) != 1 {
					t.Fatalf("%s needs a flat command handler array", event)
				}
				checkHandler(event, handlers[0])
			}
			for _, event := range []string{"PreToolUse", "PostToolUse"} {
				var groups []struct {
					Matcher string               `json:"matcher"`
					Hooks   []antigravityHandler `json:"hooks"`
				}
				if err := json.Unmarshal(events[event], &groups); err != nil || len(groups) != 1 ||
					groups[0].Matcher != "*" || len(groups[0].Hooks) != 1 {
					t.Fatalf("%s needs a matcher group for every tool", event)
				}
				checkHandler(event, groups[0].Hooks[0])
			}
		})
	}
}

func TestAntigravityRejectsUnsafeWindowsHookPaths(t *testing.T) {
	for _, character := range []rune{'"', '%', '!', '\r', '\n', '\x00'} {
		path := `C:\fixture` + string(character) + `path\obs-agent-connector.exe`
		if _, err := antigravityHookEntry(path, "windows"); err == nil {
			t.Errorf("Windows hook path accepted invalid character %q", character)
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

func TestAntigravityStatePurgeDoesNotTraverseSymlinks(t *testing.T) {
	const private = ".obs-agent-connector-antigravity"
	queueFile := "event-" + strings.Repeat("a", 32) + ".json"
	for _, test := range []struct {
		name, artifact, outside string
		dir, defaultState       bool
	}{
		{name: "state root", artifact: ".", outside: filepath.Join("queue", queueFile), dir: true},
		{name: "nested ancestor", artifact: "intermediate", outside: filepath.Join("state", private, "queue", queueFile), dir: true},
		{name: "private directory", artifact: private, outside: filepath.Join("queue", queueFile), dir: true},
		{name: "queue directory", artifact: filepath.Join(private, "queue"), outside: queueFile, dir: true},
		{name: "upload checkpoint directory", artifact: filepath.Join(private, "uploads", strings.Repeat("a", 64)), outside: "traces.json", dir: true},
		{name: "queue file", artifact: filepath.Join(private, "queue", queueFile), outside: "unrelated.json"},
		{name: "default interrupted write", artifact: filepath.Join("journal", ".tmp-192361"), outside: "unrelated.json", defaultState: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			home, outside := t.TempDir(), t.TempDir()
			config := agentfiles.ConfigPath(home, "antigravity")
			stateDir := filepath.Join(home, "configured-state")
			if test.defaultState {
				stateDir = filepath.Join(filepath.Dir(config), "state")
			}
			original := filepath.Join(outside, test.outside)
			if err := os.MkdirAll(filepath.Dir(original), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(original, []byte("unrelated fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			linkPath := filepath.Join(stateDir, test.artifact)
			if test.artifact == "intermediate" {
				stateDir = filepath.Join(linkPath, "state")
			}
			if err := os.MkdirAll(filepath.Dir(linkPath), 0o700); err != nil {
				t.Fatal(err)
			}
			target := original
			if test.dir {
				target = outside
			}
			if err := os.Symlink(target, linkPath); err != nil {
				if runtime.GOOS == "windows" {
					t.Skipf("symlink creation unavailable: %v", err)
				}
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
				t.Fatal(err)
			}
			settings := map[string]string{}
			if !test.defaultState {
				settings["stateDir"] = stateDir
			}
			if err := writeJSONAtomic(config, settings); err != nil {
				t.Fatal(err)
			}
			result, err := RemoveAdapter("antigravity", home, RemoveOptions{PurgeState: true, PurgeManaged: true})
			if test.dir && (err == nil || result.StatePurged) || !test.dir && (err != nil || !result.StatePurged) {
				t.Fatalf("incorrect cleanup result for a symlink: %#v, %v", result, err)
			}
			if got, err := os.ReadFile(original); err != nil || string(got) != "unrelated fixture" {
				t.Fatalf("cleanup reached the symlink target: %v", err)
			}
			if _, err := os.Readlink(linkPath); err != nil {
				t.Fatalf("cleanup altered the symlink: %v", err)
			}
			if _, err := os.Stat(config); test.dir && err != nil || !test.dir && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected config outcome after cleanup: %v", err)
			}
		})
	}
}
