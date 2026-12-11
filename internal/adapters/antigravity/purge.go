package antigravity

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PurgeState removes the adapter's state from the current and default
// locations. A configured location can be shared, so keep its root and
// any entries outside the state layout.
func PurgeState(options ConfigOptions) error {
	cfg, err := ResolveConfig(options)
	if err != nil {
		return fmt.Errorf("resolve Antigravity state: %w", err)
	}
	defaultDir := filepath.Join(cfg.root, "state")
	var customErr error
	if cfg.StateDir != defaultDir {
		customErr = purgeStateFiles(cfg.StateDir, false)
	}
	return errors.Join(customErr, purgeStateFiles(defaultDir, true), pruneStateDir(defaultDir))
}

func purgeStateFiles(root string, managedDefault bool) error {
	if _, err := readStateDir(root); err != nil {
		return err
	}
	lock := filepath.Join(root, "ingest.lock")
	info, err := os.Lstat(lock)
	switch {
	case errors.Is(err, os.ErrNotExist):
		err = nil
	case err == nil && info.Mode().IsRegular() && info.Size() == 0:
		err = removeFile(lock)
	}
	// CreateTemp adds a decimal suffix. The reserved default directories
	// identify these interrupted writes even when their contents are incomplete.
	ownedTemp := func(name string) bool {
		suffix, ok := strings.CutPrefix(name, stateTempPrefix)
		return managedDefault && ok && suffix != "" && strings.Trim(suffix, "0123456789") == ""
	}
	return errors.Join(err,
		purgeStateDirectory(filepath.Join(root, "journal"), func(name string) bool { return ownedTemp(name) || hexFileName(name, ".jsonl", 64) }),
		purgeStateDirectory(filepath.Join(root, "queue"), func(name string) bool { return ownedTemp(name) || isJobFile(name) }),
		purgeStateDirectory(filepath.Join(root, "metrics"), func(name string) bool { return ownedTemp(name) || hexFileName(name, ".pb", 64) }),
		purgeStateDirectory(filepath.Join(root, "locks"), func(name string) bool { return hexFileName(name, ".lock", 2) }),
		purgeUploads(filepath.Join(root, "uploads")),
	)
}

func purgeUploads(dir string) error {
	entries, err := readStateDir(dir)
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		if len(entry.Name()) == 64 && isHex(entry.Name()) && (entry.IsDir() || entry.Type()&os.ModeSymlink != 0) {
			result = errors.Join(result, purgeStateDirectory(filepath.Join(dir, entry.Name()), func(name string) bool {
				switch strings.TrimSuffix(name, ".tmp") {
				case "claim.json", "traces.json", "metrics.json", "completed.json":
					return true
				default:
					return false
				}
			}))
		}
	}
	return errors.Join(result, pruneStateDir(dir))
}

func purgeStateDirectory(dir string, owned func(string) bool) error {
	entries, err := readStateDir(dir)
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		if entry.Type().IsRegular() && owned(entry.Name()) {
			result = errors.Join(result, removeFile(filepath.Join(dir, entry.Name())))
		}
	}
	return errors.Join(result, pruneStateDir(dir))
}

func readStateDir(path string) ([]os.DirEntry, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("read Antigravity state directory %s: expected a directory", path)
	}
	return os.ReadDir(path)
}

func pruneStateDir(dir string) error {
	entries, err := readStateDir(dir)
	if err != nil || len(entries) != 0 {
		return err
	}
	return removeFile(dir)
}
