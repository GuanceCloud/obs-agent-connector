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
func ReconcileCopilotSettings(home, target string, reconcile ...func(string, string) error) error {
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	registration, err := readCopilotRegistration(home, target)
	if err != nil || registration.Version == 0 {
		return err
	}
	unlock, err := lockCopilotManagement(registration.SharedReceiverConfig)
	if err != nil {
		return err
	}
	defer unlock()
	if err := copilotRegistrationStillCurrent(home, registration); err != nil {
		return err
	}
	return reconcileCopilotShared(home, registration, reconcile...)
}

func removeCopilotSettings(home string, registration copilotRegistration, options RemoveOptions) (RemoveResult, error) {
	result := RemoveResult{Adapter: registration.Target, ConfigFile: registration.ConfigFile}
	if result.ConfigFile == "" {
		result.ConfigFile = agentfiles.ConfigPath(home, registration.Target)
	}
	if err := removeCopilotProfiles(registration.Profiles); err != nil {
		return result, err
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
	managed := agentfiles.Directory(home, registration.Target)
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

func removeCopilot(home, target string, options RemoveOptions) (RemoveResult, error) {
	registration, err := readCopilotRegistration(home, target)
	if err != nil {
		return RemoveResult{}, err
	}
	if registration.Version == 0 {
		return RemoveResult{Adapter: target, ConfigFile: agentfiles.ConfigPath(home, target)}, nil
	}
	return removeCopilotShared(home, registration, options)
}
