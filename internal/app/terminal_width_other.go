//go:build !darwin && !linux && !windows

package app

import "os"

func terminalColumns(*os.File) int {
	return 0
}
