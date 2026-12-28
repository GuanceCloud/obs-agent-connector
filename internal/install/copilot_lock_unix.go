//go:build !windows

package install

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// Serialize the two Copilot setup paths around shared TLS provisioning. This
// lock is management metadata, never a telemetry queue or background worker.
func lockCopilotManagement(configFile string) (func(), error) {
	path := configFile + ".copilot-management.lock"
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New("Copilot setup lock must be a regular file")
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.New("another Copilot setup operation is running; retry the operation")
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}
