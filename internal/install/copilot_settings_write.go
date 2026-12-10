package install

import (
	"fmt"
	"os"
	"path/filepath"
)

// Product settings can be symlinked into a user's dotfiles. Follow an existing
// link without replacing it, and retain the target's permissions.
func writeCopilotSettingsBytes(path string, body []byte) error {
	mode := os.FileMode(0o600)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return err
			}
			path = resolved
			info, err = os.Stat(path)
			if err != nil {
				return err
			}
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("Copilot settings must be a regular file: %s", path)
		}
		mode = info.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return err
	}
	return writeCopilotBytes(path, body, mode)
}
