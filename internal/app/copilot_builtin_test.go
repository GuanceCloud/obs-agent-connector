package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/agent"
	telemetryinstall "github.com/GuanceCloud/obs-agent-connector/internal/install"
)

func TestCopilotBuiltinDispatchAndUpdatePreserveConfiguration(t *testing.T) {
	home, settings, executable := copilotAppTestEnvironment(t)
	original := []byte("{\n // Preserve editor preferences and the old Local option.\n \"editor.fontSize\": 14,\n \"github.copilot.chat.otel.enabled\": true,\n \"chat.agentHost.otel.enabled\": false,\n}\n")
	writeCopilotAppTestFile(t, settings, original)
	userHooks := filepath.Join(os.Getenv("COPILOT_HOME"), "hooks", "obs-agent-connector.json")
	writeCopilotAppTestFile(t, userHooks, []byte(`{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"printf user-hook"}]}}`))
	enabled := true
	output := captureStdout(t, func() {
		if err := installBuiltinAdapter(agent.Get("copilot-vscode"), installInput{
			Endpoint: "https://collector.invalid", XToken: "synthetic-app-secret", CaptureContent: "none", MaxChars: 512,
			Enabled: &enabled, AgentID: "copilot-app-test", AgentName: "Copilot App Test", Headers: []string{"Region=local"},
		}, false); err != nil {
			t.Fatal(err)
		}
	})
	for _, expected := range []string{"GitHub Copilot for VS Code", "shared user service", "Fully quit VS Code", "VS Code titles", "activeAgent", "existing choices are preserved", "including other providers"} {
		if !strings.Contains(output, expected) {
			t.Fatalf("builtin installation did not explain %q: %s", expected, output)
		}
	}
	if strings.Contains(output, "synthetic-app-secret") || strings.Contains(output, "codebuddy") {
		t.Fatalf("Copilot installation leaked credentials or another Agent: %s", output)
	}
	configFile := filepath.Join(home, ".obs-agent-connector", "copilot-vscode", "gtrace.json")
	config := readJSONFile(t, configFile)
	headers := config["headers"].(map[string]any)
	if config["enabled"] != true || config["captureContent"] != "none" || config["max_chars"] != float64(512) || config["endpoint"] != "https://collector.invalid" || headers["X-Token"] != "synthetic-app-secret" || headers["Region"] != "local" {
		t.Fatalf("builtin dispatch lost install settings: %#v", config)
	}
	if bytes.Contains(readCopilotAppTestFile(t, userHooks), []byte("hook copilot")) {
		t.Fatal("shared ingress installed a business Hook")
	}
	if _, err := os.Stat(filepath.Join(home, ".copilot", "hooks", "obs-agent-connector.json")); !os.IsNotExist(err) {
		t.Fatal("shared ingress created an extra Hook file")
	}

	if !bytes.Contains(readCopilotAppTestFile(t, userHooks), []byte("printf user-hook")) {
		t.Fatal("installation removed an unrelated user Hook")
	}
	installedSettings := readCopilotAppTestFile(t, settings)
	if !bytes.Contains(installedSettings, []byte("Preserve editor preferences")) || !bytes.Contains(installedSettings, []byte(`"github.copilot.chat.otel.enabled": true`)) || !bytes.Contains(installedSettings, []byte(`"chat.agentHost.copilot.runtimePath"`)) || bytes.Contains(installedSettings, []byte(`"chat.agentHost.otel.captureContent"`)) {
		t.Fatalf("installation changed JSONC/Local settings or missed new Harness settings: %s", installedSettings)
	}
	if marker, ok := agent.InstalledMarker(agent.Get("copilot-vscode")); !ok || marker != filepath.Join(home, ".obs-agent-connector", "copilot-vscode", "registration.json") {
		t.Fatalf("app installation is not discoverable as copilot: %q %t", marker, ok)
	}
	configBefore := readCopilotAppTestFile(t, configFile)
	output = captureStdout(t, func() {
		if err := update([]string{"copilot-vscode", "--yes"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(output, "copilot-vscode (reconcile built-in adapter)") || !strings.Contains(output, "will not be modified") || strings.Contains(output, "synthetic-app-secret") {
		t.Fatalf("unexpected built-in update plan: %s", output)
	}
	if strings.Contains(output, "VS Code titles") {
		t.Fatal("configuration-preserving update claimed to apply a title default")
	}
	if !bytes.Equal(configBefore, readCopilotAppTestFile(t, configFile)) || !bytes.Equal(installedSettings, readCopilotAppTestFile(t, settings)) {
		t.Fatal("public update changed GTrace or VS Code runtime settings")
	}
	if _, err := os.Stat(executable); err != nil {
		t.Fatal("update removed the shared connector executable")
	}
}

func TestCopilotBuiltinTargetsKeepIndependentIdentityAndLifecycle(t *testing.T) {
	home, settings, _ := copilotAppTestEnvironment(t)
	original := []byte(`{"editor.fontSize":17}`)
	writeCopilotAppTestFile(t, settings, original)
	personal := filepath.Join(home, ".copilot", "settings.json")
	personalBody := []byte(`{"telemetry":{"captureContent":false},"userPreference":"keep"}`)
	writeCopilotAppTestFile(t, personal, personalBody)
	captureStdout(t, func() {
		for _, name := range []string{"copilot-cli", "copilot-vscode"} {
			mode := "full"
			if name == "copilot-cli" {
				mode = "none"
			}
			if err := installBuiltinAdapter(agent.Get(name), installInput{
				Endpoint: "https://" + name + ".invalid", XToken: "synthetic-" + name,
				AgentID: "agent-" + name, AgentName: "instance-" + name, CaptureContent: mode,
			}, false); err != nil {
				t.Fatal(err)
			}
			if name == "copilot-cli" && !bytes.Equal(readCopilotAppTestFile(t, settings), original) {
				t.Fatal("CLI installation changed VS Code settings")
			}
		}
	})
	if !bytes.Equal(readCopilotAppTestFile(t, personal), personalBody) {
		t.Fatal("independent capture modes changed shared personal settings")
	}
	for _, name := range []string{"copilot-cli", "copilot-vscode"} {
		path := filepath.Join(home, ".obs-agent-connector", name, "gtrace.json")
		cfg := readJSONFile(t, path)
		attrs := cfg["resourceAttributes"].(map[string]any)
		if cfg["endpoint"] != "https://"+name+".invalid" || attrs["agent_id"] != "agent-"+name || attrs["agent_runtime"] != name {
			t.Fatalf("target configuration or identity crossed: %s", name)
		}
		if _, ok := agent.InstalledMarker(agent.Get(name)); !ok {
			t.Fatalf("target was not independently discoverable: %s", name)
		}
	}
	vscodeConfig := filepath.Join(home, ".obs-agent-connector", "copilot-vscode", "gtrace.json")
	vscodeBefore, settingsBefore := readCopilotAppTestFile(t, vscodeConfig), readCopilotAppTestFile(t, settings)
	captureStdout(t, func() {
		if err := remove([]string{"copilot-cli", "--yes"}); err != nil {
			t.Fatal(err)
		}
	})
	if !bytes.Equal(readCopilotAppTestFile(t, vscodeConfig), vscodeBefore) || !bytes.Equal(readCopilotAppTestFile(t, settings), settingsBefore) || !bytes.Equal(readCopilotAppTestFile(t, personal), personalBody) {
		t.Fatal("CLI removal changed VS Code or personal configuration")
	}
	if _, ok := agent.InstalledMarker(agent.Get("copilot-cli")); ok {
		t.Fatal("removed CLI target is still installed")
	}
	if _, ok := agent.InstalledMarker(agent.Get("copilot-vscode")); !ok {
		t.Fatal("CLI removal hid the VS Code target")
	}
	receiver := readJSONFile(t, filepath.Join(home, ".obs-agent-connector", "receiver", "config.json"))
	consumers := receiver["consumers"].(map[string]any)
	if _, exists := consumers["copilot-cli"]; exists || consumers["copilot-vscode"] == nil {
		t.Fatal("CLI removal changed the other receiver consumer")
	}
}

func TestCopilotConfigToggleAndRemoveRespectManagedOwnership(t *testing.T) {
	home, settings, executable := copilotAppTestEnvironment(t)
	writeCopilotAppTestFile(t, settings, []byte(`{"editor.fontSize":14,"github.copilot.chat.otel.enabled":true,"chat.agentHost.otel.enabled":false}`))
	userHooks := filepath.Join(os.Getenv("COPILOT_HOME"), "hooks", "obs-agent-connector.json")
	writeCopilotAppTestFile(t, userHooks, []byte(`{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"printf user-hook"}]}}`))
	captureStdout(t, func() {
		if err := installBuiltinAdapter(agent.Get("copilot-vscode"), installInput{Endpoint: "https://collector.invalid", XToken: "synthetic-app-secret", CaptureContent: "preview"}, false); err != nil {
			t.Fatal(err)
		}
		if err := disable([]string{"copilot-vscode"}); err != nil {
			t.Fatal(err)
		}
		if err := configCommand([]string{"copilot-vscode", "edit", "--capture-content", "none"}); err != nil {
			t.Fatal(err)
		}
	})
	configFile := filepath.Join(home, ".obs-agent-connector", "copilot-vscode", "gtrace.json")
	config := readJSONFile(t, configFile)
	values := readJSONFile(t, settings)
	if config["enabled"] != false || config["captureContent"] != "none" || values["chat.agentHost.otel.enabled"] != false || values["chat.agentHost.otel.captureContent"] != nil {
		t.Fatalf("toggle/config edit did not synchronize managed native settings: config=%#v settings=%#v", config, values)
	}
	// A later user edit relinquishes ownership of this setting. Neither config
	// reconciliation nor removal should replace it with a receipt value.
	customOutput := filepath.Join(home, "external-native", "user.jsonl")
	values["chat.agentHost.otel.outfile"], values["editor.fontSize"] = customOutput, 19
	writeCopilotAppTestJSON(t, settings, values)
	output := captureStdout(t, func() {
		if err := enable([]string{"copilot-vscode"}); err != nil {
			t.Fatal(err)
		}
		if err := configCommand([]string{"copilot-vscode", "edit", "--capture-content", "full", "--max-chars", "256"}); err != nil {
			t.Fatal(err)
		}
	})
	values = readJSONFile(t, settings)
	if values["chat.agentHost.otel.enabled"] != false || values["chat.agentHost.otel.captureContent"] != nil || values["chat.agentHost.otel.outfile"] != customOutput || values["editor.fontSize"] != float64(19) {
		t.Fatalf("managed synchronization overwrote a subsequent user edit: %#v", values)
	}
	if strings.Contains(output, "synthetic-app-secret") {
		t.Fatal("config/toggle output exposed upload credentials")
	}
	config = readJSONFile(t, configFile)
	if config["enabled"] != true || config["captureContent"] != "full" || config["max_chars"] != float64(256) {
		t.Fatalf("config commands did not preserve requested settings: %#v", config)
	}
	externalState := filepath.Join(home, "external-state")
	config["stateDir"] = externalState
	config["nativeFiles"] = []string{customOutput, filepath.Join(home, "external-native", "cli.jsonl")}
	writeCopilotAppTestJSON(t, configFile, config)
	kept := map[string][]byte{
		customOutput:                             []byte("keep native user data\n"),
		filepath.Join(externalState, "sentinel"): []byte("keep custom state\n"),
		filepath.Join(os.Getenv("COPILOT_HOME"), "session-state", "user-session", "events.jsonl"): []byte("keep user transcript\n"),
		filepath.Join(os.Getenv("COPILOT_HOME"), "config.json"):                                   []byte("{\"userPreference\":true}\n"),
		filepath.Join(home, ".obs-agent-connector", "other-agent", "sentinel"):                    []byte("keep unrelated adapter\n"),
	}
	for path, body := range kept {
		writeCopilotAppTestFile(t, path, body)
	}
	configBefore, settingsBefore := readCopilotAppTestFile(t, configFile), readCopilotAppTestFile(t, settings)
	output = captureStdout(t, func() {
		if err := remove([]string{"copilot-vscode", "--dry-run", "--purge-config", "--yes"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(output, "Remove plan:") || !strings.Contains(output, "GitHub Copilot native OTLP settings and shared receiver demand") || !strings.Contains(output, "~/.obs-agent-connector/copilot-vscode") {
		t.Fatalf("remove plan did not describe managed Copilot scope: %s", output)
	}
	if !bytes.Equal(configBefore, readCopilotAppTestFile(t, configFile)) || !bytes.Equal(settingsBefore, readCopilotAppTestFile(t, settings)) {
		t.Fatal("dry-run removal mutated runtime settings")
	}
	captureStdout(t, func() {
		if err := remove([]string{"copilot-vscode", "--purge-config", "--yes"}); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := os.Stat(filepath.Join(home, ".obs-agent-connector", "copilot-vscode")); !os.IsNotExist(err) {
		t.Fatalf("remove left managed Copilot files: %v", err)
	}
	for path, expected := range kept {
		if !bytes.Equal(readCopilotAppTestFile(t, path), expected) {
			t.Fatalf("purge modified data outside managed Copilot scope: %s", path)
		}
	}
	if !bytes.Contains(readCopilotAppTestFile(t, userHooks), []byte("printf user-hook")) || bytes.Contains(readCopilotAppTestFile(t, userHooks), []byte("hook copilot")) {
		t.Fatal("remove failed to distinguish managed and unrelated Hooks")
	}
	values = readJSONFile(t, settings)
	if values["chat.agentHost.otel.outfile"] != customOutput || values["editor.fontSize"] != float64(19) || values["github.copilot.chat.otel.enabled"] != true || values["chat.agentHost.otel.enabled"] != false {
		t.Fatalf("remove failed to preserve edits or restore owned settings: %#v", values)
	}
	if _, exists := values["chat.agentHost.otel.captureContent"]; exists {
		t.Fatal("remove left a connector-created managed capture setting")
	}
	if _, err := os.Stat(executable); err != nil {
		t.Fatal("remove deleted the shared connector executable")
	}
}

func copilotAppTestEnvironment(t *testing.T) (home, settings, executable string) {
	t.Helper()
	home = t.TempDir()
	for name, value := range map[string]string{
		"HOME": home, "USERPROFILE": home, "APPDATA": filepath.Join(home, "AppData", "Roaming"), "XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"COPILOT_HOME": filepath.Join(home, "custom-copilot-home"), "COPILOT_BINARY": filepath.Join(home, "missing-copilot"), "COPILOT_VSCODE_APP": filepath.Join(home, "missing-code.app"),
		"OBS_AGENT_CONNECTOR_CONFIG": filepath.Join(home, ".obs-agent-connector", "config.json"), "PATH": filepath.Join(home, "empty-path"),
		"NODE_EXTRA_CA_CERTS": "",
	} {
		t.Setenv(name, value)
	}
	name := "obs-agent-connector"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	executable = filepath.Join(home, "runtime space's", name)
	writeCopilotAppTestFile(t, executable, []byte("synthetic connector executable; never executed\n"))
	previous := currentExecutable
	previousStart := startCopilotReceiver
	previousInstall := installCopilotAdapter
	startCopilotReceiver = func(configFile, binary string) error {
		actual, actualErr := os.Stat(configFile)
		expectedPath := filepath.Join(home, ".obs-agent-connector", "receiver", "config.json")
		expected, expectedErr := os.Stat(expectedPath)
		samePath := configFile == expectedPath || (actualErr == nil && expectedErr == nil && os.SameFile(actual, expected))
		if !samePath || binary != executable {
			t.Fatalf("receiver startup escaped the isolated installation: %s %s", configFile, binary)
		}
		return nil
	}
	currentExecutable = func() (string, error) { return executable, nil }
	t.Cleanup(func() {
		currentExecutable = previous
		startCopilotReceiver = previousStart
		installCopilotAdapter = previousInstall
	})
	base := filepath.Join(home, ".config")
	switch runtime.GOOS {
	case "darwin":
		base = filepath.Join(home, "Library", "Application Support")
	case "windows":
		base = filepath.Join(home, "AppData", "Roaming")
	}
	settings = filepath.Join(base, "Code", "User", "settings.json")
	cliTarget := filepath.Join(home, "selected-cli")
	harnessTarget := filepath.Join(home, "selected-harness")
	for _, target := range []string{cliTarget, harnessTarget} {
		writeCopilotAppTestFile(t, target, []byte("synthetic native target; never executed\n"))
		if err := os.Chmod(target, 0700); err != nil {
			t.Fatal(err)
		}
	}
	installCopilotAdapter = func(options telemetryinstall.CopilotOptions) (telemetryinstall.CopilotResult, error) {
		if options.Target == "copilot-cli" {
			options.CLICommand = cliTarget
		} else {
			options.HarnessCommand = harnessTarget
		}
		options.VSCodeSettingsFiles = []string{settings}
		return telemetryinstall.InstallCopilot(options)
	}
	return home, settings, executable
}

func writeCopilotAppTestFile(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeCopilotAppTestJSON(t *testing.T, path string, value map[string]any) {
	t.Helper()
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeCopilotAppTestFile(t, path, append(body, '\n'))
}

func readCopilotAppTestFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestCopilotFullUninstallDoesNotRecreateSharedConfig(t *testing.T) {
	home, settings, executable := copilotAppTestEnvironment(t)
	isolateUninstall(t, home, executable)
	original := []byte(`{"editor.fontSize":19}`)
	writeCopilotAppTestFile(t, settings, original)
	captureStdout(t, func() {
		if err := installBuiltinAdapter(agent.Get("copilot-vscode"), installInput{Endpoint: "https://collector.invalid", XToken: "synthetic-uninstall"}, false); err != nil {
			t.Fatal(err)
		}
		if err := uninstallConnector([]string{"--yes"}); err != nil {
			t.Fatal(err)
		}
	})
	for _, path := range []string{executable, filepath.Join(home, ".obs-agent-connector", "receiver", "config.json"), filepath.Join(home, ".obs-agent-connector", "copilot-vscode")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("full uninstall retained or recreated %s: %v", path, err)
		}
	}
	if !bytes.Equal(readCopilotAppTestFile(t, settings), original) {
		t.Fatal("full uninstall did not restore the owned Harness settings")
	}
}

func TestUninstallCopilotCleanupFailureKeepsCLIForRetry(t *testing.T) {
	home, settings, executable := copilotAppTestEnvironment(t)
	isolateUninstall(t, home, executable)
	writeCopilotAppTestFile(t, settings, []byte(`{"editor.fontSize":19}`))
	captureStdout(t, func() {
		if err := installBuiltinAdapter(agent.Get("copilot-vscode"), installInput{Endpoint: "https://collector.invalid", XToken: "synthetic-uninstall"}, false); err != nil {
			t.Fatal(err)
		}
	})
	shim := filepath.Join(home, ".obs-agent-connector", "copilot-vscode", "copilot-runtime")
	if runtime.GOOS == "windows" {
		shim += ".exe"
	}
	if err := os.Remove(shim); err != nil {
		t.Fatal(err)
	}
	writeCopilotAppTestFile(t, filepath.Join(shim, "locked-file"), []byte("fixture simulates an unavailable shim"))
	var uninstallErr error
	captureStdout(t, func() { uninstallErr = uninstallConnector([]string{"--yes"}) })
	if uninstallErr == nil || !strings.Contains(uninstallErr.Error(), "remove built-in copilot") {
		t.Fatal("cleanup failure did not preserve retry boundary")
	}
	if _, err := os.Stat(executable); err != nil {
		t.Fatal("connector binary was deleted before Copilot cleanup completed")
	}
	if _, err := os.Stat(filepath.Join(home, ".obs-agent-connector", "copilot-vscode", "registration.json")); err != nil {
		t.Fatal("removal lost ownership receipt needed for retry")
	}
}
