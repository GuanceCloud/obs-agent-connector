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
	if cfg.StateDir == defaultDir {
		return purgeStateFiles(defaultDir, "")
	}
	result := purgeStateFiles(cfg.StateDir, "")
	// A configured root may overlap a branch of the dedicated layout.
	// Keep that branch but still clean the independent default state.
	skip := ""
	if rel, err := filepath.Rel(defaultDir, filepath.Dir(cfg.StateDir)); err == nil && filepath.IsLocal(rel) {
		if rel == "." {
			return result
		}
		skip, _, _ = strings.Cut(rel, string(filepath.Separator))
	}
	return errors.Join(result, purgeStateFiles(defaultDir, skip))
}

func purgeStateFiles(root, skip string) error {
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
	for dir, suffix := range map[string]string{"journal": ".jsonl", "queue": ".json", "metrics": ".pb", "locks": ".lock"} {
		if strings.EqualFold(dir, skip) {
			continue
		}
		err = errors.Join(err, purgeStateDirectory(filepath.Join(root, dir), func(name string) bool {
			if suffix == ".lock" {
				return hexFileName(name, suffix, 2)
			}
			return isStateTemp(name) || isStateFile(name, suffix)
		}))
	}
	if !strings.EqualFold(skip, "uploads") {
		err = errors.Join(err, purgeUploads(filepath.Join(root, "uploads")))
	}
	return errors.Join(err, pruneStateDir(root))
}

func isUploadFile(name string) bool {
	switch strings.TrimSuffix(name, ".tmp") {
	case "claim.json", "traces.json", "metrics.json", "completed.json":
		return true
	}
	return false
}

// state.Manager writes predictable temporary names. Check those as well as
// the claim and completed signals before letting it access the turn.
func checkUploadDir(dir string) error {
	entries, err := readStateDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if isUploadFile(entry.Name()) && !entry.Type().IsRegular() {
			return errFile
		}
	}
	return nil
}

func purgeUploads(dir string) error {
	entries, err := readStateDir(dir)
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		if len(entry.Name()) == 64 && isHex(entry.Name()) && (entry.IsDir() || entry.Type()&os.ModeSymlink != 0) {
			result = errors.Join(result, purgeStateDirectory(filepath.Join(dir, entry.Name()), isUploadFile))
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
	if err := checkStateDir(path); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

func pruneStateDir(dir string) error {
	entries, err := readStateDir(dir)
	if err != nil || len(entries) != 0 {
		return err
	}
	return removeFile(dir)
}
