package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/devin"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func InstallDevin(options CodexOptions) error {
	home := options.Home
	var err error
	if home == "" {
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	path := options.SourceExecutable
	if path == "" {
		path, err = os.Executable()
		if err != nil {
			return err
		}
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm()&0111 == 0 {
		return errors.New("Devin hook executable is unavailable")
	}
	executable, err := devin.HookExecutable(path, runtime.GOOS)
	if err != nil {
		return err
	}

	configPath := agentfiles.ConfigPath(home, "devin")
	if err := checkDevinDirectory(home); err != nil {
		return err
	}
	var before, after []byte
	if !options.NoConfig {
		before, err = devin.ReadSettings(configPath)
		current := map[string]any{}
		if err != nil || before != nil && (json.Unmarshal(before, &current) != nil || current == nil) {
			return errors.New("Devin GTrace configuration is unreadable or invalid")
		}
		if shouldConfigureGTrace(before != nil, options) {
			next, err := mergeCodexGTraceConfig(current, options, before != nil)
			if err != nil {
				return err
			}
			after, err = marshalJSON(next)
			if err != nil || len(after) > 256<<10 {
				return errors.New("invalid Devin GTrace configuration")
			}
		}
	}
	hooks := devin.HooksPath(home)
	original, err := devin.ReadSettings(hooks)
	if err != nil {
		return err
	}
	updated, _, err := devin.Reconcile(original, executable)
	if err != nil {
		return err
	}
	if err := replaceDevinFile(hooks, original, updated); err != nil {
		return err
	}
	if after != nil {
		if err := replaceDevinFile(configPath, before, after); err != nil {
			return errors.Join(err, replaceDevinFile(hooks, updated, original))
		}
	}
	return nil
}

func checkDevinDirectory(home string) error {
	dir := agentfiles.Directory(home, "devin")
	for _, path := range []string{filepath.Dir(dir), dir} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() {
			return errors.New("unsafe Devin managed directory")
		}
	}
	return nil
}

// Write beside the destination. Check again just before rename, since a
// running client can save unrelated settings during installation.
func replaceDevinFile(path string, old, next []byte) error {
	if bytes.Equal(old, next) {
		return nil
	}
	var tmp string
	if next != nil {
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		f, err := os.CreateTemp(dir, ".obs-devin-*")
		if err != nil {
			return err
		}
		tmp = f.Name()
		defer os.Remove(tmp)
		_, err = f.Write(next)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	current, err := devin.ReadSettings(path)
	if err != nil || !bytes.Equal(old, current) {
		return errors.New("Devin settings changed during registration, retry after closing the client")
	}
	if next == nil {
		return os.Remove(path)
	}
	return os.Rename(tmp, path)
}

func removeDevin(home string, options RemoveOptions) (RemoveResult, error) {
	result := RemoveResult{Adapter: "devin", HookFile: devin.HooksPath(home), ConfigFile: agentfiles.ConfigPath(home, "devin")}
	if err := checkDevinDirectory(home); err != nil {
		return result, err
	}
	original, err := devin.ReadSettings(result.HookFile)
	if err != nil {
		return result, err
	}
	updated, n, err := devin.Reconcile(original, "")
	if err != nil {
		return result, err
	}
	if err := replaceDevinFile(result.HookFile, original, updated); err != nil {
		return result, err
	}
	result.HookRemoved = n > 0
	if options.PurgeState || options.PurgeManaged {
		if err := os.RemoveAll(filepath.Join(filepath.Dir(result.ConfigFile), "state")); err != nil {
			return result, err
		}
		if err := removeFileIfExists(agentfiles.HookLogPath(home, "devin")); err != nil {
			return result, err
		}
		result.StatePurged = true
	}
	if options.PurgeConfig {
		if err := removeFileIfExists(result.ConfigFile); err != nil {
			return result, err
		}
		result.ConfigRemoved = true
	}
	return result, nil
}
