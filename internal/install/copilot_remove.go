package install

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/collector"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/receiver"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func copilotStateDirectory(home string, config map[string]any) string {
	path := firstJSONObjectString(config, "stateDir", "state_dir")
	if strings.HasPrefix(path, "~/") {
		path = filepath.Join(home, path[2:])
	}
	if path == "" {
		path = filepath.Join(agentfiles.Directory(home, "copilot"), "state")
	}
	return path
}

func stopCopilot(home string) (func(), error) {
	registration, err := readCopilotRegistration(home)
	if err != nil {
		return nil, err
	}
	if registration.Version == 2 {
		return func() {}, nil
	}
	path := firstInstallPath(registration.ConfigFile, agentfiles.ConfigPath(home, "copilot"))
	config, _, err := readJSONObjectIfExists(path)
	if err != nil {
		return nil, err
	}
	stateDir := copilotStateDirectory(home, config)
	releaseReceiver, err := receiver.Stop(stateDir)
	if err != nil {
		return nil, err
	}
	releaseCollector, err := collector.Stop(stateDir)
	if err != nil {
		releaseReceiver()
		return nil, err
	}
	return func() { releaseCollector(); releaseReceiver() }, nil
}

// ReconcileCopilotSettings updates only settings still owned by the connector.
// An edited or deleted user setting is left alone. Agent Host must be restarted
// for all of its native exporter options to take effect.
func ReconcileCopilotSettings(home string, reconcile ...func(string, string) error) error {
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	registration, err := readCopilotRegistration(home)
	if err != nil || registration.Version == 0 {
		return err
	}
	if registration.Version == 2 {
		return reconcileCopilotShared(home, registration, reconcile...)
	}
	config, _, err := readJSONObjectIfExists(registration.ConfigFile)
	if err != nil {
		return err
	}
	var files []string
	if !copilotReceiverEnabled(config) {
		files, err = copilotNativeFiles(home, config)
		if err != nil {
			return err
		}
	}
	values := copilotSettingsValues(config, files)
	writes := map[string][]byte{}
	var profileWrites []copilotManagedProfile
	if !copilotReceiverEnabled(config) {
		for index, entry := range registration.Profiles {
			body, readErr := os.ReadFile(entry.Path)
			if os.IsNotExist(readErr) {
				continue
			}
			if readErr != nil {
				return readErr
			}
			if len(entry.Block) == 0 || !bytes.Contains(body, entry.Block) {
				continue // An edited or deleted block belongs to the user.
			}
			entries, prepareErr := prepareCopilotEnvironmentProfiles(home, runtime.GOOS, copilotFileEnvironment(config, files), []string{entry.Path}, []copilotManagedProfile{entry})
			if prepareErr != nil {
				return prepareErr
			}
			registration.Profiles[index] = entries[0]
			profileWrites = append(profileWrites, entries[0])
		}
	}
	if registration.CLISettings != nil {
		entry := registration.CLISettings
		body, readErr := os.ReadFile(entry.Path)
		if readErr != nil && !os.IsNotExist(readErr) {
			return readErr
		}
		if readErr == nil {
			_, root, _, _, parseErr := copilotJSONC(body)
			if parseErr != nil {
				return parseErr
			}
			_, telemetry, _, _, parseErr := copilotJSONC(root["telemetry"])
			if parseErr != nil {
				return parseErr
			}
			if managed, ok := entry.Keys["captureContent"]; ok && copilotOwnsSetting(telemetry["captureContent"], managed) {
				capture := strings.ToLower(firstJSONObjectString(config, "captureContent", "capture_content")) != "none"
				nextEntry, next, prepareErr := prepareCopilotCLISettings(entry.Path, body, true, entry, capture)
				if prepareErr != nil {
					return prepareErr
				}
				registration.CLISettings = &nextEntry
				writes[entry.Path] = next
			}
		}
	}
	for index, entry := range registration.Settings {
		body, err := os.ReadFile(entry.Path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		_, current, _, _, err := copilotJSONC(body)
		if err != nil {
			return fmt.Errorf("parse VS Code settings %s: %w", entry.Path, err)
		}
		baseline, remove, err := restoreCopilotSettings(body, entry)
		if err != nil {
			return err
		}
		replacements := map[string]*json.RawMessage{}
		for key, value := range values {
			managed, ok := entry.Keys[key]
			if !ok || !copilotOwnsSetting(current[key], managed) {
				continue
			}
			newValue := value
			replacements[key] = &newValue
			managed.Before = current[key]
			managed.Installed = value
			entry.Keys[key] = managed
		}
		next, err := patchCopilotJSONC(body, replacements)
		if err != nil {
			return err
		}
		entry.Original = baseline
		entry.OriginalExists = !remove
		entry.Installed = next
		registration.Settings[index] = entry
		writes[entry.Path] = next
	}
	if err := writeJSONAtomic(copilotRegistrationPath(home), registration); err != nil {
		return err
	}
	for path, body := range writes {
		if err := writeCopilotSettingsBytes(path, body); err != nil {
			return err
		}
	}
	for _, entry := range profileWrites {
		if err := writeCopilotBytes(entry.Path, entry.Installed, os.FileMode(entry.Mode)); err != nil {
			return err
		}
	}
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
	for _, updated := range profileWrites {
		for index := range registration.Profiles {
			if registration.Profiles[index].Path == updated.Path {
				registration.Profiles[index].BeforeBlock = nil
			}
		}
	}
	return writeJSONAtomic(copilotRegistrationPath(home), registration)
}

func removeCopilotLegacy(home string, options RemoveOptions) (RemoveResult, error) {
	registration, err := readCopilotRegistration(home)
	result := RemoveResult{Adapter: "copilot", HookFile: registration.HooksFile, ConfigFile: registration.ConfigFile}
	if err != nil {
		return result, err
	}
	if result.ConfigFile == "" {
		result.ConfigFile = agentfiles.ConfigPath(home, "copilot")
	}
	if err := removeCopilotProfiles(registration.Profiles); err != nil {
		return result, err
	}
	if entry := registration.CLISettings; entry != nil {
		body, readErr := os.ReadFile(entry.Path)
		if readErr != nil && !os.IsNotExist(readErr) {
			return result, readErr
		}
		if readErr == nil {
			next, remove, restoreErr := restoreCopilotCLISettings(body, *entry)
			if restoreErr != nil {
				return result, fmt.Errorf("restore Copilot CLI settings %s: %w", entry.Path, restoreErr)
			}
			if remove {
				restoreErr = os.Remove(entry.Path)
			} else if !bytes.Equal(body, next) {
				restoreErr = writeCopilotSettingsBytes(entry.Path, next)
			}
			if restoreErr != nil {
				return result, restoreErr
			}
		}
	}
	hooksFiles := registration.HooksFiles
	if len(hooksFiles) == 0 && registration.HooksFile != "" {
		hooksFiles = []string{registration.HooksFile}
	}
	for _, path := range hooksFiles {
		changed := false
		value, exists, err := readJSONObjectIfExists(path)
		if err != nil {
			return result, err
		}
		if exists {
			if err := validateCopilotHooks(value); err != nil {
				return result, fmt.Errorf("parse Copilot Hooks %s: %w", path, err)
			}
			hooks := objectValue(value["hooks"])
			for _, event := range copilotHookEvents {
				entries, _ := hooks[event].([]any)
				next := removeCopilotHookHandlers(entries, event, []string{registration.ConfigFile}, registration.Executable, registration.PreviousExecutable)
				if len(next) != len(entries) {
					changed = true
					if len(next) == 0 {
						delete(hooks, event)
					} else {
						hooks[event] = next
					}
				}
			}
			if len(hooks) == 0 {
				delete(value, "hooks")
			} else {
				value["hooks"] = hooks
			}
			if changed {
				result.HookRemoved = true
				if len(value) == 1 && value["version"] == float64(1) {
					err = os.Remove(path)
				} else {
					err = writeJSONAtomic(path, value)
				}
				if err != nil {
					return result, err
				}
			}
		}
	}
	for _, entry := range registration.Settings {
		body, err := os.ReadFile(entry.Path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return result, err
		}
		next, remove, err := restoreCopilotSettings(body, entry)
		if err != nil {
			return result, fmt.Errorf("restore VS Code settings %s: %w", entry.Path, err)
		}
		if remove {
			err = os.Remove(entry.Path)
		} else if !bytes.Equal(body, next) {
			err = writeCopilotSettingsBytes(entry.Path, next)
		}
		if err != nil {
			return result, err
		}
	}
	managed := agentfiles.Directory(home, "copilot")
	for _, name := range []string{"activate.sh", "activate.ps1", "start-receiver.sh", "start-receiver.ps1", "registration.json"} {
		if err := os.Remove(filepath.Join(managed, name)); err != nil && !os.IsNotExist(err) {
			return result, err
		}
	}
	if options.PurgeConfig {
		if err := os.Remove(result.ConfigFile); err != nil && !os.IsNotExist(err) {
			return result, err
		}
		result.ConfigRemoved = true
	}
	if options.PurgeState {
		for _, path := range []string{filepath.Join(managed, "state"), filepath.Join(managed, "native")} {
			if err := os.RemoveAll(path); err != nil {
				return result, err
			}
		}
		result.StatePurged = true
	}
	return result, nil
}

func removeCopilot(home string, options RemoveOptions) (RemoveResult, error) {
	registration, err := readCopilotRegistration(home)
	if err != nil {
		return RemoveResult{}, err
	}
	if registration.Version == 2 {
		return removeCopilotShared(home, registration, options)
	}
	return removeCopilotLegacy(home, options)
}
