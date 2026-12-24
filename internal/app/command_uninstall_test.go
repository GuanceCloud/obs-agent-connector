package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/antigravity"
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
		"Built-in Agents: Clean up current-user integrations for antigravity, claude, claude-desktop, codebuddy, codex, cursor, dcode, devin, grok, kiro, omp, pi, qwenwork-cn, and workbuddy. Remove managed config, logs, and state.",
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
			if err == nil || !strings.Contains(err.Error(), "run obs-agent-connector uninstall from the regular connector CLI") {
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
		return "", desktop.ErrNotSessionAccount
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
	for _, adapter := range []string{"claude", desktop.Name, "codebuddy", "codex", "cursor", "dcode", "devin", "grok", "kiro"} {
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

func TestAntigravityUninstallAndPurge(t *testing.T) {
	const userHook = `{"Stop":[{"command":"fixture status"}]}`
	const globalConfig = `{}`
	const binary = "fixture connector"
	const snake = "state_dir"
	const camel = "stateDir"
	uninstall := []string{"uninstall", "--yes"}
	keepConfig := []string{"uninstall", "--yes", "--keep-config"}
	remove := []string{"remove", "antigravity", "--yes", "--purge-config"}
	for _, test := range []struct {
		name, alias, location            string
		args                             []string
		state, keepConfig, keepConnector bool
	}{
		{name: "uninstall", args: uninstall, state: true},
		{name: "uninstall keep config", args: keepConfig, state: true, keepConfig: true},
		{name: "remove purge", args: remove, state: true, keepConnector: true},
		{name: "remove purge without state", args: remove, keepConnector: true},
		{name: "uninstall snake relative", args: uninstall, alias: snake, location: "relative", state: true},
		{name: "uninstall camel absolute", args: uninstall, alias: camel, location: "absolute", state: true},
		{name: "uninstall keep config snake home", args: keepConfig, alias: snake, location: "home", state: true, keepConfig: true},
		{name: "uninstall keep config camel relative", args: keepConfig, alias: camel, location: "relative", state: true, keepConfig: true},
		{name: "remove purge snake absolute", args: remove, alias: snake, location: "absolute", state: true, keepConnector: true},
		{name: "remove purge camel home", args: remove, alias: camel, location: "home", state: true, keepConnector: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			executable := filepath.Join(home, ".local", "bin", "obs-agent-connector")
			isolateUninstall(t, home, executable)
			root := filepath.Join(home, agentfiles.RootDirectoryName)
			globalPath := filepath.Join(root, configFileName)
			dir := agentfiles.Directory(home, "antigravity")
			configPath := agentfiles.ConfigPath(home, "antigravity")
			logPath := agentfiles.HookLogPath(home, "antigravity")
			defaultState := filepath.Join(dir, "state")
			hookPath := antigravity.HooksPath(home)
			files := map[string]string{
				executable: binary, globalPath: globalConfig,
				logPath: `{"message":"hook invoked"}` + "\n", hookPath: `{"orca-status":` + userHook + `}`,
			}
			kept := make(map[string]string)
			config := map[string]any{"enabled": false}
			absent := []string{logPath, defaultState}
			hash := strings.Repeat("a", 64)
			stateFiles := []string{
				"ingest.lock", "locks/aa.lock", "journal/" + hash + ".jsonl",
				"queue/event-" + hash[:32] + ".json", "metrics/" + hash + ".pb",
				"uploads/" + hash + "/claim.json", "uploads/" + hash + "/traces.json",
				"uploads/" + hash + "/metrics.json", "uploads/" + hash + "/completed.json",
				"uploads/" + hash + "/completed.json.tmp", "uploads/" + hash + "/metrics.json.tmp", "uploads/" + hash + "/traces.json.tmp",
			}
			interruptedWrites := []string{"journal/.tmp-192361", "queue/.tmp-47472", "metrics/.tmp-68191"}
			if test.state {
				for _, name := range stateFiles {
					files[filepath.Join(defaultState, filepath.FromSlash(name))] = ""
				}
				for _, name := range interruptedWrites {
					files[filepath.Join(defaultState, filepath.FromSlash(name))] = "partial fixture"
				}
			}
			if test.alias != "" {
				custom := filepath.Join(home, "shared-state")
				switch test.location {
				case "relative":
					custom = filepath.Join(dir, "shared-state")
					config[test.alias] = "shared-state"
				case "absolute":
					config[test.alias] = custom
				case "home":
					config[test.alias] = "~/shared-state"
				}
				if test.alias == snake {
					ignored := filepath.Join(home, "ignored-state")
					config[camel] = ignored
					kept[filepath.Join(ignored, "ingest.lock")] = ""
					kept[filepath.Join(ignored, ".obs-agent-connector-antigravity", "ingest.lock")] = ""
				} else {
					config[snake] = " "
				}
				private := filepath.Join(custom, ".obs-agent-connector-antigravity")
				absent = append(absent, private)
				for _, name := range append(stateFiles, interruptedWrites...) {
					files[filepath.Join(private, filepath.FromSlash(name))] = ""
					kept[filepath.Join(custom, filepath.FromSlash(name))] = ""
				}
				for _, name := range []string{
					"notes.txt", "queue/other-job.json", "metrics/other.pb",
					"uploads/" + hash + "/notes.txt", "uploads/other-service/completed.json",
				} {
					kept[filepath.Join(custom, filepath.FromSlash(name))] = "unrelated fixture"
				}
				for _, name := range interruptedWrites {
					kept[filepath.Join(custom, filepath.FromSlash(name))] = "unidentified temporary fixture"
				}
			}
			body, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			files[configPath] = string(body)
			for path, body := range kept {
				files[path] = body
			}
			for path, body := range files {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := telemetryinstall.InstallAntigravity(telemetryinstall.CodexOptions{Home: home, SourceExecutable: executable, NoConfig: true}); err != nil {
				t.Fatal(err)
			}
			if hooks, err := antigravity.ReadHookSettings(hookPath); err != nil || hooks[antigravity.ManagedHookName] == nil {
				t.Fatalf("missing managed hook before removal: %v", err)
			}

			if err := Run(test.args); err != nil {
				t.Fatal(err)
			}
			hooks, err := antigravity.ReadHookSettings(hookPath)
			if err != nil || len(hooks) != 1 || hooks[antigravity.ManagedHookName] != nil {
				t.Fatalf("expected only the unrelated hook after removal: %v", err)
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, hooks["orca-status"]); err != nil || compact.String() != userHook {
				t.Fatalf("removal changed the unrelated hook: %v", err)
			}

			if test.keepConfig {
				kept[configPath] = files[configPath]
				entries, err := os.ReadDir(dir)
				wantEntries := 1
				if test.location == "relative" {
					wantEntries++
				}
				if err != nil || len(entries) != wantEntries {
					t.Fatalf("unexpected files in the Antigravity directory: %v", err)
				}
			} else {
				absent = append(absent, configPath)
				if test.location != "relative" {
					absent = append(absent, dir)
				}
			}
			if test.keepConfig || test.keepConnector {
				kept[globalPath] = globalConfig
			} else {
				absent = append(absent, globalPath)
				if test.location != "relative" {
					absent = append(absent, root)
				}
			}
			if test.keepConnector {
				kept[executable] = binary
			} else {
				absent = append(absent, executable)
			}
			assertUninstallFiles(t, kept)
			for _, path := range absent {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected %s to be absent after removal: %v", path, err)
				}
			}
			if test.keepConfig {
				output := captureStdout(t, func() {
					if err := Run(test.args); err != nil {
						t.Fatal(err)
					}
				})
				if strings.Contains(output, "failed to remove built-in antigravity") {
					t.Fatal("repeated uninstall reported an Antigravity cleanup failure")
				}
				assertUninstallFiles(t, kept)
			}
		})
	}
}

func TestAntigravityReportsStatePurgeFailure(t *testing.T) {
	home := t.TempDir()
	executable := filepath.Join(home, "obs-agent-connector")
	isolateUninstall(t, home, executable)
	state := filepath.Join(home, "not-a-directory")
	if err := os.WriteFile(state, []byte("unrelated fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := agentfiles.ConfigPath(home, "antigravity")
	body := `{"enabled":false,"state_dir":"~/not-a-directory"}`
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := telemetryinstall.InstallAntigravity(telemetryinstall.CodexOptions{Home: home, SourceExecutable: executable, NoConfig: true}); err != nil {
		t.Fatal(err)
	}
	if err := Run([]string{"remove", "antigravity", "--yes", "--purge-config"}); err == nil || !strings.Contains(err.Error(), "purge Antigravity state") {
		t.Fatalf("remove did not surface the state cleanup error: %v", err)
	}
	hookPath := antigravity.HooksPath(home)
	if hooks, err := antigravity.ReadHookSettings(hookPath); err != nil || hooks[antigravity.ManagedHookName] == nil {
		t.Fatalf("remove did not retain the registration for retry: %v", err)
	}
	output := captureStdout(t, func() {
		if err := Run([]string{"uninstall", "--yes", "--keep-config"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(output, "failed to remove built-in antigravity") || !strings.Contains(output, "purge Antigravity state") {
		t.Fatal("uninstall did not report the state cleanup error")
	}
	if hooks, err := antigravity.ReadHookSettings(hookPath); err != nil || hooks[antigravity.ManagedHookName] != nil {
		t.Fatalf("uninstall left the managed hook registered: %v", err)
	}
	assertUninstallFiles(t, map[string]string{config: body, state: "unrelated fixture"})
}

func TestUninstallClaudeDesktopWithMachineHooks(t *testing.T) {
	const desktopConfigBody = `{ "enabled": true, "endpoint": "https://example.invalid", "headers": {"X-Token": "test-token"}, "captureContent": "none" }`
	for _, tc := range []struct {
		name           string
		missingPolicy  bool
		missingRuntime bool
		missingConfig  bool
		keepConfig     bool
		dryRun         bool
		decline        bool
	}{
		{name: "remove both machine and account files"},
		{name: "keep config bytes", keepConfig: true},
		{name: "runtime only and no account config", missingPolicy: true, missingConfig: true, keepConfig: true},
		{name: "policy only", missingRuntime: true},
		{name: "preview", keepConfig: true, dryRun: true},
		{name: "decline at confirmation", decline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, accountHome := t.TempDir(), t.TempDir()
			executable := filepath.Join(home, ".local", "bin", "obs-agent-connector")
			isolateUninstall(t, home, executable)
			paths := stubUninstallMachine(t, !tc.missingPolicy, !tc.missingRuntime)
			fixtureState := managedDesktopState
			managedDesktopState = func() (telemetryinstall.ManagedDesktopState, error) {
				state, err := fixtureState()
				state.Blocked = errors.New("another machine policy disables Hooks")
				return state, err
			}
			homeLookups := 0
			managedDesktopHome = func() (string, error) {
				homeLookups++
				return accountHome, nil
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
			ledger := filepath.Join(home, ".claude", "state", "gtrace-agent", "checkpoint")
			globalConfig := filepath.Join(home, ".obs-agent-connector", "config.json")
			profile := filepath.Join(home, ".zshrc")
			pathLine := "export PATH=\"" + filepath.Dir(executable) + ":$PATH\"\n"
			const claudeConfigBody = `{ "endpoint": "https://cli.invalid" }`
			preservedFiles := map[string]string{
				agentfiles.ConfigPath(home, desktop.Name):        desktopConfigBody,
				agentfiles.ConfigPath(t.TempDir(), desktop.Name): desktopConfigBody,
				legacyConfig: legacyConfigBody,
				filepath.Join(paths.Directory, "managed-settings.json"):         `{"disableAllHooks":true}`,
				filepath.Join(filepath.Dir(paths.PolicyPath), "60-custom.json"): `{"custom":true}`,
			}
			userFiles := map[string]string{
				executable:     "connector",
				desktopLog:     "Desktop Hook log",
				claudeLog:      "Claude Hook log",
				claudeSettings: settings,
				claudeConfig:   claudeConfigBody,
				globalConfig:   "{}",
				ledger:         "completed turn",
				profile:        pathLine,
			}
			if !tc.missingConfig {
				userFiles[config] = desktopConfigBody
			}
			for path, body := range preservedFiles {
				writeClaudeDesktopFixture(t, path, body)
			}
			for path, body := range userFiles {
				writeClaudeDesktopFixture(t, path, body)
			}
			removals := 0
			removeManagedDesktop = func(string) error {
				removals++
				if homeLookups != 1 {
					t.Fatalf("expected one account lookup before authorization, got %d", homeLookups)
				}
				assertUninstallFiles(t, userFiles)
				return removeUninstallMachineFixture(paths)
			}

			args := []string{"uninstall"}
			confirmation := stubUninstallConfirmation(t, strings.NewReader("no\n"))
			if !tc.decline {
				args = append(args, "--yes")
			}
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
			for _, want := range []string{paths.PolicyPath, paths.RuntimePath, "administrator authorization required"} {
				if !strings.Contains(output, want) {
					t.Fatalf("uninstall omitted %q from the machine removal plan: %s", want, output)
				}
			}
			wantPrompts := 0
			if tc.decline {
				wantPrompts = 1
			}
			if prompts := strings.Count(confirmation.String(), "Continue uninstall?"); prompts != wantPrompts {
				t.Fatalf("got %d connector confirmations, want %d", prompts, wantPrompts)
			}
			assertUninstallFiles(t, preservedFiles)
			if tc.dryRun || tc.decline {
				if removals != 0 || homeLookups != 0 {
					t.Fatalf("preview or decline made %d removal calls and %d account lookups", removals, homeLookups)
				}
				assertUninstallFiles(t, userFiles)
				state, err := fixtureState()
				if err != nil || !state.Policy || !state.Runtime {
					t.Fatalf("preview or decline removed machine files: %+v, %v", state, err)
				}
				return
			}
			if removals != 1 || homeLookups != 1 {
				t.Fatalf("expected one removal and one account lookup, got %d and %d", removals, homeLookups)
			}
			removed := []string{paths.PolicyPath, paths.RuntimePath, desktopLog, claudeLog, executable, ledger}
			if tc.keepConfig {
				assertUninstallFiles(t, map[string]string{globalConfig: "{}", claudeConfig: claudeConfigBody})
			} else {
				removed = append(removed, globalConfig, claudeConfig)
			}
			if tc.keepConfig && !tc.missingConfig {
				assertUninstallFiles(t, map[string]string{config: desktopConfigBody})
			} else {
				removed = append(removed, config)
			}
			for _, path := range removed {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("uninstall left %s: %v", path, err)
				}
			}
			if body, err := os.ReadFile(profile); err != nil || string(body) != "" {
				t.Fatalf("uninstall left the installer PATH entry: %v", err)
			}
			if body, err := os.ReadFile(claudeSettings); err != nil || strings.Contains(string(body), "obs-agent-connector") ||
				!strings.Contains(string(body), "echo user-stop") || !strings.Contains(string(body), "echo user-end") ||
				!strings.Contains(string(body), "echo user-tool") || !strings.Contains(string(body), "test-model") {
				t.Fatalf("uninstall did not preserve the unrelated Claude settings and Hooks: %s, %v", body, err)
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
		directory    bool
	}{
		{"Claude Hook settings", "claude", ".claude/settings.json", "{", false},
		{"Desktop Hook log", desktop.Name, ".obs-agent-connector/claude-desktop/gtrace-hooks.json", "log", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			executable := filepath.Join(home, ".local", "bin", "obs-agent-connector")
			isolateUninstall(t, home, executable)
			paths := stubUninstallMachine(t, true, true)
			removals := 0
			removeManagedDesktop = func(string) error {
				removals++
				return removeUninstallMachineFixture(paths)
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
			if removals != 1 {
				t.Fatalf("user cleanup retry called the machine remover again, total calls %d", removals)
			}
		})
	}
}

func TestUninstallDesktopAccountLookupFailureLeavesCLIForRetry(t *testing.T) {
	home, accountHome := t.TempDir(), t.TempDir()
	executable := filepath.Join(home, ".local", "bin", "obs-agent-connector")
	isolateUninstall(t, home, executable)
	paths := stubUninstallMachine(t, true, true)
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
		paths.PolicyPath:  "OBS policy",
		paths.RuntimePath: "OBS runtime",
	}
	for path, body := range fixtures {
		writeClaudeDesktopFixture(t, path, body)
	}

	args := []string{"uninstall", "--yes", "--keep-config"}
	if err := Run(args); !errors.Is(err, lookupErr) {
		t.Fatalf("uninstall did not report the account lookup failure: %v", err)
	}
	assertUninstallFiles(t, fixtures)

	managedDesktopHome = func() (string, error) { return accountHome, nil }
	removeManagedDesktop = func(string) error { return removeUninstallMachineFixture(paths) }
	if err := Run(args); err != nil {
		t.Fatalf("uninstall failed after the account lookup recovered: %v", err)
	}
	assertUninstallFiles(t, map[string]string{config: configBody, environmentConfig: configBody})
	for _, path := range []string{executable, paths.PolicyPath, paths.RuntimePath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("successful retry left %s: %v", path, err)
		}
	}
	if body, err := os.ReadFile(profile); err != nil || strings.Contains(string(body), strings.TrimSpace(pathLine)) {
		t.Fatalf("successful retry left the installer PATH entry: %v", err)
	}
}

func TestUninstallDesktopMachineFailureKeepsUserFilesForRetry(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"inspection error", "inspect Claude Desktop machine files"},
		{"authorization declined", "remove Claude Desktop machine files"},
		{"runtime remains", "machine files remain"},
		{"verification error", "verify Claude Desktop machine file removal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			executable := filepath.Join(home, ".local", "bin", "obs-agent-connector")
			isolateUninstall(t, home, executable)
			paths := stubUninstallMachine(t, true, true)
			fixtureState := managedDesktopState
			stateError := func() (telemetryinstall.ManagedDesktopState, error) {
				return telemetryinstall.ManagedDesktopState{}, errors.New("machine inspection unavailable")
			}
			if tc.name == "inspection error" {
				managedDesktopState = stateError
			}
			removeManagedDesktop = func(string) error {
				switch tc.name {
				case "authorization declined":
					return errors.New("administrator authorization canceled")
				case "runtime remains":
					return os.Remove(paths.PolicyPath)
				case "verification error":
					managedDesktopState = stateError
					return removeUninstallMachineFixture(paths)
				default:
					t.Fatal("uninstall attempted removal despite the inspection failure")
					return nil
				}
			}
			config := agentfiles.ConfigPath(home, desktop.Name)
			userFiles := map[string]string{
				executable: "connector",
				config:     `{"enabled":true}`,
				agentfiles.HookLogPath(home, desktop.Name):                 "Desktop Hook log",
				filepath.Join(home, ".zshrc"):                              "export PATH=\"" + filepath.Dir(executable) + ":$PATH\"\n",
				filepath.Join(home, ".obs-agent-connector", "config.json"): "{}",
			}
			for path, body := range userFiles {
				writeClaudeDesktopFixture(t, path, body)
			}
			args := []string{"uninstall", "--yes"}
			if err := Run(args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected machine failure containing %q, got %v", tc.want, err)
			}
			assertUninstallFiles(t, userFiles)
			if tc.name == "authorization declined" {
				assertUninstallFiles(t, map[string]string{paths.PolicyPath: "OBS policy", paths.RuntimePath: "OBS runtime"})
			}
			managedDesktopState = fixtureState
			removeManagedDesktop = func(string) error { return removeUninstallMachineFixture(paths) }
			if err := Run(args); err != nil {
				t.Fatalf("uninstall failed after the machine blocker was cleared: %v", err)
			}
			for _, path := range []string{executable, config, paths.PolicyPath, paths.RuntimePath} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("successful retry left %s: %v", path, err)
				}
			}
		})
	}
}

func TestUninstallRefreshesDesktopMachinePlanAfterConfirmation(t *testing.T) {
	home := t.TempDir()
	executable := filepath.Join(home, ".local", "bin", "obs-agent-connector")
	isolateUninstall(t, home, executable)
	paths := stubUninstallMachine(t, false, false)
	writeClaudeDesktopFixture(t, executable, "connector")
	prompt := stubUninstallConfirmation(t, uninstallConfirmationReader(func(p []byte) (int, error) {
		writeClaudeDesktopFixture(t, paths.PolicyPath, "OBS policy")
		writeClaudeDesktopFixture(t, paths.RuntimePath, "OBS runtime")
		return copy(p, "yes\n"), io.EOF
	}))
	removeManagedDesktop = func(string) error { return removeUninstallMachineFixture(paths) }
	output := captureStdout(t, func() {
		if err := Run([]string{"uninstall"}); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Count(prompt.String(), "Continue uninstall?") != 1 {
		t.Fatalf("expected one connector confirmation, got %s", prompt)
	}
	for _, want := range []string{paths.PolicyPath, paths.RuntimePath, "administrator authorization required"} {
		if !strings.Contains(output, want) {
			t.Fatalf("updated uninstall plan omitted %q: %s", want, output)
		}
	}
	for _, path := range []string{paths.PolicyPath, paths.RuntimePath, executable} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("uninstall left %s: %v", path, err)
		}
	}
}

func stubUninstallMachine(t *testing.T, policy, runtime bool) desktop.MachinePaths {
	t.Helper()
	root := t.TempDir()
	paths := desktop.MachinePaths{
		Directory:   root,
		PolicyPath:  filepath.Join(root, "managed-settings.d", desktop.ManagedDropIn),
		RuntimePath: filepath.Join(root, desktop.ManagedRuntime),
	}
	if policy {
		writeClaudeDesktopFixture(t, paths.PolicyPath, "OBS policy")
	}
	if runtime {
		writeClaudeDesktopFixture(t, paths.RuntimePath, "OBS runtime")
	}
	managedDesktopPaths = func() (desktop.MachinePaths, error) { return paths, nil }
	managedDesktopState = func() (telemetryinstall.ManagedDesktopState, error) {
		_, policyErr := os.Stat(paths.PolicyPath)
		_, runtimeErr := os.Stat(paths.RuntimePath)
		state := telemetryinstall.ManagedDesktopState{Policy: policyErr == nil, Runtime: runtimeErr == nil}
		if os.IsNotExist(policyErr) {
			policyErr = nil
		}
		if os.IsNotExist(runtimeErr) {
			runtimeErr = nil
		}
		return state, errors.Join(policyErr, runtimeErr)
	}
	return paths
}

func removeUninstallMachineFixture(paths desktop.MachinePaths) error {
	return errors.Join(removeFileIfExists(paths.PolicyPath), removeFileIfExists(paths.RuntimePath))
}

type uninstallConfirmationReader func([]byte) (int, error)

func (r uninstallConfirmationReader) Read(p []byte) (int, error) { return r(p) }

func stubUninstallConfirmation(t *testing.T, input io.Reader) *bytes.Buffer {
	t.Helper()
	originalInput, originalOutput := confirmInput, confirmOutput
	t.Cleanup(func() { confirmInput, confirmOutput = originalInput, originalOutput })
	var output bytes.Buffer
	confirmInput, confirmOutput = input, &output
	return &output
}

func assertUninstallFiles(t *testing.T, files map[string]string) {
	t.Helper()
	for path, want := range files {
		if body, err := os.ReadFile(path); err != nil || string(body) != want {
			t.Fatalf("uninstall changed %s: %v", path, err)
		}
	}
}

func isolateUninstall(t *testing.T, home, executable string) {
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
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
