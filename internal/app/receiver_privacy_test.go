package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

func TestReceiverRunSelectsPrivacyConfigOnlyForItsProcess(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	previous := filepath.Join(home, "previous.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", previous)
	selected := filepath.Join(home, "selected connector.json")
	if err := os.WriteFile(selected, []byte(`{"privacy":{"agents":{"copilot-cli":{"categories":{"userInput":false}}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	oldRun := runReceiverProcess
	t.Cleanup(func() { runReceiverProcess = oldRun })
	wantErr := errors.New("fixture receiver stopped")
	runReceiverProcess = func(path string) error {
		if path != filepath.Join(home, "receiver.json") || os.Getenv("OBS_AGENT_CONNECTOR_CONFIG") != selected {
			t.Fatal("receiver did not select its configured privacy source")
		}
		cli := privacy.NewCollector("copilot-cli", "full", 20000)
		vscode := privacy.NewCollector("copilot-vscode", "full", 20000)
		if cli.Policy.Allows(cli.Mode, privacy.UserInput) || !vscode.Policy.Allows(vscode.Mode, privacy.UserInput) {
			t.Fatal("receiver did not apply independent Agent policy overrides")
		}
		return wantErr
	}
	err := receiverCommand([]string{"run", "--config", filepath.Join(home, "receiver.json"), "--connector-config", selected})
	if !errors.Is(err, wantErr) {
		t.Fatalf("receiver error = %v, want %v", err, wantErr)
	}
	if os.Getenv("OBS_AGENT_CONNECTOR_CONFIG") != previous {
		t.Fatal("receiver invocation changed the caller's policy selection")
	}
}

func TestReceiverRunKeepsInheritedPrivacySelectionWithoutFlag(t *testing.T) {
	selected := filepath.Join(t.TempDir(), "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", selected)
	oldRun := runReceiverProcess
	t.Cleanup(func() { runReceiverProcess = oldRun })
	called := false
	runReceiverProcess = func(path string) error {
		called = true
		if path != "fixture.json" || os.Getenv("OBS_AGENT_CONNECTOR_CONFIG") != selected {
			t.Fatal("manual receiver invocation changed inherited policy selection")
		}
		return nil
	}
	if err := runReceiverWithConnectorConfig("fixture.json", ""); err != nil || !called {
		t.Fatalf("receiver run failed: %v", err)
	}
}
