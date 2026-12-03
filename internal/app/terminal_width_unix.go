//go:build darwin || linux

package app

import (
	"os"

	"golang.org/x/sys/unix"
)

func terminalColumns(file *os.File) int {
	size, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		return 0
	}
	return int(size.Col)
}
