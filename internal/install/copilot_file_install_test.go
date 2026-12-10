package install

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCopilotFileReinstallMigratesOwnedLauncherAndRestoresCapture(t *testing.T) {
	options := copilotTestOptions(t)
	profile := filepath.Join(options.Home, ".bashrc")
	options.CLIProfileFiles = []string{profile}
	baseline := []byte("export KEEP=original\n")
	writeCopilotTestFile(t, profile, baseline)
	configFile := filepath.Join(options.Home, ".obs-agent-connector", "copilot", "gtrace.json")
	profiles, err := prepareCopilotProfiles(options.Home, "linux", options.SourceExecutable, configFile, []string{profile}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeCopilotTestFile(t, profile, profiles[0].Installed)
	if err := writeJSONAtomic(copilotRegistrationPath(options.Home), copilotRegistration{Version: 1, ConfigFile: configFile, Executable: options.SourceExecutable, Profiles: profiles}); err != nil {
		t.Fatal(err)
	}
	cliSettings := filepath.Join(options.CopilotHome, "settings.json")
	original := []byte("{\n // personal capture policy\n \"telemetry\": {\"captureContent\": false, \"capture\": {\"prompts\": false}},\n \"user\": true\n}\n")
	writeCopilotTestFile(t, cliSettings, original)
	result, err := installCopilotLegacy(options)
	if err != nil {
		t.Fatal(err)
	}
	profileBody := readCopilotTestFile(t, profile)
	if bytes.Contains(profileBody, []byte("hook copilot launch")) || !bytes.Contains(profileBody, []byte("COPILOT_OTEL_FILE_EXPORTER_PATH")) {
		t.Fatal("explicit reinstall retained the old launcher")
	}
	cliBody := readCopilotTestFile(t, cliSettings)
	if !bytes.Contains(cliBody, []byte(`"captureContent": true`)) || !bytes.Contains(cliBody, []byte(`"prompts": false`)) || !bytes.Contains(cliBody, []byte("personal capture policy")) {
		t.Fatal("content capture was not merged while preserving explicit fine-grained policy")
	}
	registration, err := readCopilotRegistration(options.Home)
	if err != nil || len(registration.Profiles[0].BeforeBlock) != 0 || len(registration.CLISettings.Keys["captureContent"].Before) != 0 {
		t.Fatal("successful install retained temporary ownership receipts", err)
	}
	if _, err := RemoveAdapter("copilot", options.Home, RemoveOptions{PurgeManaged: true}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readCopilotTestFile(t, profile), baseline) || !bytes.Equal(readCopilotTestFile(t, result.CLISettingsFile), original) {
		t.Fatal("removal did not restore original shell and personal capture settings")
	}
}

func TestCopilotCLISettingsSymlinkAndPermissionsSurviveInstallRemove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require extra Windows privileges")
	}
	options := copilotTestOptions(t)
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
	if _, err := installCopilotLegacy(options); err != nil {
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
	if _, err := RemoveAdapter("copilot", options.Home, RemoveOptions{PurgeManaged: true}); err != nil {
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
	options := copilotTestOptions(t)
	path := filepath.Join(options.CopilotHome, "settings.json")
	invalid := []byte(`{"telemetry": []}`)
	writeCopilotTestFile(t, path, invalid)
	if _, err := installCopilotLegacy(options); err == nil {
		t.Fatal("invalid CLI telemetry object accepted")
	}
	if !bytes.Equal(readCopilotTestFile(t, path), invalid) {
		t.Fatal("failed install changed personal settings")
	}
	if _, err := os.Stat(copilotRegistrationPath(options.Home)); !os.IsNotExist(err) {
		t.Fatal("invalid CLI configuration was registered")
	}
}

func TestCopilotManagedNativeFilesArePrivateAndDoNotFollowLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission and symlink checks")
	}
	managed := filepath.Join(t.TempDir(), ".obs-agent-connector", "copilot")
	path := filepath.Join(managed, "native", "copilot.jsonl")
	writeCopilotTestFile(t, path, []byte("keep existing data\n"))
	if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := prepareCopilotNativeFile(managed, path); err != nil {
		t.Fatal(err)
	}
	for file, mode := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
		info, err := os.Stat(file)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("native export permissions are not private: %s", file)
		}
	}
	if string(readCopilotTestFile(t, path)) != "keep existing data\n" {
		t.Fatal("native file preparation truncated existing data")
	}
	external := filepath.Join(t.TempDir(), "outside.jsonl")
	writeCopilotTestFile(t, external, []byte("outside data\n"))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, path); err != nil {
		t.Fatal(err)
	}
	if err := prepareCopilotNativeFile(managed, path); err == nil {
		t.Fatal("native export symlink accepted")
	}
	if string(readCopilotTestFile(t, external)) != "outside data\n" {
		t.Fatal("native preparation changed an external symlink target")
	}
}
