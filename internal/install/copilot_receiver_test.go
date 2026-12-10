package install

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestCopilotFileInstallUsesShellEnvironmentAndStableUpdate(t *testing.T) {
	options := copilotTestOptions(t)
	profile := filepath.Join(options.Home, ".bashrc")
	options.CLIProfileFiles = []string{profile}
	writeCopilotTestFile(t, profile, []byte("alias copilot='user-copilot'\n"))
	writeCopilotTestFile(t, options.VSCodeSettingsFiles[0], []byte("{\n // retained\n \"github.copilot.chat.otel.enabled\":true,\n \"editor.fontSize\":14\n}\n"))
	calls := 0
	options.StartReceiver = func(string, string) error { calls++; return nil }
	first, err := installCopilotLegacy(options)
	if err != nil {
		t.Fatal(err)
	}
	if !first.FileExporter || first.ReceiverStartFile != "" || first.ReceiverStarted || calls != 0 {
		t.Fatal("file installation started a receiver")
	}
	configBefore := readCopilotTestFile(t, first.ConfigFile)
	config, _, err := readJSONObjectIfExists(first.ConfigFile)
	if err != nil || copilotReceiverEnabled(config) {
		t.Fatal("file installation enabled receiver", err)
	}
	if _, err := os.Stat(filepath.Join(options.Home, ".obs-agent-connector", "copilot", "tls")); !os.IsNotExist(err) {
		t.Fatal("file installation created TLS assets")
	}
	_, values, _, _, err := copilotJSONC(readCopilotTestFile(t, options.VSCodeSettingsFiles[0]))
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"chat.agentHost.otel.exporterType": `"file"`, "github.copilot.chat.otel.enabled": `true`, "chat.agentHost.otel.captureContent": `true`} {
		if string(values[key]) != want {
			t.Fatalf("%s = %s, want %s", key, values[key], want)
		}
	}
	var outfile string
	if json.Unmarshal(values["chat.agentHost.otel.outfile"], &outfile) != nil || outfile != filepath.Join(options.Home, ".obs-agent-connector", "copilot", "native", "copilot.jsonl") {
		t.Fatal("Harness and CLI do not share the native exporter path")
	}
	installedProfile := readCopilotTestFile(t, profile)
	if !bytes.Contains(installedProfile, []byte("export COPILOT_OTEL_EXPORTER_TYPE='file'")) || !bytes.Contains(installedProfile, []byte("export COPILOT_OTEL_FILE_EXPORTER_PATH=")) || bytes.Contains(installedProfile, []byte("hook copilot launch")) || bytes.Contains(installedProfile, []byte("export OTEL_")) || !bytes.HasPrefix(installedProfile, []byte("alias copilot='user-copilot'")) {
		t.Fatal("profile does not preserve the command or scope variables")
	}
	cliSettings := readCopilotTestFile(t, first.CLISettingsFile)
	if !bytes.Contains(cliSettings, []byte(`"captureContent": true`)) {
		t.Fatal("CLI content capture is missing")
	}
	settingsBefore := readCopilotTestFile(t, options.VSCodeSettingsFiles[0])
	userEdit := append(append([]byte(nil), installedProfile...), []byte("\nexport LATER=keep\n")...)
	writeCopilotTestFile(t, profile, userEdit)
	options.NoConfig = true
	if _, err = installCopilotLegacy(options); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(configBefore, readCopilotTestFile(t, first.ConfigFile)) || !bytes.Equal(settingsBefore, readCopilotTestFile(t, options.VSCodeSettingsFiles[0])) || !bytes.Equal(cliSettings, readCopilotTestFile(t, first.CLISettingsFile)) || !bytes.Equal(userEdit, readCopilotTestFile(t, profile)) {
		t.Fatal("no-config changed runtime, product or shell settings")
	}
}

func TestCopilotNoConfigKeepsLegacyFileMode(t *testing.T) {
	options := copilotTestOptions(t)
	configFile := filepath.Join(options.Home, ".obs-agent-connector", "copilot", "gtrace.json")
	legacy := []byte(`{"enabled":true,"endpoint":"https://example.invalid","nativeFiles":["/synthetic/cli.jsonl","/synthetic/vscode.jsonl"]}`)
	// Use real temporary native paths; no write escapes the test HOME.
	var config map[string]any
	if err := json.Unmarshal(legacy, &config); err != nil {
		t.Fatal(err)
	}
	config["nativeFiles"] = []string{filepath.Join(options.Home, "legacy", "cli.jsonl"), filepath.Join(options.Home, "legacy", "vscode.jsonl")}
	if err := writeJSONAtomic(configFile, config); err != nil {
		t.Fatal(err)
	}
	before := readCopilotTestFile(t, configFile)
	options.NoConfig = true
	result, err := installCopilotLegacy(options)
	if err != nil {
		t.Fatal(err)
	}
	if result.ReceiverStartFile != "" || !bytes.Equal(before, readCopilotTestFile(t, configFile)) {
		t.Fatal("no-config migrated legacy FILE mode")
	}
}

func TestCopilotPreservingUpdateRejectsRemoteReceiverBeforeRegistration(t *testing.T) {
	options := copilotTestOptions(t)
	configFile := filepath.Join(options.Home, ".obs-agent-connector", "copilot", "gtrace.json")
	if err := writeJSONAtomic(configFile, map[string]any{"endpoint": "https://example.invalid", "receiver": map[string]any{"enabled": true, "listen": "0.0.0.0:4318", "endpoint": "https://example.invalid:4318"}}); err != nil {
		t.Fatal(err)
	}
	options.NoConfig = true
	if _, err := installCopilotLegacy(options); err == nil {
		t.Fatal("non-loopback receiver accepted")
	}
	if _, err := os.Stat(copilotRegistrationPath(options.Home)); !os.IsNotExist(err) {
		t.Fatal("registration changed before receiver validation")
	}
}

func TestCopilotReinstallKeepsFileConfigAndCustomHooks(t *testing.T) {
	options := copilotTestOptions(t)
	options.ConfigFile = filepath.Join(options.Home, "custom", "gtrace.json")
	legacyFile := filepath.Join(options.Home, "legacy", "native.jsonl")
	writeCopilotTestFile(t, legacyFile, []byte("retained native history\n"))
	if err := writeJSONAtomic(options.ConfigFile, map[string]any{"enabled": true, "endpoint": "https://example.invalid", "nativeFiles": []string{legacyFile}}); err != nil {
		t.Fatal(err)
	}
	// A FILE installation remains intact on update, including its native output.
	options.NoConfig = true
	legacy, err := installCopilotLegacy(options)
	if err != nil {
		t.Fatal(err)
	}
	if legacy.ReceiverStartFile != "" {
		t.Fatal("update silently enabled receiver")
	}
	// An explicit install keeps file export and configures automatic CLI activation.
	options.NoConfig = false
	result, err := installCopilotLegacy(options)
	if err != nil {
		t.Fatal(err)
	}
	if !result.FileExporter || result.ReceiverStartFile != "" || string(readCopilotTestFile(t, legacyFile)) != "retained native history\n" {
		t.Fatal("explicit migration lost old native data")
	}
	hooks, err := readJSONObject(result.HooksFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range copilotHookEvents {
		entries := hooks["hooks"].(map[string]any)[event].([]any)
		if len(entries) != 1 || entries[0].(map[string]any)["bash"] != copilotHookCommand(result.Executable, event, result.ConfigFile) {
			t.Fatal("custom config hook was duplicated or lost its config path")
		}
	}
	if _, err := RemoveAdapter("copilot", options.Home, RemoveOptions{PurgeManaged: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(result.HooksFile); !os.IsNotExist(err) {
		t.Fatal("custom config managed hook remains after removal")
	}
	if string(readCopilotTestFile(t, legacyFile)) != "retained native history\n" {
		t.Fatal("removal deleted external native history")
	}
}

func copilotHTTPSFixture(t *testing.T, options CopilotOptions) (string, map[string]string) {
	t.Helper()
	managed := filepath.Join(options.Home, ".obs-agent-connector", "copilot")
	paths := map[string]string{"caFile": filepath.Join(managed, "tls", "ca.pem"), "certFile": filepath.Join(managed, "tls", "server.pem"), "keyFile": filepath.Join(managed, "tls", "server-key.pem")}
	writes, err := newCopilotCertificates(paths, filepath.Join(managed, "tls", "ca-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range writes {
		writeCopilotTestFile(t, path, body)
	}
	r := map[string]any{"enabled": true, "listen": "127.0.0.1:43199", "endpoint": "https://127.0.0.1:43199", "token": "synthetic-local-token-32-characters"}
	for key, path := range paths {
		r[key] = path
	}
	configFile := filepath.Join(managed, "gtrace.json")
	if err := writeJSONAtomic(configFile, map[string]any{"enabled": true, "endpoint": "https://example.invalid", "receiver": r}); err != nil {
		t.Fatal(err)
	}
	return configFile, paths
}

func TestCopilotHTTPSUpdatePreservesAssetsAndReinstallMigrates(t *testing.T) {
	options := copilotTestOptions(t)
	configFile, paths := copilotHTTPSFixture(t, options)
	before := readCopilotTestFile(t, configFile)
	assets := map[string][]byte{}
	for _, path := range paths {
		assets[path] = readCopilotTestFile(t, path)
	}
	options.NoConfig = true
	if _, err := installCopilotLegacy(options); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, readCopilotTestFile(t, configFile)) {
		t.Fatal("update changed HTTPS config")
	}
	for path, body := range assets {
		if !bytes.Equal(body, readCopilotTestFile(t, path)) {
			t.Fatal("update rotated certificate")
		}
	}
	options.NoConfig = false
	if _, err := installCopilotLegacy(options); err != nil {
		t.Fatal(err)
	}
	config, _, err := readJSONObjectIfExists(configFile)
	if err != nil {
		t.Fatal(err)
	}
	r := objectValue(config["receiver"])
	if copilotReceiverEnabled(config) || r["endpoint"] != "https://127.0.0.1:43199" || r["listen"] != "127.0.0.1:43199" {
		t.Fatal("reinstall did not select FILE while retaining legacy receiver values")
	}
}

func TestCopilotNoConfigDoesNotRepairMissingCertificate(t *testing.T) {
	options := copilotTestOptions(t)
	configFile, paths := copilotHTTPSFixture(t, options)
	configBefore := readCopilotTestFile(t, configFile)
	caFile := paths["caFile"]
	if err := os.Remove(caFile); err != nil {
		t.Fatal(err)
	}
	options.NoConfig = true
	if _, err := installCopilotLegacy(options); err == nil {
		t.Fatal("update silently repaired TLS assets")
	}
	if _, err := os.Stat(caFile); !os.IsNotExist(err) || !bytes.Equal(configBefore, readCopilotTestFile(t, configFile)) {
		t.Fatal("failed no-config update modified receiver configuration or certificates")
	}
}

func TestCopilotStartsLegacyReceiverOnPreservingUpdate(t *testing.T) {
	options := copilotTestOptions(t)
	configFile := filepath.Join(options.Home, ".obs-agent-connector", "copilot", "gtrace.json")
	if err := writeJSONAtomic(configFile, map[string]any{"enabled": true, "endpoint": "https://example.invalid", "receiver": map[string]any{"enabled": true, "listen": "127.0.0.1:43199", "endpoint": "http://127.0.0.1:43199", "token": "synthetic-local-token-32-characters"}}); err != nil {
		t.Fatal(err)
	}
	options.NoConfig = true
	calls := 0
	options.StartReceiver = func(path, executable string) error {
		calls++
		config, _, err := readJSONObjectIfExists(path)
		if err != nil || !copilotReceiverEnabled(config) || executable != options.DestinationExecutable {
			t.Fatal("receiver start ran before committed install")
		}
		if _, err := os.Stat(filepath.Join(copilotStateDirectory(options.Home, config), "receiver.stopped")); !os.IsNotExist(err) {
			t.Fatal("start attempted while receiver was stopped")
		}
		return nil
	}
	first, err := installCopilotLegacy(options)
	if err != nil || !first.ReceiverStarted || calls != 1 {
		t.Fatalf("first start: %#v %v %d", first, err, calls)
	}
	before := readCopilotTestFile(t, first.ConfigFile)
	options.NoConfig = true
	updated, err := installCopilotLegacy(options)
	if err != nil || !updated.ReceiverStarted || calls != 2 || !bytes.Equal(before, readCopilotTestFile(t, first.ConfigFile)) {
		t.Fatalf("update start: %#v %v %d", updated, err, calls)
	}
	options.NoConfig = false
	disabled := false
	options.Enabled = &disabled
	result, err := installCopilotLegacy(options)
	if err != nil || result.ReceiverStarted || calls != 2 {
		t.Fatalf("disabled start: %#v %v %d", result, err, calls)
	}
}
