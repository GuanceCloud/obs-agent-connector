package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/receiver"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

var copilotHookEvents = []string{"userPromptSubmitted", "agentStop", "errorOccurred", "sessionEnd"}

type CopilotOptions struct {
	CodexOptions
	CopilotHome         string
	VSCodeSettingsFiles []string
	GOOS                string
	CLIProfileFiles     []string
	CLICommand          string
	HarnessCommand      string
	// StartReceiver is retained only for legacy development migration fixtures.
	StartReceiver            func(configFile, executable string) error
	SharedReceiverConfigFile string
	StartSharedReceiver      func(configFile, executable string) error
}

type CopilotResult struct {
	Executable          string
	HooksFile           string
	HooksFiles          []string
	ConfigFile          string
	CLIActivationFile   string
	CLISettingsFile     string
	ReceiverStartFile   string
	ReceiverStarted     bool
	FileExporter        bool
	CLIProfileFiles     []string
	CLICommand          string
	HarnessCommand      string
	VSCodeSettingsFiles []string
	Configured          bool
}

type copilotSettingValue struct {
	Previous  json.RawMessage `json:"previous,omitempty"`
	Installed json.RawMessage `json:"installed"`
	Before    json.RawMessage `json:"before,omitempty"`
}

type copilotManagedSettings struct {
	Path           string                         `json:"path"`
	Original       []byte                         `json:"original,omitempty"`
	OriginalExists bool                           `json:"originalExists"`
	Installed      []byte                         `json:"installed"`
	Keys           map[string]copilotSettingValue `json:"keys"`
}

type copilotRegistration struct {
	Version              int                      `json:"version"`
	HooksFile            string                   `json:"hooksFile"`
	HooksFiles           []string                 `json:"hooksFiles"`
	ConfigFile           string                   `json:"configFile"`
	Executable           string                   `json:"executable"`
	PreviousExecutable   string                   `json:"previousExecutable,omitempty"`
	Settings             []copilotManagedSettings `json:"settings,omitempty"`
	Profiles             []copilotManagedProfile  `json:"profiles,omitempty"`
	CLISettings          *copilotManagedSettings  `json:"cliSettings,omitempty"`
	SharedReceiverConfig string                   `json:"sharedReceiverConfig,omitempty"`
	EnvironmentFiles     []string                 `json:"environmentFiles,omitempty"`
	ActivationVersion    int                      `json:"activationVersion,omitempty"`
	ActivationFile       string                   `json:"activationFile,omitempty"`
	RuntimeShimFile      string                   `json:"runtimeShimFile,omitempty"`
	CLICommand           string                   `json:"cliCommand,omitempty"`
	HarnessCommand       string                   `json:"harnessCommand,omitempty"`
}

func copilotRegistrationPath(home string) string {
	return filepath.Join(agentfiles.Directory(home, "copilot"), "registration.json")
}

// installCopilotLegacy preserves the retired development installer for migration
// fixtures. Public installation uses shared ingress in copilot_shared.go.
func installCopilotLegacy(options CopilotOptions) (CopilotResult, error) {
	home := options.Home
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return CopilotResult{}, err
		}
	}
	goos := options.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	managed := agentfiles.Directory(home, "copilot")
	previous, err := readCopilotRegistration(home)
	if err != nil {
		return CopilotResult{}, err
	}
	configFile := options.ConfigFile
	if configFile == "" {
		configFile = firstInstallPath(previous.ConfigFile, agentfiles.ConfigPath(home, "copilot"))
	}
	config, exists, err := readJSONObjectIfExists(configFile)
	if err != nil {
		return CopilotResult{}, fmt.Errorf("parse Copilot GTrace config: %w", err)
	}
	nextConfig := config
	if !options.NoConfig {
		nextConfig, err = mergeCodexGTraceConfig(config, options.CodexOptions, exists)
		if err != nil {
			return CopilotResult{}, err
		}
		// An explicit installation selects native file export. Updates retain
		// the previous receiver/file choice through --no-config.
		r := objectValue(nextConfig["receiver"])
		r["enabled"] = false
		nextConfig["receiver"] = r
	}
	tlsWrites, err := prepareCopilotReceiver(home, nextConfig, !options.NoConfig)
	if err != nil {
		return CopilotResult{}, err
	}
	var files []string
	if !copilotReceiverEnabled(nextConfig) {
		files, err = copilotNativeFiles(home, nextConfig)
		if err != nil {
			return CopilotResult{}, err
		}
		if !options.NoConfig {
			nextConfig["nativeFiles"] = files
		}
	}
	copilotHome := options.CopilotHome
	if copilotHome == "" {
		copilotHome = strings.TrimSpace(os.Getenv("COPILOT_HOME"))
	}
	if copilotHome == "" {
		copilotHome = filepath.Join(home, ".copilot")
	}
	hooksFile := firstInstallPath(options.HooksFile, firstInstallPath(previous.HooksFile, filepath.Join(copilotHome, "hooks", "obs-agent-connector.json")))
	hooksFiles := []string{hooksFile}
	// VS Code launched from the desktop may not inherit the CLI's custom
	// COPILOT_HOME. Register the same wake-up Hook at its default home too.
	for _, path := range append(previous.HooksFiles, filepath.Join(home, ".copilot", "hooks", "obs-agent-connector.json")) {
		duplicate := false
		for _, existing := range hooksFiles {
			duplicate = duplicate || filepath.Clean(existing) == filepath.Clean(path)
		}
		if !duplicate {
			hooksFiles = append(hooksFiles, path)
		}
	}
	hookDocuments := map[string]map[string]any{}
	for _, path := range hooksFiles {
		hooks, readErr := readJSONObject(path)
		if readErr != nil {
			return CopilotResult{}, fmt.Errorf("parse Copilot Hooks %s: %w", path, readErr)
		}
		if version, ok := hooks["version"]; ok && version != float64(1) && version != 1 {
			return CopilotResult{}, fmt.Errorf("unsupported Copilot Hooks version in %s", path)
		}
		if err := validateCopilotHooks(hooks); err != nil {
			return CopilotResult{}, fmt.Errorf("parse Copilot Hooks %s: %w", path, err)
		}
		hookDocuments[path] = hooks
	}
	settingsFiles := options.VSCodeSettingsFiles
	if settingsFiles == nil {
		for _, item := range previous.Settings {
			settingsFiles = append(settingsFiles, item.Path)
		}
		if settingsFiles == nil {
			settingsFiles = CopilotVSCodeSettingsFiles(home, goos)
		}
	}
	registration := copilotRegistration{Version: 1, HooksFile: hooksFile, HooksFiles: hooksFiles, ConfigFile: configFile}
	profilesChanged := false
	if options.NoConfig {
		registration.Profiles = previous.Profiles
	}
	if !copilotReceiverEnabled(nextConfig) {
		if !options.NoConfig {
			registration.Profiles, err = prepareCopilotEnvironmentProfiles(home, goos, copilotFileEnvironment(nextConfig, files), options.CLIProfileFiles, previous.Profiles)
			if err != nil {
				return CopilotResult{}, err
			}
			profilesChanged = true
		}
	}
	if copilotReceiverEnabled(nextConfig) && !options.NoConfig {
		plannedExecutable := options.DestinationExecutable
		if plannedExecutable == "" {
			plannedExecutable, err = RuntimePath(home)
		}
		if err == nil {
			plannedExecutable, err = filepath.Abs(plannedExecutable)
		}
		if err != nil {
			return CopilotResult{}, err
		}
		registration.Profiles, err = prepareCopilotProfiles(home, goos, plannedExecutable, configFile, options.CLIProfileFiles, previous.Profiles)
		if err != nil {
			return CopilotResult{}, err
		}
		profilesChanged = true
	}
	// Validate every settings document before registering anything. JSONC files
	// are patched by range rather than reformatted as JSON.
	settingsWrites := map[string][]byte{}
	if options.NoConfig {
		registration.Settings = previous.Settings
		registration.CLISettings = previous.CLISettings
	} else {
		cliSettingsFile := filepath.Join(copilotHome, "settings.json")
		if previous.CLISettings != nil {
			cliSettingsFile = previous.CLISettings.Path
		}
		body, readErr := os.ReadFile(cliSettingsFile)
		if readErr != nil && !os.IsNotExist(readErr) {
			return CopilotResult{}, readErr
		}
		capture := strings.ToLower(firstJSONObjectString(nextConfig, "captureContent", "capture_content")) != "none"
		entry, next, prepareErr := prepareCopilotCLISettings(cliSettingsFile, body, readErr == nil, previous.CLISettings, capture)
		if prepareErr != nil {
			return CopilotResult{}, fmt.Errorf("parse Copilot CLI settings %s: %w", cliSettingsFile, prepareErr)
		}
		registration.CLISettings = &entry
		settingsWrites[cliSettingsFile] = next
		for _, path := range settingsFiles {
			body, readErr := os.ReadFile(path)
			if readErr != nil && !os.IsNotExist(readErr) {
				return CopilotResult{}, readErr
			}
			entry, next, prepareErr := prepareCopilotSettings(path, body, readErr == nil, previous, copilotSettingsValues(nextConfig, files))
			if prepareErr != nil {
				return CopilotResult{}, fmt.Errorf("parse VS Code settings %s: %w", path, prepareErr)
			}
			registration.Settings = append(registration.Settings, entry)
			settingsWrites[path] = next
		}
	}
	if options.StartReceiver != nil && previous.Version != 0 {
		release, err := stopCopilot(home)
		if err != nil {
			return CopilotResult{}, fmt.Errorf("stop Copilot before updating its runtime: %w", err)
		}
		// Close lock handles before replacing or removing files on Windows.
		release()
	}
	executable, err := InstallRuntime(home, options.SourceExecutable, options.DestinationExecutable)
	if err != nil {
		return CopilotResult{}, err
	}
	registration.Executable = executable
	registration.PreviousExecutable = previous.Executable
	for _, path := range files {
		if err := prepareCopilotNativeFile(managed, path); err != nil {
			return CopilotResult{}, err
		}
	}
	if err := os.MkdirAll(managed, 0o700); err != nil {
		return CopilotResult{}, err
	}
	for path, body := range tlsWrites {
		if err := writeCopilotBytes(path, body, 0o600); err != nil {
			return CopilotResult{}, err
		}
	}
	if err := writeCopilotActivation(managed, executable, configFile); err != nil {
		return CopilotResult{}, err
	}
	if copilotReceiverEnabled(nextConfig) {
		if err := writeCopilotReceiverStart(managed, executable, configFile); err != nil {
			return CopilotResult{}, err
		}
	}
	// Save the restoration receipt before modifying external product settings.
	// Repeating install/remove remains safe after an interrupted operation.
	if err := writeJSONAtomic(copilotRegistrationPath(home), registration); err != nil {
		return CopilotResult{}, err
	}
	for _, path := range hooksFiles {
		if err := writeCopilotHooks(path, hookDocuments[path], executable, previous.Executable, configFile, previous.ConfigFile); err != nil {
			return CopilotResult{}, err
		}
	}
	for path, body := range settingsWrites {
		if err := writeCopilotSettingsBytes(path, body); err != nil {
			return CopilotResult{}, err
		}
	}
	for _, entry := range registration.Profiles {
		if profilesChanged {
			if err := writeCopilotBytes(entry.Path, entry.Installed, os.FileMode(entry.Mode)); err != nil {
				return CopilotResult{}, err
			}
		}
	}
	result := CopilotResult{Executable: executable, HooksFile: hooksFile, HooksFiles: hooksFiles, ConfigFile: configFile, VSCodeSettingsFiles: settingsFiles, FileExporter: !copilotReceiverEnabled(nextConfig)}
	if registration.CLISettings != nil {
		result.CLISettingsFile = registration.CLISettings.Path
	}
	for _, entry := range registration.Profiles {
		result.CLIProfileFiles = append(result.CLIProfileFiles, entry.Path)
	}
	result.CLIActivationFile = filepath.Join(managed, "activate.sh")
	if goos == "windows" {
		result.CLIActivationFile = filepath.Join(managed, "activate.ps1")
	}
	if copilotReceiverEnabled(nextConfig) {
		result.ReceiverStartFile = filepath.Join(managed, "start-receiver.sh")
		if goos == "windows" {
			result.ReceiverStartFile = filepath.Join(managed, "start-receiver.ps1")
		}
	}
	if !options.NoConfig {
		if err := writeJSONAtomic(configFile, nextConfig); err != nil {
			return result, err
		}
		result.Configured = true
		for index := range registration.Settings {
			for key, value := range registration.Settings[index].Keys {
				value.Before = nil
				registration.Settings[index].Keys[key] = value
			}
		}
		if registration.CLISettings != nil {
			for key, value := range registration.CLISettings.Keys {
				value.Before = nil
				registration.CLISettings.Keys[key] = value
			}
		}
	}
	registration.PreviousExecutable = ""
	if profilesChanged {
		for index := range registration.Profiles {
			registration.Profiles[index].BeforeBlock = nil
		}
	}
	if err := writeJSONAtomic(copilotRegistrationPath(home), registration); err != nil {
		return result, err
	}
	for _, name := range []string{"stopped"} {
		if err := os.Remove(filepath.Join(copilotStateDirectory(home, nextConfig), name)); err != nil && !os.IsNotExist(err) {
			return result, err
		}
	}
	if err := receiver.AllowStart(copilotStateDirectory(home, nextConfig)); err != nil {
		return result, err
	}
	enabled, hasEnabled := nextConfig["enabled"].(bool)
	if options.StartReceiver != nil && copilotReceiverEnabled(nextConfig) && (!hasEnabled || enabled) {
		if err := options.StartReceiver(configFile, executable); err != nil {
			return result, fmt.Errorf("start the local Copilot receiver: %w", err)
		}
		result.ReceiverStarted = true
	}
	if !options.NoConfig && result.FileExporter {
		for _, name := range []string{"start-receiver.sh", "start-receiver.ps1"} {
			if err := os.Remove(filepath.Join(managed, name)); err != nil && !os.IsNotExist(err) {
				return result, err
			}
		}
	}
	return result, nil
}

func readCopilotRegistration(home string) (copilotRegistration, error) {
	var value copilotRegistration
	body, err := os.ReadFile(copilotRegistrationPath(home))
	if os.IsNotExist(err) {
		return value, nil
	}
	if err != nil {
		return value, err
	}
	if err := json.Unmarshal(body, &value); err != nil {
		return value, fmt.Errorf("parse Copilot registration: %w", err)
	}
	if value.Version != 1 && value.Version != 2 {
		return value, fmt.Errorf("unsupported Copilot registration version %d", value.Version)
	}
	return value, nil
}

func copilotNativeFiles(home string, config map[string]any) ([]string, error) {
	var files []string
	switch values := config["nativeFiles"].(type) {
	case nil:
		files = []string{filepath.Join(agentfiles.Directory(home, "copilot"), "native", "copilot.jsonl")}
	case []string:
		files = append(files, values...)
	case []any:
		for _, value := range values {
			path, ok := value.(string)
			if !ok {
				return nil, errors.New("Copilot nativeFiles must contain file paths")
			}
			files = append(files, path)
		}
	default:
		return nil, errors.New("Copilot nativeFiles must be an array of file paths")
	}
	if len(files) == 0 {
		return nil, errors.New("Copilot nativeFiles must contain at least one file path")
	}
	for index, path := range files {
		if strings.HasPrefix(path, "~/") {
			path = filepath.Join(home, path[2:])
		}
		if !filepath.IsAbs(path) {
			return nil, errors.New("Copilot nativeFiles must contain absolute file paths")
		}
		files[index] = filepath.Clean(path)
	}
	return files, nil
}

func copilotFileEnvironment(config map[string]any, files []string) map[string]string {
	values := map[string]string{
		"COPILOT_OTEL_EXPORTER_TYPE":      "file",
		"COPILOT_OTEL_FILE_EXPORTER_PATH": files[0],
	}
	if enabled, ok := config["enabled"].(bool); ok && !enabled {
		values["COPILOT_OTEL_ENABLED"] = "false"
	}
	return values
}

// CopilotVSCodeSettingsFiles returns only existing default stable/Insiders
// profiles. Portable and explicitly selected VS Code profiles can be supplied
// to InstallCopilot through VSCodeSettingsFiles.
func CopilotVSCodeSettingsFiles(home, goos string) []string {
	var base string
	switch goos {
	case "darwin":
		base = filepath.Join(home, "Library", "Application Support")
	case "windows":
		base = filepath.Join(home, "AppData", "Roaming")
	default:
		base = filepath.Join(home, ".config")
	}
	currentHome, _ := os.UserHomeDir()
	if filepath.Clean(home) == filepath.Clean(currentHome) {
		if goos == "windows" && strings.TrimSpace(os.Getenv("APPDATA")) != "" {
			base = os.Getenv("APPDATA")
		} else if goos != "windows" && goos != "darwin" && strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")) != "" {
			base = os.Getenv("XDG_CONFIG_HOME")
		}
	}
	var paths []string
	for _, name := range []string{"Code", "Code - Insiders"} {
		path := filepath.Join(base, name, "User", "settings.json")
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			paths = append(paths, path)
		}
	}
	return paths
}

func copilotSettingsValues(config map[string]any, files []string) map[string]json.RawMessage {
	enabled, ok := config["enabled"].(bool)
	if !ok {
		enabled = true
	}
	capture := strings.ToLower(firstJSONObjectString(config, "captureContent", "capture_content")) != "none"
	values := map[string]any{"chat.agentHost.otel.enabled": enabled, "chat.agentHost.otel.captureContent": capture}
	if copilotReceiverEnabled(config) {
		r := objectValue(config["receiver"])
		values["chat.agentHost.otel.exporterType"] = "otlp-http"
		values["chat.agentHost.otel.otlpEndpoint"] = r["endpoint"]
		values["chat.agentHost.otel.otlpProtocol"] = "http/json"
		values["chat.agentHost.otel.outfile"] = ""
		values["chat.agentHost.otel.dbSpanExporter.enabled"] = false
		values["chat.agentHost.otel.headers"] = map[string]string{"X-Obs-Copilot-Token": firstJSONObjectString(r, "token"), "X-Obs-Copilot-Entrypoint": "vscode"}
	} else {
		file := files[0]
		values["chat.agentHost.otel.exporterType"] = "file"
		values["chat.agentHost.otel.outfile"] = file
	}
	out := map[string]json.RawMessage{}
	for key, value := range values {
		out[key], _ = json.Marshal(value)
	}
	return out
}

func prepareCopilotSettings(path string, body []byte, exists bool, previous copilotRegistration, values map[string]json.RawMessage) (copilotManagedSettings, []byte, error) {
	baseline := body
	for _, old := range previous.Settings {
		if old.Path == path {
			var err error
			baseline, _, err = restoreCopilotSettings(body, old)
			if err != nil {
				return copilotManagedSettings{}, nil, err
			}
			exists = old.OriginalExists || len(bytes.TrimSpace(baseline)) > 0
			break
		}
	}
	_, originalValues, _, _, err := copilotJSONC(baseline)
	if err != nil {
		return copilotManagedSettings{}, nil, err
	}
	entry := copilotManagedSettings{Path: path, Original: baseline, OriginalExists: exists, Keys: map[string]copilotSettingValue{}}
	_, beforeValues, _, _, err := copilotJSONC(body)
	if err != nil {
		return copilotManagedSettings{}, nil, err
	}
	replacements := map[string]*json.RawMessage{}
	for key, value := range values {
		entry.Keys[key] = copilotSettingValue{Previous: originalValues[key], Installed: value, Before: beforeValues[key]}
		replacement := value
		replacements[key] = &replacement
	}
	next, err := patchCopilotJSONC(body, replacements)
	entry.Installed = next
	return entry, next, err
}

func restoreCopilotSettings(body []byte, entry copilotManagedSettings) ([]byte, bool, error) {
	if bytes.Equal(body, entry.Installed) {
		return entry.Original, !entry.OriginalExists, nil
	}
	_, values, _, _, err := copilotJSONC(body)
	if err != nil {
		return nil, false, err
	}
	replacements := map[string]*json.RawMessage{}
	for key, managed := range entry.Keys {
		if !copilotOwnsSetting(values[key], managed) {
			continue // a subsequent user edit belongs to the user
		}
		if len(managed.Previous) == 0 {
			replacements[key] = nil
		} else {
			value := managed.Previous
			replacements[key] = &value
		}
	}
	next, err := patchCopilotJSONC(body, replacements)
	return next, false, err
}

func copilotOwnsSetting(value json.RawMessage, managed copilotSettingValue) bool {
	return copilotJSONEqual(value, managed.Installed) || (len(managed.Before) > 0 && copilotJSONEqual(value, managed.Before))
}

func copilotJSONEqual(a, b json.RawMessage) bool {
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	leftJSON, _ := json.Marshal(left)
	rightJSON, _ := json.Marshal(right)
	return bytes.Equal(leftJSON, rightJSON)
}

func writeCopilotHooks(path string, current map[string]any, executable, previousExecutable, configFile, previousConfigFile string) error {
	if current == nil {
		current = map[string]any{}
	}
	current["version"] = 1
	hooks := objectValue(current["hooks"])
	for _, event := range copilotHookEvents {
		values, _ := hooks[event].([]any)
		values = removeCopilotHookHandlers(values, event, []string{configFile, previousConfigFile}, executable, previousExecutable)
		values = append(values, map[string]any{"type": "command", "bash": copilotHookCommand(executable, event, configFile), "powershell": copilotPowerShellHookCommand(executable, event, configFile), "timeoutSec": 5})
		hooks[event] = values
	}
	current["hooks"] = hooks
	return writeJSONAtomic(path, current)
}

func validateCopilotHooks(value map[string]any) error {
	if raw, exists := value["hooks"]; exists {
		hooks, ok := raw.(map[string]any)
		if !ok {
			return errors.New("hooks must be an object")
		}
		for _, event := range copilotHookEvents {
			if raw, exists := hooks[event]; exists {
				if _, ok := raw.([]any); !ok {
					return fmt.Errorf("%s Hooks must be an array", event)
				}
			}
		}
	}
	return nil
}

func copilotHookCommand(executable, event string, configFiles ...string) string {
	command := "'" + strings.ReplaceAll(executable, "'", "'\"'\"'") + "' hook copilot " + event
	if len(configFiles) != 0 && configFiles[0] != "" {
		command += " --config '" + strings.ReplaceAll(configFiles[0], "'", "'\"'\"'") + "'"
	}
	return command
}

func copilotPowerShellHookCommand(executable, event string, configFiles ...string) string {
	command := "& '" + strings.ReplaceAll(executable, "'", "''") + "' hook copilot " + event
	if len(configFiles) != 0 && configFiles[0] != "" {
		command += " --config '" + strings.ReplaceAll(configFiles[0], "'", "''") + "'"
	}
	return command
}

func removeCopilotHookHandlers(values []any, event string, configFiles []string, executables ...string) []any {
	next := make([]any, 0, len(values))
	for _, value := range values {
		handler, ok := value.(map[string]any)
		managed := false
		if ok {
			for _, executable := range executables {
				if executable == "" {
					continue
				}
				for _, key := range []string{"command", "bash", "powershell"} {
					command, _ := handler[key].(string)
					if command == copilotHookCommand(executable, event) || command == copilotPowerShellHookCommand(executable, event) {
						managed = true
					}
					for _, configFile := range configFiles {
						if configFile != "" && (command == copilotHookCommand(executable, event, configFile) || command == copilotPowerShellHookCommand(executable, event, configFile)) {
							managed = true
						}
					}
				}
			}
		}
		if !managed {
			next = append(next, value)
		}
	}
	return next
}

func writeCopilotActivation(dir, executable, configFile string) error {
	shQuote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	psQuote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	sh := "# Managed by obs-agent-connector for GitHub Copilot CLI.\n# Source this file in the shell used to launch a new Copilot CLI session.\n" +
		"eval \"$(" + shQuote(executable) + " hook copilot env sh --config " + shQuote(configFile) + ")\"\n"
	ps := "# Managed by obs-agent-connector for GitHub Copilot CLI.\n" +
		"$copilotTelemetryEnvironment = & " + psQuote(executable) + " hook copilot env powershell --config " + psQuote(configFile) + "\n" +
		"if ($LASTEXITCODE -eq 0) { Invoke-Expression ($copilotTelemetryEnvironment -join \"`n\") }\n" +
		"Remove-Variable copilotTelemetryEnvironment -ErrorAction SilentlyContinue\n"
	if err := writeCopilotBytes(filepath.Join(dir, "activate.sh"), []byte(sh), 0o600); err != nil {
		return err
	}
	return writeCopilotBytes(filepath.Join(dir, "activate.ps1"), []byte(ps), 0o600)
}

func writeCopilotBytes(path string, body []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".copilot-install-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer os.Remove(temporary)
	if err = file.Chmod(mode); err == nil {
		_, err = file.Write(body)
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(temporary, path)
}
