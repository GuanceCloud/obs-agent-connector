package install

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCopilotPersonalSettingsSymlinkAndPermissionsRemainUntouched(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require extra Windows privileges")
	}
	options := sharedCopilotTestOptions(t)
	path := filepath.Join(options.Home, ".copilot", "settings.json")
	target := filepath.Join(options.Home, "dotfiles", "copilot.json")
	original := []byte("{\n // user privacy policy\n \"telemetry\":{\"captureContent\":false},\n \"model\":\"customer-choice\"\n}\n")
	writeCopilotTestFile(t, target, original)
	if err := os.Chmod(target, 0o440); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"copilot-cli", "copilot-vscode"} {
		options.Target = name
		if _, err := InstallCopilot(options); err != nil {
			t.Fatal(err)
		}
		options.NoConfig = true
		if _, err := InstallCopilot(options); err != nil {
			t.Fatal(err)
		}
		options.NoConfig = false
		if _, err := RemoveAdapter(name, options.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }}); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(readCopilotTestFile(t, target), original) {
			t.Fatal("lifecycle changed personal preferences")
		}
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatal("lifecycle replaced the user's settings symlink")
		}
		info, err = os.Stat(target)
		if err != nil || info.Mode().Perm() != 0o440 {
			t.Fatal("lifecycle changed personal settings permissions")
		}
	}
}

func TestCopilotLifecycleDoesNotParseOrCreatePersonalSettings(t *testing.T) {
	for _, body := range []string{"", `{"telemetry": []}`, "customer-owned invalid JSON"} {
		t.Run(body, func(t *testing.T) {
			options := sharedCopilotTestOptions(t)
			path := filepath.Join(options.Home, ".copilot", "settings.json")
			if body != "" {
				writeCopilotTestFile(t, path, []byte(body))
			}
			for _, name := range []string{"copilot-cli", "copilot-vscode"} {
				options.Target = name
				if _, err := InstallCopilot(options); err != nil {
					t.Fatal(err)
				}
				if _, err := RemoveAdapter(name, options.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }}); err != nil {
					t.Fatal(err)
				}
				if body == "" {
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Fatal("lifecycle created personal settings")
					}
				} else if !bytes.Equal(readCopilotTestFile(t, path), []byte(body)) {
					t.Fatal("lifecycle changed personal settings")
				}
			}
		})
	}
}
