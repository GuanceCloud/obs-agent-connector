package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCopilotVSCodeWindowsBatchVersionProbe(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "editor's path with spaces")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	command := filepath.Join(dir, "code.cmd")
	if err := os.WriteFile(command, []byte("@echo off\r\necho 1.150.0\r\nexit /b 0\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if !copilotCommandVersionAtLeast(command, MinimumCopilotVSCodeVersion) {
		t.Fatal("VS Code batch launcher was not probed through the Windows shell")
	}
	if err := os.WriteFile(command, []byte("@echo off\r\necho 1.150.0\r\nexit /b 7\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if copilotCommandVersionAtLeast(command, MinimumCopilotVSCodeVersion) {
		t.Fatal("an unsuccessful version probe qualified as a supported editor")
	}
}
