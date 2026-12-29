//go:build !darwin && !linux && !windows

package devin

func processInfo(int) process { return process{} }

// Image identity alone cannot distinguish a client from a shared daemon.
func acpPipes(int, int) bool { return false }
