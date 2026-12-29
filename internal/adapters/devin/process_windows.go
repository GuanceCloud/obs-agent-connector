package devin

import (
	"syscall"

	"golang.org/x/sys/windows"
)

const readFlags = 0

func detachedAttributes() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP}
}
