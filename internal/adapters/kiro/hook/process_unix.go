//go:build unix

package hook

import "syscall"

func workerProcessAttributes() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
