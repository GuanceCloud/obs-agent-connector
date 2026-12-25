package devin

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func sandbox(t *testing.T, settings string) Config {
	t.Helper()
	home := t.TempDir()
	for _, key := range []string{"OBS_AGENT_CONNECTOR_CONFIG", "DEVIN_SESSION_STORE", "WINDSURF_EXT_HOST_PID", "WINDSURF_IDE_TYPE", "ACP_BACKEND", "OBS_DEVIN_SURFACE", "DEVIN_OUTPOST_DESKTOP", "DEVIN_CLOUD_CONNECTOR_ID"} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DEVIN_SESSIONS_DIR", home)
	root := filepath.Join(home, ".obs-agent-connector", "devin")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "gtrace.json"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := ResolveConfig(ConfigOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type forbiddenReader struct{}

func (forbiddenReader) Read([]byte) (int, error) { panic("disabled hook read input") }

func TestDisabledAndFailOpen(t *testing.T) {
	c := sandbox(t, `{"enabled":false,"endpoint":"http://127.0.0.1:1"}`)
	if c.MaxChars != 20000 || c.CaptureContent != "preview" {
		t.Fatal(c.MaxChars)
	}
	for _, name := range []string{"SessionEnd", "PermissionRequest", "Stop", "PreToolUse", "PostToolUse", "UserPromptSubmit", "worker"} {
		if run([]string{name}, forbiddenReader{}) != 0 {
			t.Fatal(name)
		}
	}
	if files, _ := os.ReadDir(c.root); len(files) != 1 {
		t.Fatal("unexpected journal or logs")
	}
}
func TestHookShellPlatform(t *testing.T) {
	for _, shell := range []string{"sh", "bash", "dash", "zsh"} {
		path := filepath.Join("Git Bash", "bin", shell)
		if !hookShell(path) || hookShell(path+".exe") != (runtime.GOOS == "windows") {
			t.Errorf("unexpected shell recognition for %s", shell)
		}
	}
}

func TestSurfaceEvidence(t *testing.T) {
	c := sandbox(t, `{}`)
	root := filepath.Dir(c.root)
	bundle := filepath.Join(root, "resources", "app", "extensions", "windsurf", "devin", "bin", "devin")
	cli := filepath.Join(root, "bin", "devin")
	editor := filepath.Join(root, "devin-desktop")
	processes := map[int]process{1: {"sh", 2}, 2: {bundle, 42}, 42: {editor, 99}}
	lookup := func(pid int) process { return processes[pid] }
	linked := false
	check := func(expected string, conflict bool) {
		t.Helper()
		if got, bad := detectSurface(1, lookup, func(h, p int) bool { return linked && h == 2 && p == 43 }); got != expected || bad != conflict {
			t.Fatalf("surface %q conflict %t, want %q %t", got, bad, expected, conflict)
		}
	}
	t.Setenv("TERM_PROGRAM", "vscode")
	t.Setenv("VSCODE_PID", "42")
	check("", false)
	t.Setenv("WINDSURF_IDE_TYPE", "windsurf")
	t.Setenv("ACP_BACKEND", "windsurf")
	check("", true)
	t.Setenv("WINDSURF_EXT_HOST_PID", "42")
	check("desktop", false)
	t.Setenv("OBS_DEVIN_SURFACE", "cli")
	check("", true)
	t.Setenv("OBS_DEVIN_SURFACE", "")
	processes[42] = process{filepath.Join(root, "bash"), 99}
	check("", true)
	processes[42] = process{editor, 99}
	processes[2] = process{bundle, 43}
	processes[43] = process{editor, 99}
	check("", true)
	processes[2] = process{cli, 43}
	processes[43] = process{cli, 99}
	check("", true)
	t.Setenv("WINDSURF_EXT_HOST_PID", "")
	t.Setenv("WINDSURF_IDE_TYPE", "")
	t.Setenv("ACP_BACKEND", "")
	check("", false) // the ACP daemon has the same executable pair
	linked = true
	check("cli", false)
	t.Setenv("OBS_DEVIN_SURFACE", "desktop")
	check("", true)
	t.Setenv("OBS_DEVIN_SURFACE", "")
	processes[43] = process{"python", 99}
	check("", false)
	t.Setenv("OBS_DEVIN_SURFACE", "cli")
	check("cli", false)
	t.Setenv("OBS_DEVIN_SURFACE", "local")
	check("", true)
	t.Setenv("OBS_DEVIN_SURFACE", "cli")
	t.Setenv("DEVIN_SESSIONS_DIR", "")
	check("", true)
}
func TestBadInput(t *testing.T) {
	c := sandbox(t, `{"enabled":true}`)
	for _, body := range []string{"{", `{"hook_event_name":"Stop","session_id":"s","prompt_id":"p"}`, strings.Repeat("x", 2<<20)} {
		if run([]string{"PermissionRequest"}, strings.NewReader(body)) != 0 {
			t.Fatal()
		}
	}
	if _, err := os.Stat(c.StateDir); !os.IsNotExist(err) {
		t.Fatal("invalid input touched state")
	}
}

func TestRejectUnknownUserSourcesAndBlankPrompt(t *testing.T) {
	cfg := sandbox(t, `{"enabled":true}`)
	for _, s := range []string{`"prompt":" "`, `"prompt":"desktop","source":"heartbeat"`, `"prompt":"cli","source":"cloud"`} {
		if _, _, ok := parse(submit, strings.NewReader(`{"session_id":"s","prompt_id":"p","hook_event_name":"UserPromptSubmit",`+s+"}"), cfg.collector()); ok {
			t.Fatal(s)
		}
	}
}

func TestIsolationAndConfig(t *testing.T) {
	cfg := sandbox(t, `{"endpoint":"https://invalid.invalid","timeout_ms":200000,"state_dir":"/ignored","trace_path":"v1/write/otel-llm","otel_metrics_url":"https://invalid.invalid/v1/metrics","public_key":"test","secretKey":"placeholder"}`)
	other := t.TempDir()
	t.Setenv("CODEX_HOME", other)
	t.Setenv("DEVIN_CONFIG_HOME", other)
	if cfg.Transport.SecretKey != "placeholder" || cfg.Transport.PublicKey != "test" || cfg.Transport.Timeout.Milliseconds() != 60000 || cfg.Transport.MetricsURL != "https://invalid.invalid/v1/metrics" || cfg.StateDir != filepath.Join(cfg.root, "state") {
		t.Fatal("config")
	}
	if run([]string{submit}, strings.NewReader(`{"hook_event_name":"UserPromptSubmit","prompt_id":"p","session_id":"s","prompt":"hello"}`)) != 0 {
		t.Fatal("failed")
	}
	if files, err := os.ReadDir(other); err != nil || len(files) > 0 {
		t.Fatal("foreign product modified")
	}
}

func TestExplicitDesktopEvidence(t *testing.T) {
	cfg := sandbox(t, `{}`)
	harness := filepath.Join(cfg.home, "custom", "devin")
	editor := filepath.Join(cfg.home, "custom", "devin-desktop")
	t.Setenv("OBS_DEVIN_SURFACE", "desktop")
	t.Setenv("WINDSURF_IDE_TYPE", "windsurf")
	t.Setenv("WINDSURF_EXT_HOST_PID", "42")
	t.Setenv("ACP_BACKEND", "windsurf")
	processes := map[int]process{1: {harness, 42}, 42: {editor, 99}}
	check := func(surface string, conflict bool) {
		t.Helper()
		got, bad := detectSurface(1, func(pid int) process { return processes[pid] }, func(int, int) bool { return false })
		if got != surface || bad != conflict {
			t.Errorf("surface=%q conflict=%t, expected %q %t", got, bad, surface, conflict)
		}
	}
	check("desktop", false)
	processes[1] = process{}
	check("desktop", false)
	processes[1] = process{harness, 42}
	processes[42] = process{filepath.Join(cfg.home, "bash"), 1}
	check("", true)
	processes[42] = process{editor, 99}
	for _, bad := range []string{"43", "0", "-1", "text", "", "4294967296"} {
		t.Setenv("WINDSURF_EXT_HOST_PID", bad)
		check("", true)
	}
	t.Setenv("WINDSURF_EXT_HOST_PID", "42")
	t.Setenv("WINDSURF_IDE_TYPE", "")
	check("", true)
	t.Setenv("WINDSURF_IDE_TYPE", "windsurf")
	t.Setenv("ACP_BACKEND", "other")
	check("", true)
	t.Setenv("ACP_BACKEND", "windsurf")
	t.Setenv("DEVIN_SESSIONS_DIR", "relative")
	check("", true)
}
