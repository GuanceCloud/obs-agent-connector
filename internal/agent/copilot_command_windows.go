package agent

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func copilotVersionOutput(ctx context.Context, command string) ([]byte, error) {
	ext := filepath.Ext(command)
	if !strings.EqualFold(ext, ".cmd") && !strings.EqualFold(ext, ".bat") {
		return exec.CommandContext(ctx, command, "--version").Output()
	}
	// VS Code's PATH entry is normally code.cmd. CreateProcess cannot execute
	// batch files directly. Probe only the fixed --version argument, using a
	// literal PowerShell path so spaces, apostrophes and shell syntax stay data.
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	powershell := filepath.Join(dir, "WindowsPowerShell", "v1.0", "powershell.exe")
	script := "& '" + strings.ReplaceAll(command, "'", "''") + "' --version; exit $LASTEXITCODE"
	return exec.CommandContext(ctx, powershell, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script).Output()
}
