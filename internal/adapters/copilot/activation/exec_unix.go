//go:build !windows

package activation

import (
	"fmt"
	"os"
	"syscall"
)

func executeTarget(path string, args, env []string) int {
	argv := append([]string{path}, args...)
	if err := syscall.Exec(path, argv, env); err != nil {
		fmt.Fprintln(os.Stderr, "could not start the configured Copilot executable")
		return 1
	}
	return 0
}

// Nonblocking open prevents a replaced FIFO from hanging executable checks.
func openTarget(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
