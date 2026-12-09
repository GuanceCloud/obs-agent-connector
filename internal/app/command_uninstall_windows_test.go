package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/claude/desktop"
	"golang.org/x/sys/windows/registry"
)

func TestUninstallWindowsRegistryPath(t *testing.T) {
	keyPath := fmt.Sprintf(`Software\obs-agent-connector-uninstall-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	key, existed, err := registry.CreateKey(registry.CURRENT_USER, keyPath, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	if existed {
		_ = key.Close()
		t.Fatal("expected a fresh temporary registry key")
	}
	t.Cleanup(func() {
		_ = key.Close()
		if err := registry.DeleteKey(registry.CURRENT_USER, keyPath); err != nil {
			t.Errorf("delete temporary registry key: %v", err)
		}
	})

	const installDir = `C:\Program Files\OBS Connector`
	if err := removeInstallDirFromWindowsRegistry(keyPath+`\missing`, installDir); err != nil {
		t.Fatalf("absent key should require no PATH change: %v", err)
	}
	if err := removeInstallDirFromWindowsRegistry(keyPath, installDir); err != nil {
		t.Fatalf("absent value should require no PATH change: %v", err)
	}
	if _, _, err := key.GetStringValue("Path"); !errors.Is(err, registry.ErrNotExist) {
		t.Fatalf("cleanup created a PATH value: %v", err)
	}

	for _, tc := range []struct {
		name, value, want string
		valueType         uint32
		set               func(string, string) error
	}{
		{"string", `C:\Windows; c:\program files\OBS connector ;  C:\Other  `, `C:\Windows;  C:\Other  `, registry.SZ, key.SetStringValue},
		{"expandable string", `%SystemRoot%\System32;` + installDir + `;;%USERPROFILE%\bin`, `%SystemRoot%\System32;;%USERPROFILE%\bin`, registry.EXPAND_SZ, key.SetExpandStringValue},
		{"directory absent", `%SystemRoot%\System32;  C:\Other  `, `%SystemRoot%\System32;  C:\Other  `, registry.EXPAND_SZ, key.SetExpandStringValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.set("Path", tc.value); err != nil {
				t.Fatal(err)
			}
			if err := removeInstallDirFromWindowsRegistry(keyPath, installDir); err != nil {
				t.Fatal(err)
			}
			got, valueType, err := key.GetStringValue("Path")
			if err != nil || got != tc.want || valueType != tc.valueType {
				t.Fatalf("PATH = %q (type %d, error %v), want %q (type %d)", got, valueType, err, tc.want, tc.valueType)
			}
		})
	}
	if err := key.SetDWordValue("Path", 42); err != nil {
		t.Fatal(err)
	}
	if err := removeInstallDirFromWindowsRegistry(keyPath, installDir); !errors.Is(err, registry.ErrUnexpectedType) {
		t.Fatalf("expected a registry type error, got %v", err)
	}
	if value, kind, err := key.GetIntegerValue("Path"); err != nil || value != 42 || kind != registry.DWORD {
		t.Fatalf("cleanup changed the unexpected registry value: %d (type %d, error %v)", value, kind, err)
	}
}

func TestUninstallRejectsWindowsMachineRuntimePathAliases(t *testing.T) {
	runtimePath := filepath.Join(t.TempDir(), desktop.ManagedRuntime+".exe")
	writeClaudeDesktopFixture(t, runtimePath, "machine runtime")
	for _, tc := range []struct{ name, path string }{
		{"case alias", filepath.Join(filepath.Dir(runtimePath), strings.ToUpper(filepath.Base(runtimePath)))},
		{"extended path", `\\?\` + runtimePath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := os.Stat(tc.path); err != nil {
				t.Skipf("the temporary filesystem does not accept this alias: %v", err)
			}
			isolateUninstall(t, t.TempDir(), tc.path)
			currentGOOS = "windows"
			managedDesktopPaths = func() (desktop.MachinePaths, error) {
				return desktop.MachinePaths{RuntimePath: runtimePath}, nil
			}
			// Dry-run also keeps the real user PATH out of the test if the guard fails.
			err := Run([]string{"uninstall", "--dry-run"})
			if err == nil || !strings.Contains(err.Error(), "run obs-agent-connector uninstall from the regular connector CLI") {
				t.Fatalf("expected rejection of the machine runtime alias, got %v", err)
			}
		})
	}
}

func TestUninstallWindowsSelfDeleteHandlesPunctuation(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("OBS_UNINSTALL_TEST_PERCENT", "wrong percent expansion")
	t.Setenv("OBS_UNINSTALL_TEST_BANG", "wrong delayed expansion")
	dir := filepath.Join(t.TempDir(), "space & %OBS_UNINSTALL_TEST_PERCENT% !OBS_UNINSTALL_TEST_BANG!")
	target := filepath.Join(dir, "obs-agent-connector.exe")
	sibling := filepath.Join(dir, "sibling.exe")
	writeClaudeDesktopFixture(t, target, "connector")
	writeClaudeDesktopFixture(t, sibling, "sibling")

	if err := scheduleWindowsSelfDelete(target); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := os.Stat(target)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the scheduled deletion did not remove the connector")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if body, err := os.ReadFile(sibling); err != nil || string(body) != "sibling" {
		t.Fatalf("scheduled deletion changed the sibling file: %v", err)
	}
}
