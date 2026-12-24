package install

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/devin"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func TestDevinRegistrationFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("APPDATA", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	path := devin.HooksPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	old := []byte(`{"hooks":1}`)
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	options := CodexOptions{Home: home, Endpoint: "http://127.0.0.1:1"}
	if err := InstallDevin(options); err == nil {
		t.Fatal("invalid hook settings")
	}
	if _, err := os.Stat(agentfiles.ConfigPath(home, "devin")); !os.IsNotExist(err) {
		t.Fatal("config enabled before registration")
	}
	if err := replaceDevinFile(path, []byte("{}"), []byte("updated")); err == nil {
		t.Fatal("overwrote concurrent client edit")
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, old) {
		t.Fatal("settings were changed")
	}
	if err := os.Rename(path, path+".user"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".user", path); err == nil {
		if err := InstallDevin(options); err == nil {
			t.Fatal("accepted symlink")
		}
	}
}

func TestDevinLeavesProductOverridesUntouched(t *testing.T) {
	home, other := t.TempDir(), t.TempDir()
	t.Setenv("APPDATA", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	for _, key := range []string{"DEVIN_CONFIG_HOME", "DEVIN_SESSIONS_DIR", "DEVIN_PROJECT_DIR", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(key, other)
	}
	paths := []string{"config.json", "settings.json", "hooks.json", "sessions.db"}
	for _, name := range paths {
		if err := os.WriteFile(filepath.Join(other, name), []byte("user-owned"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := InstallDevin(CodexOptions{Home: home, Endpoint: "http://127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveAdapter("devin", home, RemoveOptions{PurgeManaged: true}); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(other); err != nil || len(entries) != len(paths) {
		t.Fatal("unexpected side effects", err)
	}
	for _, name := range paths {
		b, err := os.ReadFile(filepath.Join(other, name))
		if err != nil || string(b) != "user-owned" {
			t.Fatal("modified", name)
		}
	}
}
