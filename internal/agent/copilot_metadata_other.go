//go:build !windows

package agent

func copilotExecutableVersion(string) (string, bool) { return "", false }
