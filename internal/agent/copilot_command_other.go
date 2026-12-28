//go:build !windows

package agent

import (
	"context"
	"os/exec"
)

func copilotVersionOutput(ctx context.Context, command string) ([]byte, error) {
	return exec.CommandContext(ctx, command, "--version").Output()
}
