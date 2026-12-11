package install

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/antigravity"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

var antigravityHookEvents = []string{"PreInvocation", "PostInvocation", "PreToolUse", "PostToolUse", "Stop"}

func InstallAntigravity(options CodexOptions) error {
	home := options.Home
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	executable := options.SourceExecutable
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			return err
		}
	}
	executable, err := filepath.Abs(executable)
	if err != nil {
		return err
	}
	entry, err := antigravityHookEntry(executable, runtime.GOOS)
	if err != nil {
		return err
	}

	configPath := agentfiles.ConfigPath(home, "antigravity")
	var config map[string]any
	if !options.NoConfig {
		current, exists, err := readJSONObjectIfExists(configPath)
		if err != nil {
			return errors.New("Antigravity GTrace configuration is unreadable or invalid")
		}
		if shouldConfigureGTrace(exists, options) {
			config, err = mergeCodexGTraceConfig(current, options, exists)
			if err != nil {
				return err
			}
		}
	}

	hooksPath := antigravity.HooksPath(home)
	hooks, err := antigravity.ReadHookSettings(hooksPath)
	if err != nil {
		return fmt.Errorf("read Antigravity hooks: %w", err)
	}
	hooks[antigravity.ManagedHookName] = entry
	if err := writeAntigravityHooks(hooksPath, hooks); err != nil {
		return fmt.Errorf("register Antigravity hooks: %w", err)
	}
	if config != nil {
		return writeJSONAtomic(configPath, config)
	}
	return nil
}

type antigravityHandler struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

func antigravityHookEntry(executable, goos string) (json.RawMessage, error) {
	if strings.ContainsAny(executable, "\r\n\x00") {
		return nil, errors.New("invalid Antigravity hook executable path")
	}
	quotedExecutable := quotePOSIXShell(executable)
	if goos == "windows" {
		if strings.ContainsAny(executable, `"%!`) {
			return nil, errors.New("Antigravity hook executable paths on Windows cannot contain quotes or cmd expansion characters (% or !)")
		}
		quotedExecutable = quoteHookCommand(executable)
	}
	entry := make(map[string]any, len(antigravityHookEvents))
	for _, event := range antigravityHookEvents {
		handler := antigravityHandler{Type: "command", Command: quotedExecutable + " hook antigravity " + event, Timeout: 5}
		switch event {
		case "PreToolUse", "PostToolUse":
			entry[event] = []any{map[string]any{"matcher": "*", "hooks": []antigravityHandler{handler}}}
		default:
			entry[event] = []antigravityHandler{handler}
		}
	}
	return json.Marshal(entry)
}

func writeAntigravityHooks(path string, hooks map[string]json.RawMessage) error {
	body, err := marshalJSON(hooks)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".obs-hooks-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(body)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func removeAntigravity(home string, options RemoveOptions) (RemoveResult, error) {
	result := RemoveResult{
		Adapter: "antigravity", HookFile: antigravity.HooksPath(home),
		ConfigFile: agentfiles.ConfigPath(home, "antigravity"),
	}
	hooks, err := antigravity.ReadHookSettings(result.HookFile)
	if err != nil {
		return result, err
	}
	dir := filepath.Dir(result.ConfigFile)
	var stateErr error
	if options.PurgeState || options.PurgeManaged {
		stateErr = purgeAntigravityState(home, dir)
		result.StatePurged = stateErr == nil
		if stateErr != nil && options.PurgeConfig {
			// Explicit remove needs the installed registration to retry.
			return result, stateErr
		}
	}
	if _, found := hooks[antigravity.ManagedHookName]; found {
		delete(hooks, antigravity.ManagedHookName)
		if err := writeAntigravityHooks(result.HookFile, hooks); err != nil {
			return result, errors.Join(stateErr, err)
		}
		result.HookRemoved = true
	}
	if stateErr != nil {
		return result, stateErr
	}
	if options.PurgeConfig || options.PurgeManaged {
		if err := removeFileIfExists(result.ConfigFile); err != nil {
			return result, err
		}
		result.ConfigRemoved = true
	}
	if options.PurgeManaged {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return result, err
		}
		if len(entries) == 0 {
			if err := removeFileIfExists(dir); err != nil {
				return result, err
			}
		}
		result.ManagedFilesRemoved = true
	}
	return result, nil
}

func purgeAntigravityState(home, dir string) error {
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return fmt.Errorf("purge Antigravity state: %s is not a directory", dir)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect Antigravity managed directory: %w", err)
	}
	stateErr := antigravity.PurgeState(antigravity.ConfigOptions{Home: home})
	if stateErr != nil {
		stateErr = fmt.Errorf("purge Antigravity state: %w", stateErr)
	}
	if err := removeFileIfExists(agentfiles.HookLogPath(home, "antigravity")); err != nil {
		return errors.Join(stateErr, fmt.Errorf("remove Antigravity hook log: %w", err))
	}
	return stateErr
}
