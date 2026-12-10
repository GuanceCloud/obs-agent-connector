//go:build !windows

package receiver

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func acquireLock(dir string) (*os.File, error) { return acquireNamedLock(dir, "receiver.lock") }

func acquireNamedLock(dir, name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errors.New("Copilot receiver is already running")
		}
		return nil, err
	}
	return f, nil
}
