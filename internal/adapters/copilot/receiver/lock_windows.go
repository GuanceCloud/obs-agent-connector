//go:build windows

package receiver

import (
	"errors"
	"golang.org/x/sys/windows"
	"os"
	"path/filepath"
)

func acquireLock(dir string) (*os.File, error) { return acquireNamedLock(dir, "receiver.lock") }

func acquireNamedLock(dir, name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if err != nil {
		f.Close()
		return nil, errors.New("Copilot receiver is already running")
	}
	return f, nil
}
