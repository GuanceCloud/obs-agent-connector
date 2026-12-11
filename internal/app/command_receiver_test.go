package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
)

func TestReceiverCapabilitiesDoesNotTouchConfigurationOrServices(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	configPath := filepath.Join(home, "custom", "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", configPath)
	ownerPath := filepath.Join(home, ".obs-agent-connector", "receiver", "service-owner.json")
	for _, path := range []string{configPath, ownerPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("invalid JSON must not be read or replaced"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	oldStop, oldReconcile := stopReceiver, reconcileReceiver
	t.Cleanup(func() { stopReceiver, reconcileReceiver = oldStop, oldReconcile })
	stopReceiver = func(receiver.Service) error { t.Fatal("capability probe stopped a service"); return nil }
	reconcileReceiver = func(receiver.Service) error { t.Fatal("capability probe reconciled a service"); return nil }
	output := captureStdout(t, func() {
		if err := receiverCommand([]string{"capabilities"}); err != nil {
			t.Fatal(err)
		}
	})
	var result struct {
		InPlaceRestart bool `json:"in_place_restart"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil || !result.InPlaceRestart {
		t.Fatalf("missing read-only installer capability: %q, %v", output, err)
	}
	for _, args := range [][]string{{"capabilities", "--config", configPath}, {"capabilities", "unexpected"}} {
		if err := receiverCommand(args); err == nil {
			t.Fatalf("capability probe accepted arguments: %v", args)
		}
	}
	for _, path := range []string{configPath, ownerPath} {
		body, err := os.ReadFile(path)
		if err != nil || string(body) != "invalid JSON must not be read or replaced" {
			t.Fatalf("capability probe changed %s", path)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(ownerPath), "service.lock")); !os.IsNotExist(err) {
		t.Fatal("capability probe created a service lock")
	}
}

func TestReceiverConfigureStartsOnDemandAndPreservesSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receiver", "config.json")
	oldReconcile := reconcileReceiver
	t.Cleanup(func() { reconcileReceiver = oldReconcile })
	var calls int
	reconcileReceiver = func(s receiver.Service) error {
		calls++
		actual, actualErr := os.Stat(s.ConfigPath)
		expected, expectedErr := os.Stat(path)
		if actualErr != nil || expectedErr != nil || !os.SameFile(actual, expected) {
			t.Fatal("wrong config")
		}
		return nil
	}
	output := captureStdout(t, func() {
		if err := receiverCommand([]string{"configure", "--config", path, "--endpoint", "http://127.0.0.1:4318"}); err != nil {
			t.Fatal(err)
		}
	})
	cfg, err := receiver.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || cfg.Listen != receiver.DefaultListen || len(cfg.AuthToken) != 64 || calls != 1 {
		t.Fatal("configuration did not activate demand")
	}
	if strings.Contains(output, cfg.AuthToken) {
		t.Fatal("authentication token leaked to output")
	}
	oldToken := cfg.AuthToken
	captureStdout(t, func() {
		if err := receiverCommand([]string{"configure", "--config", path, "--listen", "127.0.0.1:14319"}); err != nil {
			t.Fatal(err)
		}
	})
	cfg, err = receiver.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuthToken != oldToken || cfg.Endpoint != "http://127.0.0.1:4318" || cfg.Listen != "127.0.0.1:14319" {
		t.Fatal("configuration edit replaced existing settings")
	}
	captureStdout(t, func() {
		if err := receiverCommand([]string{"disable", "--config", path}); err != nil {
			t.Fatal(err)
		}
	})
	cfg, err = receiver.LoadConfig(path)
	if err != nil || cfg.Enabled || calls != 3 {
		t.Fatal("disable did not remove demand")
	}
}

func TestReceiverRejectsRemoteWithoutTLSBeforeSaving(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := receiverCommand([]string{"configure", "--config", path, "--endpoint", "https://example.invalid", "--listen", "0.0.0.0:14318", "--allow-remote"}); err == nil {
		t.Fatal("remote receiver without TLS accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("unsafe config written")
	}
}

func TestReceiverBadCertificatesDoNotReplaceExistingConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := receiver.DefaultConfig()
	cfg.Enabled = true
	cfg.Endpoint = "http://127.0.0.1:4318"
	if err := receiver.SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if err := receiverCommand([]string{"configure", "--config", path, "--tls-cert-file", "/missing/cert.pem", "--tls-key-file", "/missing/key.pem"}); err == nil {
		t.Fatal("missing certificate accepted")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatal("bad TLS configuration replaced healthy configuration")
	}
}

func TestReceiverUpgradeFollowsInstalledOwnerByDefault(t *testing.T) {
	oldStop, oldReconcile := stopReceiver, reconcileReceiver
	t.Cleanup(func() { stopReceiver = oldStop; reconcileReceiver = oldReconcile })
	calls := 0
	check := func(s receiver.Service) error {
		calls++
		if s.ConfigPath != "" {
			t.Fatal("upgrade lost service ownership lookup")
		}
		return nil
	}
	stopReceiver = check
	reconcileReceiver = check
	if err := receiverCommand([]string{"prepare-upgrade"}); err != nil {
		t.Fatal(err)
	}
	if err := receiverCommand([]string{"reconcile"}); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatal("missing lifecycle call")
	}
}

func TestUninstallStopsReceiverBeforeDeletingExecutable(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	path := filepath.Join(home, "obs-agent-connector")
	if err := os.WriteFile(path, []byte("binary"), 0700); err != nil {
		t.Fatal(err)
	}
	oldExecutable, oldEval, oldRemove := currentExecutable, currentEvalSymlinks, removeReceiver
	t.Cleanup(func() { currentExecutable = oldExecutable; currentEvalSymlinks = oldEval; removeReceiver = oldRemove })
	currentExecutable = func() (string, error) { return path, nil }
	currentEvalSymlinks = func(p string) (string, error) { return p, nil }
	called := false
	removeReceiver = func(s receiver.Service, keep bool) error {
		called = true
		if s.ConfigPath != "" {
			t.Fatal("custom service owner ignored")
		}
		return errors.New("simulated stop failure")
	}
	captureStdout(t, func() {
		if err := uninstallConnector([]string{"--yes"}); err == nil {
			t.Fatal("uninstall proceeded after stop failure")
		}
	})
	if !called {
		t.Fatal("receiver not stopped")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("binary removed while receiver could be running")
	}
}

func TestReceiverStatusNeverExposesURLQuerySecrets(t *testing.T) {
	if got := safeReceiverURL("https://example.invalid/v1/traces?token=secret"); strings.Contains(got, "secret") || strings.Contains(got, "?") {
		t.Fatal("query credentials leaked")
	}
}

func TestReceiverRemovePreservesIntegrationRegisteredBeforeServiceRemoval(t *testing.T) {
	for _, purge := range []bool{false, true} {
		t.Run(fmt.Sprint(purge), func(t *testing.T) {
			home := t.TempDir()
			setTestHome(t, home)
			path := filepath.Join(home, "receiver", "config.json")
			cfg := receiver.DefaultConfig()
			cfg.Enabled = true
			cfg.Endpoint = "http://127.0.0.1:4318"
			cfg.Consumers = map[string]receiver.Consumer{"existing": {ConfigFile: filepath.Join(home, "existing.json")}}
			if err := receiver.SaveConfig(path, cfg); err != nil {
				t.Fatal(err)
			}
			oldService, oldRemove := removeReceiverService, removeReceiver
			t.Cleanup(func() { removeReceiverService, removeReceiver = oldService, oldRemove })
			removeReceiver = func(receiver.Service, bool) error {
				t.Fatal("receiver remove used connector-wide demand removal")
				return nil
			}
			removeReceiverService = func(s receiver.Service, keep bool) error {
				if keep == purge {
					t.Fatal("incorrect configuration retention")
				}
				// Registration races with the command after its initial config
				// transaction. The final service check must preserve this demand.
				if err := receiver.SetConsumer(path, "new-agent", filepath.Join(home, "new.json"), true); err != nil {
					t.Fatal(err)
				}
				return s.Remove(keep)
			}
			args := []string{"remove", "--config", path}
			if purge {
				args = append(args, "--purge-config")
			}
			if err := receiverCommand(args); err == nil || !strings.Contains(err.Error(), "required by enabled integrations") {
				t.Fatalf("new integration demand was not rejected: %v", err)
			}
			after, err := receiver.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if after.Enabled || !after.Consumers["new-agent"].Enabled || after.Consumers["existing"].ConfigFile != cfg.Consumers["existing"].ConfigFile || len(after.Consumers) != 2 {
				t.Fatal("removal lost or disabled unrelated integration configuration")
			}
		})
	}
}
