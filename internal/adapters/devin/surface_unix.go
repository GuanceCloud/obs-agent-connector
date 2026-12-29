//go:build !windows

package devin

import "os"

func currentSurface() (string, bool) {
	return detectSurface(os.Getppid(), processInfo, acpPipes)
}
