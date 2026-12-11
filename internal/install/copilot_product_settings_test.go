package install

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCopilotCLISettingsSymlinkAndPermissionsSurviveInstallRemove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require extra Windows privileges")
	}
	options := sharedCopilotTestOptions(t)
	options.CLIProfileFiles = []string{}
	path := filepath.Join(options.CopilotHome, "settings.json")
	target := filepath.Join(options.Home, "dotfiles", "copilot.json")
	original := []byte("{\n // symlinked preferences\n \"user\":true\n}\n")
	writeCopilotTestFile(t, target, original)
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallCopilot(options); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("installation replaced the user's settings symlink")
	}
	info, err = os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatal("installation changed target permissions")
	}
	if _, err := RemoveAdapter("copilot", options.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readCopilotTestFile(t, target), original) {
		t.Fatal("removal did not restore the settings target")
	}
	info, err = os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("removal replaced the user's settings symlink")
	}
}

func TestCopilotInvalidCLISettingsFailsBeforeRegistration(t *testing.T) {
	options := sharedCopilotTestOptions(t)
	path := filepath.Join(options.CopilotHome, "settings.json")
	invalid := []byte(`{"telemetry": []}`)
	writeCopilotTestFile(t, path, invalid)
	if _, err := InstallCopilot(options); err == nil {
		t.Fatal("invalid CLI telemetry object accepted")
	}
	if !bytes.Equal(readCopilotTestFile(t, path), invalid) {
		t.Fatal("failed install changed personal settings")
	}
	if _, err := os.Stat(copilotRegistrationPath(options.Home)); !os.IsNotExist(err) {
		t.Fatal("invalid CLI configuration was registered")
	}
}
