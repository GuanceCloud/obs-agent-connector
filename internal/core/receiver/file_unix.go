//go:build !windows

package receiver

import (
	"os"
	"syscall"
)

func replaceFile(from, to string) error { return os.Rename(from, to) }

func lockRuntime(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
