//go:build !darwin && !linux && !windows

package hook

func installedAppVersion() string { return "" }
