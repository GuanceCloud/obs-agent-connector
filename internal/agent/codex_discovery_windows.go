package agent

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// The official ChatGPT installer registers the OpenAI.Codex MSIX package.
func windowsCodexPackageRoots() []string {
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil
	}
	powershell := filepath.Join(systemDir, "WindowsPowerShell", "v1.0", "powershell.exe")
	const script = `
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
Get-AppxPackage -Name 'OpenAI.Codex' -ErrorAction Stop |
    ForEach-Object { [Console]::WriteLine($_.InstallLocation) }
`
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, powershell, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil {
		return nil
	}
	return strings.Split(string(output), "\n")
}
