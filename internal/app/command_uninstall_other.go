//go:build !windows

package app

import "errors"

func removeInstallDirFromWindowsUserPath(string) error {
	return errors.New("Windows user PATH cleanup requires Windows")
}

func scheduleWindowsSelfDelete(string) error {
	return errors.New("Windows executable cleanup requires Windows")
}
