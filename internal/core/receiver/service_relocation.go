package receiver

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Only a fully unregistered paused owner can adopt another executable path.
// checkOwner has already verified its connector identity, config and platform.
func (s Service) pausedOwnerCanRelocate(p servicePaths, owner serviceDefinition) (bool, error) {
	if !owner.Paused {
		return false, nil
	}
	if _, err := os.Lstat(p.definition); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return false, err
		}
		return false, nil
	}
	absent, err := s.registrationAbsent(p)
	if err != nil {
		return false, fmt.Errorf("verify paused receiver registration before changing executable: %w", err)
	}
	return absent, nil
}

// Absence must be positively reported. An unavailable manager or access error
// must not be treated as permission to take over an existing user service.
func (s Service) registrationAbsent(p servicePaths) (bool, error) {
	var out []byte
	var err error
	switch p.platform {
	case "darwin":
		out, err = s.run("launchctl", "print", "gui/"+s.uid()+"/"+p.id)
		if err == nil {
			return false, nil
		}
		message := strings.ToLower(strings.TrimSpace(string(out)))
		if message == "not-found" || strings.Contains(message, "could not find service") || strings.Contains(message, "could not find specified service") {
			return true, nil
		}
		return false, err
	case "linux":
		out, err = s.run("systemctl", "--user", "show", p.id, "--property=LoadState", "--value")
		if strings.TrimSpace(string(out)) == "not-found" {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(string(out)) != "" {
			return false, nil
		}
	case "windows":
		// ErrorCategory is stable across Windows display languages, unlike
		// schtasks' localized missing-task and access-denied error messages.
		script := "$ErrorActionPreference = 'Stop'; $null = Get-Command Get-ScheduledTask -ErrorAction Stop; try { $null = Get-ScheduledTask -TaskName '" + p.id + "'; Write-Output 'registered' } catch { if ($_.CategoryInfo.Category -eq 'ObjectNotFound') { Write-Output 'not-found'; exit 0 }; throw }"
		out, err = s.run("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
		if err != nil {
			return false, err
		}
		switch strings.TrimSpace(string(out)) {
		case "not-found":
			return true, nil
		case "registered":
			return false, nil
		}
	}
	return false, errors.New("receiver registration probe returned no recognized state")
}
