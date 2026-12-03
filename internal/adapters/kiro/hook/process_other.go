//go:build !unix && !windows

package hook

import "syscall"

func workerProcessAttributes() *syscall.SysProcAttr {
	return nil
}
