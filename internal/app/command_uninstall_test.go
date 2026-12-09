package app

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	claudeconfig "github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/desktop"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	telemetryinstall "github.com/GuanceCloud/obs-agent-connector/internal/install"
)

func TestRemovePathLineFromContent(t *testing.T) {
	original := "export PATH=\"/a/bin:$PATH\"\nexport PATH=\"/b/bin:$PATH\"\n"
	updated, changed := removePathLineFromContent(original, `export PATH="/a/bin:$PATH"`)
	if !changed {
		t.Fatal("expected content to change")
	}
	if strings.Contains(updated, `/a/bin`) {
		t.Fatalf("expected target PATH line to be removed, got %q", updated)
	}
	if !strings.Contains(updated, `/b/bin`) {
		t.Fatalf("expected unrelated PATH line to be kept, got %q", updated)
	}
}

func TestRemovePathEntry(t *testing.T) {
	updated, changed := removePathEntry(`C:\A;C:\B;C:\C`, `C:\B`, ";")
	if !changed {
		t.Fatal("expected path list to change")
	}
	if updated != `C:\A;C:\C` {
		t.Fatalf("unexpected updated PATH %q", updated)
	}
}

func TestUninstallDryRun(t *testing.T) {
	home := t.TempDir()
	executablePath := filepath.Join(home, ".local", "bin", "obs-agent-connector")
	isolateUninstall(t, home, executablePath)
	if err := os.MkdirAll(filepath.Dir(executablePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executablePath, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	configDir := filepath.Join(home, ".obs-agent-connector")
	configPath := filepath.Join(configDir, "config.json")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	zshrcPath := filepath.Join(home, ".zshrc")
	if err := os.WriteFile(zshrcPath, []byte("export PATH=\""+filepath.Dir(executablePath)+":$PATH\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	output := captureStdout(t, func() {
		if err := uninstallConnector([]string{"--dry-run"}); err != nil {
			t.Fatal(err)
		}
	})

	for _, expected := range []string{
		"Uninstall plan:",
		"Binary         : " + executablePath,
		"Built-in Agents: Clean up current-user integrations for claude, claude-desktop, codebuddy, codex, cursor, dcode, grok, kiro, omp, pi, qwenwork-cn, and workbuddy. Remove managed config, logs, and state.",
		"Config         : remove " + configPath,
		"Shell PATH     : remove managed entry from " + zshrcPath,
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("expected output to contain %q, got:\n%s", expected, output)
		}
	}
	if _, err := os.Stat(executablePath); err != nil {
		t.Fatalf("expected binary to remain during dry-run: %v", err)
	}
}

func TestUninstallRejectsClaudeDesktopMachineRuntime(t *testing.T) {
	for _, name := range []string{"direct", "symlink"} {
		t.Run(name, func(t *testing.T) {
			home, machine := t.TempDir(), t.TempDir()
			runtimePath := filepath.Join(machine, desktop.ManagedRuntime)
			policy := filepath.Join(machine, "managed-settings.d", desktop.ManagedDropIn)
			config := filepath.Join(home, ".obs-agent-connector", "config.json")
			profile := filepath.Join(home, ".zshrc")
			fixtures := map[string]string{
				runtimePath: "machine runtime",
				policy:      "machine Hook policy",
				config:      "{}",
				profile:     "export PATH=\"" + machine + ":$PATH\"\n",
			}
			for path, body := range fixtures {
				writeClaudeDesktopFixture(t, path, body)
			}
			executable := runtimePath
			if name == "symlink" {
				executable = filepath.Join(home, "obs-agent-connector")
				if err := os.Symlink(runtimePath, executable); err != nil {
					if runtime.GOOS == "windows" {
						t.Skipf("symlink creation is unavailable: %v", err)
					}
					t.Fatal(err)
				}
			}
			isolateUninstall(t, home, executable)
			currentEvalSymlinks = filepath.EvalSymlinks
			managedDesktopPaths = func() (desktop.MachinePaths, error) {
				return desktop.MachinePaths{RuntimePath: runtimePath, PolicyPath: policy}, nil
			}

			err := Run([]string{"uninstall", "--yes"})
			if err == nil || !strings.Contains(err.Error(), "regular obs-agent-connector CLI") ||
				!strings.Contains(err.Error(), "remove claude-desktop") {
				t.Fatalf("expected instructions for uninstalling the machine runtime, got %v", err)
			}
			for path, want := range fixtures {
				if body, err := os.ReadFile(path); err != nil || string(body) != want {
					t.Fatalf("uninstall changed %s: %v", path, err)
				}
			}
		})
	}
}

func TestUninstallGlobalConfigFailureKeepsCLIAndPath(t *testing.T) {
	home := t.TempDir()
	executable := filepath.Join(home, ".local", "bin", "obs-agent-connector")
	isolateUninstall(t, home, executable)
	profile := filepath.Join(home, ".zshrc")
	pathLine := "export PATH=\"" + filepath.Dir(executable) + ":$PATH\"\n"
	config := filepath.Join(home, ".obs-agent-connector", "config.json")
	writeClaudeDesktopFixture(t, executable, "connector")
	writeClaudeDesktopFixture(t, profile, pathLine)
	writeClaudeDesktopFixture(t, filepath.Join(config, "blocker"), "unrelated file")

	err := Run([]string{"uninstall", "--yes"})
	if err == nil || !strings.Contains(err.Error(), config) {
		t.Fatalf("expected an error removing the global configuration at %s, got %v", config, err)
	}
	if body, err := os.ReadFile(executable); err != nil || string(body) != "connector" {
		t.Fatalf("uninstall removed or changed the CLI: %v", err)
	}
	if body, err := os.ReadFile(profile); err != nil || string(body) != pathLine {
		t.Fatalf("uninstall removed the PATH entry before cleanup could be retried: %v", err)
	}
}

func TestUninstallRemovesAllBuiltInAdaptersAndManagedFiles(t *testing.T) {
	home := t.TempDir()
	executablePath := filepath.Join(home, ".local", "bin", "obs-agent-connector")
	isolateUninstall(t, home, executablePath)
	managedDesktopHome = func() (string, error) {
		return "", errors.New("run this command as the account using Claude Desktop")
	}
	if err := os.MkdirAll(filepath.Dir(executablePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executablePath, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	configRoot := filepath.Join(home, ".obs-agent-connector")
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configRoot, "config.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, adapter := range []string{"claude", desktop.Name, "codebuddy", "codex", "cursor", "dcode", "grok", "kiro"} {
		dir := filepath.Join(configRoot, adapter)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "gtrace.json"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "gtrace-hooks.json"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	hookFiles := map[string]string{
		filepath.Join(home, ".claude", "settings.json"):                   `{"hooks":{"Stop":[{"hooks":[{"command":"/tmp/obs-agent-connector hook claude"}]}],"SessionEnd":[]}}`,
		filepath.Join(home, ".codebuddy", "settings.json"):                `{"hooks":{"Stop":[{"hooks":[{"command":"/tmp/obs-agent-connector hook codebuddy"}]}],"SessionEnd":[]}}`,
		filepath.Join(home, ".codex", "hooks.json"):                       `{"hooks":{"Stop":[{"hooks":[{"command":"/tmp/obs-agent-connector hook codex"}]}]}}`,
		filepath.Join(home, ".cursor", "hooks.json"):                      `{"version":1,"hooks":{"stop":[{"command":"/tmp/obs-agent-connector hook cursor stop"}]}}`,
		filepath.Join(home, ".deepagents", "hooks.json"):                  `{"hooks":{"Stop":[{"hooks":[{"command":"/tmp/obs-agent-connector hook dcode Stop"}]}]}}`,
		filepath.Join(home, ".grok", "hooks", "obs-agent-connector.json"): `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/tmp/obs-agent-connector hook grok Stop"}]}]}}`,
		filepath.Join(home, ".kiro", "hooks", "obs-agent-connector.json"): `{"version":"v1","hooks":[{"name":"managed","trigger":"Stop","action":{"type":"command","command":"/tmp/obs-agent-connector hook kiro Stop"}}]}`,
	}
	for path, body := range hookFiles {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := uninstallConnector([]string{"--yes"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(executablePath); !os.IsNotExist(err) {
		t.Fatalf("connector binary remains: %v", err)
	}
	if _, err := os.Stat(configRoot); !os.IsNotExist(err) {
		t.Fatalf("connector config root remains: %v", err)
	}
	for path := range hookFiles {
		body, err := os.ReadFile(path)
		if os.IsNotExist(err) && (strings.Contains(path, filepath.Join(".grok", "hooks")) || strings.Contains(path, filepath.Join(".kiro", "hooks"))) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "obs-agent-connector") {
			t.Fatalf("managed Hook remains in %s: %s", path, body)
		}
	}
}

func TestUninstallKeepConfigPreservesManagedConfigAndRemovesHookLog(t *testing.T) {
	home := t.TempDir()
	executablePath := filepath.Join(home, ".local", "bin", "obs-agent-connector")
	isolateUninstall(t, home, executablePath)
	managedDesktopPaths = func() (desktop.MachinePaths, error) {
		return desktop.MachinePaths{}, errors.New("machine directory lookup unavailable")
	}
	managedDir := filepath.Join(home, ".obs-agent-connector", "codex")
	globalConfigPath := filepath.Join(home, ".obs-agent-connector", "config.json")
	managedConfigPath := filepath.Join(managedDir, "gtrace.json")
	managedLogPath := filepath.Join(managedDir, "gtrace-hooks.json")
	for _, path := range []string{executablePath, globalConfigPath, managedConfigPath, managedLogPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	desktopConfig := agentfiles.ConfigPath(home, desktop.Name)
	const desktopConfigBody = `{"enabled":true,"endpoint":"https://example.invalid"}`
	writeClaudeDesktopFixture(t, desktopConfig, desktopConfigBody)

	if err := uninstallConnector([]string{"--yes", "--keep-config"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{globalConfigPath, managedConfigPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("kept config is missing at %s: %v", path, err)
		}
	}
	if _, err := os.Stat(managedLogPath); !os.IsNotExist(err) {
		t.Fatalf("managed Hook log remains: %v", err)
	}
	if body, err := os.ReadFile(desktopConfig); err != nil || string(body) != desktopConfigBody {
		t.Fatalf("uninstall changed Desktop config with no machine files: %v", err)
	}
}

func TestUninstallClaudeDesktopWithMachineHooks(t *testing.T) {
	const desktopConfigBody = `{"enabled":true,"endpoint":"https://example.invalid","headers":{"X-Token":"test-token"},"captureContent":"none"}`
	for _, tc := range []struct {
		name       string
		configBody string
		keepConfig bool
		dryRun     bool
	}{
		{name: "remove account files", configBody: desktopConfigBody},
		{name: "keep config disabled", configBody: desktopConfigBody, keepConfig: true},
		{name: "missing config", keepConfig: true},
		{name: "preview", configBody: desktopConfigBody, keepConfig: true, dryRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, accountHome, machine := t.TempDir(), t.TempDir(), t.TempDir()
			executable := filepath.Join(home, ".local", "bin", "obs-agent-connector")
			isolateUninstall(t, home, executable)
			managedDesktopHome = func() (string, error) { return accountHome, nil }
			managedDesktopState = func() (telemetryinstall.ManagedDesktopState, error) {
				return telemetryinstall.ManagedDesktopState{Policy: true, Runtime: true}, nil
			}

			config := agentfiles.ConfigPath(accountHome, desktop.Name)
			desktopLog := agentfiles.HookLogPath(accountHome, desktop.Name)
			claudeLog := agentfiles.HookLogPath(home, "claude")
			claudeSettings := filepath.Join(home, ".claude", "settings.json")
			const settings = `{"model":"test-model","hooks":{
				"Stop":[{"hooks":[{"type":"command","command":"/tmp/obs-agent-connector hook claude"},{"type":"command","command":"echo user-stop"}]}],
				"SessionEnd":[{"hooks":[{"type":"command","command":"obs-agent-connector","args":["hook","claude"]},{"type":"command","command":"echo user-end"}]}],
				"PreToolUse":[{"hooks":[{"type":"command","command":"echo user-tool"}]}]
			}}`
			legacyConfig := filepath.Join(home, ".claude", "gtrace.json")
			const legacyConfigBody = `{"enabled":true,"endpoint":"https://legacy.invalid"}`
			claudeConfig := agentfiles.ConfigPath(home, "claude")
			ledger := filepath.Join(agentfiles.Directory(home, "claude"), "custom-state")
			if err := telemetryinstall.WriteRuntimeConfig(claudeConfig, map[string]any{
				"state_dir": ledger, "endpoint": "https://cli.invalid",
			}); err != nil {
				t.Fatal(err)
			}
			preservedFiles := map[string]string{
				agentfiles.ConfigPath(home, desktop.Name): desktopConfigBody,
				legacyConfig:                        legacyConfigBody,
				filepath.Join(ledger, "checkpoint"): "completed turn",
				filepath.Join(machine, "managed-settings.d", desktop.ManagedDropIn): "machine Hook policy",
				filepath.Join(machine, desktop.ManagedRuntime):                      "machine runtime",
			}
			for path, body := range preservedFiles {
				writeClaudeDesktopFixture(t, path, body)
			}
			writeClaudeDesktopFixture(t, executable, "connector")
			writeClaudeDesktopFixture(t, claudeSettings, settings)
			writeClaudeDesktopFixture(t, desktopLog, "Desktop Hook log")
			writeClaudeDesktopFixture(t, claudeLog, "Claude Hook log")
			if tc.configBody != "" {
				writeClaudeDesktopFixture(t, config, tc.configBody)
			}

			args := []string{"uninstall", "--yes"}
			if tc.keepConfig {
				args = append(args, "--keep-config")
			}
			if tc.dryRun {
				args = append(args, "--dry-run")
			}
			output := captureStdout(t, func() {
				if err := Run(args); err != nil {
					t.Fatal(err)
				}
			})
			if !strings.Contains(output, "remove claude-desktop") || !strings.Contains(output, "Shared Claude upload state") {
				t.Fatalf("uninstall omitted the machine removal command or shared state from its plan: %s", output)
			}
			for path, want := range preservedFiles {
				if body, err := os.ReadFile(path); err != nil || string(body) != want {
					t.Fatalf("uninstall changed %s: %v", path, err)
				}
			}
			if tc.dryRun {
				for _, path := range []string{config, desktopLog, claudeLog, executable} {
					if _, err := os.Stat(path); err != nil {
						t.Fatalf("dry-run removed %s: %v", path, err)
					}
				}
				if body, err := os.ReadFile(config); err != nil || string(body) != tc.configBody {
					t.Fatalf("dry-run changed the account config: %v", err)
				}
				return
			}
			if tc.keepConfig && tc.configBody != "" {
				want := map[string]any{
					"enabled": false, "endpoint": "https://example.invalid", "captureContent": "none",
					"headers": map[string]any{"X-Token": "test-token"},
				}
				if actual := readJSONFile(t, config); !reflect.DeepEqual(actual, want) {
					t.Fatalf("retained config did not preserve settings with collection disabled: %v", actual)
				}
			} else if _, err := os.Stat(config); !os.IsNotExist(err) {
				t.Fatalf("uninstall left a Desktop account config: %v", err)
			}
			resolved := claudeconfig.Resolve(claudeconfig.ResolveOptions{Home: accountHome, Desktop: true, Env: map[string]string{"CLAUDE_OTEL_ENABLED": "true"}})
			if resolved.Enabled {
				t.Fatal("the account can still collect with the managed Desktop Hook")
			}
			for _, path := range []string{desktopLog, claudeLog, executable} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("uninstall left %s: %v", path, err)
				}
			}
			if body, err := os.ReadFile(claudeSettings); err != nil || strings.Contains(string(body), "obs-agent-connector") ||
				!strings.Contains(string(body), "echo user-stop") || !strings.Contains(string(body), "echo user-end") ||
				!strings.Contains(string(body), "echo user-tool") || !strings.Contains(string(body), "test-model") {
				t.Fatalf("uninstall did not preserve the unrelated Claude settings and Hooks: %s, %v", body, err)
			}
			settingsAfter := readJSONFile(t, claudeConfig)
			if settingsAfter["state_dir"] != ledger || (!tc.keepConfig && len(settingsAfter) != 1) {
				t.Fatalf("uninstall did not keep the original Claude state_dir: %v", settingsAfter)
			}
		})
	}
}

func TestUninstallClaudeCleanupFailureLeavesCLIForRetry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		adapter      string
		relativePath string
		body         string
		keepConfig   bool
		directory    bool
	}{
		{"Claude Hook settings", "claude", ".claude/settings.json", "{", false, false},
		{"Desktop Hook log", desktop.Name, ".obs-agent-connector/claude-desktop/gtrace-hooks.json", "log", false, true},
		{"Desktop retained config", desktop.Name, ".obs-agent-connector/claude-desktop/gtrace.json", "{", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			executable := filepath.Join(home, ".local", "bin", "obs-agent-connector")
			isolateUninstall(t, home, executable)
			managedDesktopState = func() (telemetryinstall.ManagedDesktopState, error) {
				return telemetryinstall.ManagedDesktopState{Policy: true, Runtime: true}, nil
			}
			profile := filepath.Join(home, ".zshrc")
			pathLine := "export PATH=\"" + filepath.Dir(executable) + ":$PATH\"\n"
			cleanupPath := filepath.Join(home, filepath.FromSlash(tc.relativePath))
			blocker := cleanupPath
			if tc.directory {
				blocker = filepath.Join(cleanupPath, "blocker")
			}
			writeClaudeDesktopFixture(t, profile, pathLine)
			writeClaudeDesktopFixture(t, executable, "connector")
			writeClaudeDesktopFixture(t, blocker, tc.body)
			args := []string{"uninstall", "--yes"}
			if tc.keepConfig {
				args = append(args, "--keep-config")
			}

			err := Run(args)
			if err == nil || !strings.Contains(err.Error(), "remove built-in "+tc.adapter) || !strings.Contains(err.Error(), cleanupPath) {
				t.Fatalf("expected an actionable %s cleanup error, got %v", tc.adapter, err)
			}
			if _, err := os.Stat(executable); err != nil {
				t.Fatalf("uninstall removed CLI before cleanup could be retried: %v", err)
			}
			if body, err := os.ReadFile(profile); err != nil || string(body) != pathLine {
				t.Fatalf("uninstall changed PATH before cleanup could be retried: %v", err)
			}
			if err := os.Remove(blocker); err != nil {
				t.Fatal(err)
			}
			if err := Run(args); err != nil {
				t.Fatalf("uninstall did not recover after removing the blocker: %v", err)
			}
			if _, err := os.Stat(executable); !os.IsNotExist(err) {
				t.Fatalf("successful retry left the CLI: %v", err)
			}
		})
	}
}

func TestUninstallDesktopAccountLookupFailureLeavesCLIForRetry(t *testing.T) {
	home, accountHome := t.TempDir(), t.TempDir()
	executable := filepath.Join(home, ".local", "bin", "obs-agent-connector")
	isolateUninstall(t, home, executable)
	managedDesktopState = func() (telemetryinstall.ManagedDesktopState, error) {
		return telemetryinstall.ManagedDesktopState{Policy: true, Runtime: true}, nil
	}
	lookupErr := errors.New("system account lookup unavailable")
	managedDesktopHome = func() (string, error) { return "", lookupErr }
	profile := filepath.Join(home, ".zshrc")
	pathLine := "export PATH=\"" + filepath.Dir(executable) + ":$PATH\"\n"
	config := agentfiles.ConfigPath(accountHome, desktop.Name)
	environmentConfig := agentfiles.ConfigPath(home, desktop.Name)
	const configBody = `{"enabled":true,"endpoint":"https://example.invalid"}`

	fixtures := map[string]string{
		executable:        "connector",
		profile:           pathLine,
		config:            configBody,
		environmentConfig: configBody,
	}
	for path, body := range fixtures {
		writeClaudeDesktopFixture(t, path, body)
	}

	args := []string{"uninstall", "--yes", "--keep-config"}
	if err := Run(args); !errors.Is(err, lookupErr) {
		t.Fatalf("uninstall did not report the account lookup failure: %v", err)
	}
	for path, want := range fixtures {
		if body, err := os.ReadFile(path); err != nil || string(body) != want {
			t.Fatalf("uninstall changed %s before the account lookup could be retried: %v", path, err)
		}
	}

	managedDesktopHome = func() (string, error) { return accountHome, nil }
	if err := Run(args); err != nil {
		t.Fatalf("uninstall failed after the account lookup recovered: %v", err)
	}
	if got := readJSONFile(t, config)["enabled"]; got != false {
		t.Fatalf("retry left the Desktop account enabled: %v", got)
	}
	if body, err := os.ReadFile(environmentConfig); err != nil || string(body) != configBody {
		t.Fatalf("retry changed the environment-home config: %v", err)
	}
	if _, err := os.Stat(executable); !os.IsNotExist(err) {
		t.Fatalf("successful retry left the CLI: %v", err)
	}
	if body, err := os.ReadFile(profile); err != nil || strings.Contains(string(body), strings.TrimSpace(pathLine)) {
		t.Fatalf("successful retry left the installer PATH entry: %v", err)
	}
}

func isolateUninstall(t *testing.T, home, executable string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", t.TempDir())
	for _, env := range []string{"OBS_AGENT_CONNECTOR_CONFIG", "CODEX_HOME", "PI_CODING_AGENT_DIR", "WORKBUDDY_CONFIG_DIR", "CODEBUDDY_CONFIG_DIR"} {
		t.Setenv(env, "")
	}
	// An explicit fixture takes precedence over the Codex Desktop bundle.
	codex := filepath.Join(t.TempDir(), "codex-stub.exe")
	if err := os.WriteFile(codex, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_BINARY", codex)

	originalExecutable, originalEvalSymlinks, originalOS := currentExecutable, currentEvalSymlinks, currentGOOS
	originalHome, originalState, originalPaths, originalRemove := managedDesktopHome, managedDesktopState, managedDesktopPaths, removeManagedDesktop
	t.Cleanup(func() {
		currentExecutable, currentEvalSymlinks, currentGOOS = originalExecutable, originalEvalSymlinks, originalOS
		managedDesktopHome, managedDesktopState, managedDesktopPaths, removeManagedDesktop = originalHome, originalState, originalPaths, originalRemove
	})
	currentExecutable = func() (string, error) { return executable, nil }
	currentEvalSymlinks = func(path string) (string, error) { return path, nil }
	currentGOOS = "linux"
	managedDesktopHome = func() (string, error) { return home, nil }
	managedDesktopState = func() (telemetryinstall.ManagedDesktopState, error) {
		return telemetryinstall.ManagedDesktopState{}, nil
	}
	managedDesktopPaths = func() (desktop.MachinePaths, error) {
		return desktop.MachinePaths{RuntimePath: filepath.Join(home, "mock-machine", desktop.ManagedRuntime)}, nil
	}
	removeManagedDesktop = func(string) error {
		t.Fatal("uninstall attempted privileged Desktop removal")
		return nil
	}
}
