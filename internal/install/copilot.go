package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

type CopilotOptions struct {
	Target string
	CodexOptions
	VSCodeSettingsFiles      []string
	GOOS                     string
	CLIProfileFiles          []string
	CLICommand               string
	VSCodeCommand            string
	HarnessCommand           string
	SharedReceiverConfigFile string
	StartSharedReceiver      func(configFile, executable string) error
}

type CopilotResult struct {
	Target              string
	Executable          string
	ConfigFile          string
	CLIActivationFile   string
	ReceiverStarted     bool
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
	Path                 string                         `json:"path"`
	Original             []byte                         `json:"original,omitempty"`
	OriginalExists       bool                           `json:"originalExists"`
	Installed            []byte                         `json:"installed"`
	Keys                 map[string]copilotSettingValue `json:"keys"`
	TitleStrategyHandled bool                           `json:"titleStrategyHandled,omitempty"`
}

type copilotRegistration struct {
	Target               string                   `json:"target"`
	Version              int                      `json:"version"`
	ConfigFile           string                   `json:"configFile"`
	Executable           string                   `json:"executable"`
	Settings             []copilotManagedSettings `json:"settings,omitempty"`
	Profiles             []copilotManagedProfile  `json:"profiles,omitempty"`
	SharedReceiverConfig string                   `json:"sharedReceiverConfig,omitempty"`
	ActivationVersion    int                      `json:"activationVersion,omitempty"`
	ActivationFile       string                   `json:"activationFile,omitempty"`
	RuntimeShimFile      string                   `json:"runtimeShimFile,omitempty"`
	CLICommand           string                   `json:"cliCommand,omitempty"`
	HarnessCommand       string                   `json:"harnessCommand,omitempty"`
}

func copilotRegistrationPath(home, target string) string {
	return filepath.Join(agentfiles.Directory(home, target), "registration.json")
}

func readCopilotRegistration(home, target string) (copilotRegistration, error) {
	var value copilotRegistration
	if !copilottarget.Valid(target) {
		return value, errors.New("a Copilot CLI or VS Code target is required")
	}
	body, err := os.ReadFile(copilotRegistrationPath(home, target))
	if os.IsNotExist(err) {
		return value, nil
	}
	if err != nil {
		return value, err
	}
	if err := json.Unmarshal(body, &value); err != nil {
		return value, fmt.Errorf("parse Copilot registration: %w", err)
	}
	if value.Version != 2 {
		return value, fmt.Errorf("unsupported Copilot registration version %d", value.Version)
	}
	if value.Target != target {
		return value, errors.New("Copilot registration belongs to a different target")
	}
	return value, nil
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
		if goos == "windows" && filepath.IsAbs(os.Getenv("APPDATA")) {
			base = os.Getenv("APPDATA")
		} else if goos != "windows" && goos != "darwin" && filepath.IsAbs(os.Getenv("XDG_CONFIG_HOME")) {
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
