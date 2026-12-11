package install

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

// ReconcileCopilotSettings refreshes only connector-owned native activation.
// Existing customer preferences remain unchanged.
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
	return reconcileCopilotShared(home, registration, reconcile...)
}

func removeCopilotSettings(home string, registration copilotRegistration, options RemoveOptions) (RemoveResult, error) {
	result := RemoveResult{Adapter: "copilot", ConfigFile: registration.ConfigFile}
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
	for _, name := range []string{"registration.json"} {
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
	return result, nil
}

func removeCopilot(home string, options RemoveOptions) (RemoveResult, error) {
	registration, err := readCopilotRegistration(home)
	if err != nil {
		return RemoveResult{}, err
	}
	if registration.Version == 0 {
		return RemoveResult{Adapter: "copilot", ConfigFile: agentfiles.ConfigPath(home, "copilot")}, nil
	}
	return removeCopilotShared(home, registration, options)
}
