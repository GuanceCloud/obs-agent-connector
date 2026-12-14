//go:build unix

package antigravity

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const readFlags = unix.O_NONBLOCK

func detachedAttributes() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

func tryExclusive(file *os.File) error {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return errBusy
	}
	return err
}
