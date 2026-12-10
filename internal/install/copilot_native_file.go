package install

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func prepareCopilotNativeFile(managed, path string) error {
	nativeDir := filepath.Join(managed, "native")
	relative, err := filepath.Rel(nativeDir, path)
	owned := err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
	if owned {
		// Native content is written before redaction. Keep connector-owned
		// directories private and do not follow links into unrelated locations.
		directory := nativeDir
		parts := []string{""}
		if parent := filepath.Dir(relative); parent != "." {
			parts = append(parts, strings.Split(parent, string(filepath.Separator))...)
		}
		for _, part := range parts {
			directory = filepath.Join(directory, part)
			if info, statErr := os.Lstat(directory); statErr == nil {
				if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("Copilot native directory must not be a symlink: %s", directory)
				}
			} else if !os.IsNotExist(statErr) {
				return statErr
			}
			if err := os.MkdirAll(directory, 0o700); err != nil {
				return err
			}
			if err := os.Chmod(directory, 0o700); err != nil {
				return err
			}
		}
	} else if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	info, statErr := os.Lstat(path)
	if statErr != nil && !os.IsNotExist(statErr) {
		return statErr
	}
	if owned && statErr == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
		return fmt.Errorf("Copilot native export must be a regular file: %s", path)
	}
	flags := os.O_APPEND | os.O_WRONLY
	if os.IsNotExist(statErr) {
		flags |= os.O_CREATE | os.O_EXCL
	}
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if owned {
		opened, err := file.Stat()
		if err != nil {
			return err
		}
		if info != nil && !os.SameFile(info, opened) {
			return fmt.Errorf("Copilot native export changed while opening: %s", path)
		}
		return file.Chmod(0o600)
	}
	return nil
}
