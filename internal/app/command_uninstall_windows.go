package app

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func removeInstallDirFromWindowsUserPath(installDir string) error {
	if err := removeInstallDirFromWindowsRegistry("Environment", installDir); err != nil {
		return err
	}
	if updated, changed := removePathEntry(os.Getenv("PATH"), installDir, ";"); changed {
		_ = os.Setenv("PATH", updated)
	}
	return nil
}

func removeInstallDirFromWindowsRegistry(keyPath, installDir string) error {
	reader, err := registry.OpenKey(registry.CURRENT_USER, keyPath, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open Windows user PATH for reading: %w", err)
	}
	defer reader.Close()
	userPath, valueType, err := reader.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read Windows user PATH: %w", err)
	}
	updated, changed := removePathEntry(userPath, installDir, ";")
	if !changed {
		return nil
	}

	writer, err := registry.OpenKey(registry.CURRENT_USER, keyPath, registry.SET_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open Windows user PATH for writing: %w", err)
	}
	defer writer.Close()
	if valueType == registry.EXPAND_SZ {
		err = writer.SetExpandStringValue("Path", updated)
	} else {
		err = writer.SetStringValue("Path", updated)
	}
	if err != nil {
		return fmt.Errorf("write Windows user PATH: %w", err)
	}
	return nil
}

func scheduleWindowsSelfDelete(executablePath string) error {
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return fmt.Errorf("resolve Windows system directory for uninstall: %w", err)
	}
	const targetVar = "OBS_AGENT_CONNECTOR_UNINSTALL_TARGET"
	const pingVar = "OBS_AGENT_CONNECTOR_UNINSTALL_PING"
	const cleanup = ` /d /v:off /s /c ""%` + pingVar + `%" 127.0.0.1 -n 2 > nul & del /f /q "%` + targetVar + `%""`
	cmd := exec.Command(filepath.Join(systemDir, "cmd.exe"))
	// cmd.exe uses its own /c quoting. Expand the file path once, inside quotes.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       `"` + cmd.Path + `"` + cleanup,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}
	cmd.Env = append(cmd.Environ(), targetVar+"="+executablePath, pingVar+"="+filepath.Join(systemDir, "ping.exe"))
	return cmd.Start()
}
