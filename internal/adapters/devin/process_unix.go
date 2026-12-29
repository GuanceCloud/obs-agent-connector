//go:build unix

package devin

import (
	"syscall"

	"golang.org/x/sys/unix"
)

const readFlags = unix.O_NONBLOCK

func detachedAttributes() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
