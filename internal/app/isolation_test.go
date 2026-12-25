package app

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Agent-specific homes and executable overrides take precedence over HOME.
// Start the entire package (including its subprocesses) with a clean profile.
// Individual tests can still opt into their own redirected Agent directories.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "connector-app-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(home)

	// Keep the tools used by installer tests and platform runtime variables.
	env := map[string]string{"HOME": home, "USERPROFILE": home, "TMPDIR": home, "TEMP": home, "TMP": home}
	for _, key := range []string{"PATH", "PATHEXT", "SystemRoot", "WINDIR", "COMSPEC", "GOCOVERDIR"} {
		if value, ok := os.LookupEnv(key); ok {
			env[key] = value
		}
	}
	os.Clearenv()
	for key, value := range env {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	m.Run()
}

// An empty PATH still permits discovery of a system Codex Desktop bundle.
// An explicit fixture takes precedence over that absolute executable.
func stubCodexRemoval(t *testing.T) {
	t.Helper()
	codex := filepath.Join(t.TempDir(), "codex-stub.exe")
	if err := os.WriteFile(codex, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_BINARY", codex)
}

func TestAppIgnoresInheritedCodexProfile(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, "external")
	hooks := filepath.Join(profile, "hooks.json")
	for name, body := range map[string]string{
		"hooks.json": `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"obs-agent-connector hook codex"},{"type":"command","command":"echo mixed"}]},{"hooks":[{"type":"command","command":"echo independent"}]}],"PreToolUse":[{"hooks":[{"type":"command","command":"echo before"}]}]},"unrelated":true}`,
		"config.toml": fmt.Sprintf(`[hooks.state.%q]
trusted_hash = "fixture-stop"
[hooks.state.%q]
trusted_hash = "fixture-other"
[unrelated]
enabled = true
`, hooks+":stop:0:0", hooks+":pre_tool_use:0:0"),
		"gtrace.json": `{"enabled":true,"tracePath":"synthetic"}`,
		"plugin-sources/codex-otel-plugin/plugins/tracing/marker": "source",
		"plugins/cache/codex-otel-plugin/marker":                  "cache",
		"state/gtrace-agent/marker":                               "state",
	} {
		path := filepath.Join(profile, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}

	before := profileSnapshot(t, root)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Re-enter TestMain with hostile inherited overrides, then exercise the
	// actual app workflows. This test's name must stay outside the selection.
	cmd := exec.Command(binary, "-test.run", "^Test(CodexBuiltin|ConfigEditCodex|RemoveCodex|StatusCodex|DisableCodex|ResolveInstallInputPreservesExistingAgentIdentity)")
	cmd.Env = append(os.Environ(), "HOME="+root, "USERPROFILE="+root, "CODEX_HOME="+profile,
		"CODEX_BINARY="+filepath.Join(profile, "codex"), "CODEX_CLI_PATH="+filepath.Join(profile, "codex"),
		"OBS_AGENT_CONNECTOR_CONFIG="+filepath.Join(profile, "gtrace.json"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("app subprocess failed: %v\n%s", err, out)
	}
	if !maps.Equal(before, profileSnapshot(t, root)) {
		t.Fatal("app tests changed the inherited profile")
	}
}

func profileSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			result[path] = "directory"
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected profile entry %s", path)
		}
		body, err := os.ReadFile(path)
		result[path] = "file:" + string(body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}
