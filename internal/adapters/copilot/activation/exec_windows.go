//go:build windows

package activation

import (
	"fmt"
	"os"
	"os/exec"
)

func executeTarget(path string, args, env []string) int {
	cmd := exec.Command(path, args...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return exit.ExitCode()
		}
		fmt.Fprintln(os.Stderr, "could not start the configured Copilot executable")
		return 1
	}
	return 0
}

func openTarget(path string) (*os.File, error) { return os.Open(path) }
