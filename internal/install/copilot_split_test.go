package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/activation"
	shared "github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
)

func TestCopilotSplitTargetsOwnOnlyTheirProductSurface(t *testing.T) {
	for _, first := range []string{"copilot-cli", "copilot-vscode"} {
		t.Run(first, func(t *testing.T) {
			o := sharedCopilotTestOptions(t)
			originalProfile := readCopilotTestFile(t, o.CLIProfileFiles[0])
			originalEditor := readCopilotTestFile(t, o.VSCodeSettingsFiles[0])
			cliSettings := filepath.Join(o.Home, ".copilot", "settings.json")
			originalCLI := []byte(`{"model":"customer-choice","telemetry":{"prompts":false}}`)
			writeCopilotTestFile(t, cliSettings, originalCLI)
			names := []string{first, "copilot-cli"}
			if first == "copilot-cli" {
				names[1] = "copilot-vscode"
			}
			results := map[string]CopilotResult{}
			for _, name := range names {
				o.Target = name
				o.ResourceAttributes = []string{"agent_id=" + name + "-id", "agent_name=" + name + " name", "agent_runtime=wrong-runtime"}
				result, err := InstallCopilot(o)
				if err != nil {
					t.Fatal(err)
				}
				results[name] = result
				if result.ConfigFile != filepath.Join(o.Home, ".obs-agent-connector", name, "gtrace.json") {
					t.Fatal("target configuration was not isolated")
				}
				cfg, _, _ := readJSONObjectIfExists(result.ConfigFile)
				if objectValue(cfg["resourceAttributes"])["agent_runtime"] != name {
					t.Fatal("reserved runtime identity was not bound to the target")
				}
				reg, err := readCopilotRegistration(o.Home, name)
				if err != nil {
					t.Fatal(err)
				}
				ac, err := activation.Load(reg.ActivationFile)
				if err != nil || ac.Target != name {
					t.Fatal("activation target identity was lost", err)
				}
				if name == "copilot-cli" {
					if ac.CLI == nil || ac.Harness != nil || len(reg.Settings) != 0 || reg.RuntimeShimFile != "" {
						t.Fatal("CLI receipt claimed editor ownership")
					}
				} else {
					if ac.CLI != nil || ac.Harness == nil || len(reg.Profiles) != 0 || len(reg.Settings) != 1 {
						t.Fatal("editor receipt claimed CLI ownership")
					}
				}
				if len(results) == 1 {
					if name == "copilot-cli" && !bytes.Equal(originalEditor, readCopilotTestFile(t, o.VSCodeSettingsFiles[0])) {
						t.Fatal("CLI install altered VS Code")
					}
					if name == "copilot-vscode" && !bytes.Equal(originalProfile, readCopilotTestFile(t, o.CLIProfileFiles[0])) {
						t.Fatal("VS Code install altered CLI settings or shell")
					}
				}
				if !bytes.Equal(originalCLI, readCopilotTestFile(t, cliSettings)) {
					t.Fatal("installation altered shared personal Copilot preferences")
				}
			}
			cfg, err := shared.LoadConfig(o.SharedReceiverConfigFile)
			if err != nil || len(cfg.Consumers) != 2 || !cfg.Consumers["copilot-cli"].Enabled || !cfg.Consumers["copilot-vscode"].Enabled {
				t.Fatal("targets did not share one receiver", err)
			}
			other := names[1]
			before := map[string][]byte{}
			reg, _ := readCopilotRegistration(o.Home, other)
			for _, path := range []string{reg.ConfigFile, reg.ActivationFile, reg.RuntimeShimFile, copilotRegistrationPath(o.Home, other)} {
				if path != "" {
					before[path] = readCopilotTestFile(t, path)
				}
			}
			if _, err := RemoveAdapter(first, o.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }}); err != nil {
				t.Fatal(err)
			}
			for path, body := range before {
				if !bytes.Equal(body, readCopilotTestFile(t, path)) {
					t.Fatalf("removing %s altered %s", first, path)
				}
			}
			cfg, err = shared.LoadConfig(o.SharedReceiverConfigFile)
			if err != nil || !cfg.Active() || !cfg.Consumers[other].Enabled {
				t.Fatal("removing one target stopped the other", err)
			}
			if _, exists := cfg.Consumers[first]; exists {
				t.Fatal("removed target kept receiver demand")
			}
			if _, err := RemoveAdapter(other, o.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }}); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(originalProfile, readCopilotTestFile(t, o.CLIProfileFiles[0])) || !bytes.Equal(originalEditor, readCopilotTestFile(t, o.VSCodeSettingsFiles[0])) || !bytes.Equal(originalCLI, readCopilotTestFile(t, cliSettings)) {
				t.Fatal("independent removals did not restore product preferences")
			}
		})
	}
}

func TestCopilotConcurrentTargetSetupFailsBeforeChangingOtherFiles(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	unlock, err := lockCopilotManagement(o.SharedReceiverConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for _, name := range []string{"copilot-cli", "copilot-vscode"} {
		o.Target = name
		if _, err := InstallCopilot(o); err == nil {
			t.Fatal("concurrent provisioning did not reject a busy shared setup")
		}
		if _, err := os.Stat(copilotRegistrationPath(o.Home, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("busy setup wrote a target receipt")
		}
	}
}

func TestCopilotManagementLockRejectsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require extra Windows privileges")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	other := filepath.Join(dir, "customer-file")
	before := []byte("customer file must remain unchanged")
	writeCopilotTestFile(t, other, before)
	if err := os.Symlink(other, path+".copilot-management.lock"); err != nil {
		t.Fatal(err)
	}
	if unlock, err := lockCopilotManagement(path); err == nil {
		unlock()
		t.Fatal("setup followed a lock symlink")
	}
	if !bytes.Equal(before, readCopilotTestFile(t, other)) {
		t.Fatal("rejected lock changed the linked file")
	}
}

func TestCopilotSplitFailedInstallKeepsOtherTarget(t *testing.T) {
	for _, existing := range []string{"copilot-cli", "copilot-vscode"} {
		t.Run(existing, func(t *testing.T) {
			o := sharedCopilotTestOptions(t)
			o.Target = existing
			if _, err := InstallCopilot(o); err != nil {
				t.Fatal(err)
			}
			reg, err := readCopilotRegistration(o.Home, existing)
			if err != nil {
				t.Fatal(err)
			}
			receiverBefore, err := shared.LoadConfig(o.SharedReceiverConfigFile)
			if err != nil {
				t.Fatal(err)
			}
			receiverBodyBefore, _ := json.Marshal(receiverBefore)
			before := map[string][]byte{}
			for _, path := range []string{reg.ConfigFile, reg.ActivationFile, reg.RuntimeShimFile, copilotRegistrationPath(o.Home, existing), o.CLIProfileFiles[0], o.VSCodeSettingsFiles[0]} {
				if path != "" {
					before[path] = readCopilotTestFile(t, path)
				}
			}
			o.Target = "copilot-cli"
			if existing == o.Target {
				o.Target = "copilot-vscode"
			}
			o.StartSharedReceiver = func(string, string) error { return errors.New("isolated restart failure") }
			if _, err := InstallCopilot(o); err == nil {
				t.Fatal("failed independent installation reported success")
			}
			for path, body := range before {
				if !bytes.Equal(body, readCopilotTestFile(t, path)) {
					t.Fatalf("failed %s installation changed %s", o.Target, path)
				}
			}
			receiverAfter, err := shared.LoadConfig(o.SharedReceiverConfigFile)
			if err != nil {
				t.Fatal(err)
			}
			receiverBodyAfter, _ := json.Marshal(receiverAfter)
			if !bytes.Equal(receiverBodyBefore, receiverBodyAfter) {
				t.Fatal("failed target changed shared receiver configuration or existing consumer")
			}
			if _, err := os.Stat(copilotRegistrationPath(o.Home, o.Target)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("failed target retained a registration")
			}
		})
	}
}

func TestCopilotSplitUpdateAndDisablePreserveOtherTarget(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	results := map[string]CopilotResult{}
	for _, name := range []string{"copilot-cli", "copilot-vscode"} {
		o.Target = name
		r, err := InstallCopilot(o)
		if err != nil {
			t.Fatal(err)
		}
		results[name] = r
	}
	for _, name := range []string{"copilot-cli", "copilot-vscode"} {
		other := "copilot-vscode"
		if name == other {
			other = "copilot-cli"
		}
		reg, err := readCopilotRegistration(o.Home, other)
		if err != nil {
			t.Fatal(err)
		}
		before := map[string][]byte{}
		for _, path := range []string{reg.ConfigFile, reg.ActivationFile, reg.RuntimeShimFile, copilotRegistrationPath(o.Home, other)} {
			if path != "" {
				before[path] = readCopilotTestFile(t, path)
			}
		}
		o.Target, o.NoConfig = name, true
		configBefore := readCopilotTestFile(t, results[name].ConfigFile)
		if _, err := InstallCopilot(o); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(configBefore, readCopilotTestFile(t, results[name].ConfigFile)) {
			t.Fatal("update changed the selected target upload configuration")
		}
		cfg, _, err := readJSONObjectIfExists(results[name].ConfigFile)
		if err != nil {
			t.Fatal(err)
		}
		cfg["enabled"] = false
		if err := writeJSONAtomic(results[name].ConfigFile, cfg); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileCopilotSettings(o.Home, name, func(string, string) error { return nil }); err != nil {
			t.Fatal(err)
		}
		ac, err := activation.Load(copilotActivationPath(o.Home, name))
		if err != nil || ac.Environment["COPILOT_OTEL_ENABLED"] != "false" {
			t.Fatal("disable did not update the selected target", err)
		}
		for path, body := range before {
			if !bytes.Equal(body, readCopilotTestFile(t, path)) {
				t.Fatalf("updating or disabling %s altered %s", name, path)
			}
		}
		receiver, err := shared.LoadConfig(o.SharedReceiverConfigFile)
		if err != nil || receiver.Consumers[name].Enabled || !receiver.Consumers[other].Enabled || !receiver.Active() {
			t.Fatal("disable affected the other target receiver demand", err)
		}
		cfg["enabled"] = true
		if err := writeJSONAtomic(results[name].ConfigFile, cfg); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileCopilotSettings(o.Home, name, func(string, string) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCopilotSplitCaptureModesDoNotModifySharedPersonalPrivacy(t *testing.T) {
	for _, policy := range []string{"true", "false"} {
		t.Run(policy, func(t *testing.T) {
			o := sharedCopilotTestOptions(t)
			personal := filepath.Join(o.Home, ".copilot", "settings.json")
			before := []byte(`{"telemetry":{"captureContent":` + policy + `},"model":"customer-model"}`)
			writeCopilotTestFile(t, personal, before)
			for _, name := range []string{"copilot-cli", "copilot-vscode"} {
				o.Target = name
				o.CaptureContent = "full"
				if name == "copilot-cli" {
					o.CaptureContent = "none"
				}
				if _, err := InstallCopilot(o); err != nil {
					t.Fatal(err)
				}
			}
			for name, expected := range map[string]string{"copilot-cli": "NO_CONTENT", "copilot-vscode": "SPAN_ONLY"} {
				ac, err := activation.Load(copilotActivationPath(o.Home, name))
				if err != nil || ac.Environment["OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT"] != expected {
					t.Fatal("target capture modes leaked into each other", name, err)
				}
				cfg, _, err := readJSONObjectIfExists(filepath.Join(o.Home, ".obs-agent-connector", name, "gtrace.json"))
				if err != nil || (name == "copilot-cli" && cfg["captureContent"] != "none") || (name == "copilot-vscode" && cfg["captureContent"] != "full") {
					t.Fatal("per-target outbound capture policy was lost", name, err)
				}
			}
			if !bytes.Equal(before, readCopilotTestFile(t, personal)) {
				t.Fatal("independent capture modes changed shared personal privacy policy")
			}
		})
	}
}

func TestCopilotSplitReusesOwnedTLSAcrossReceiverPathAliases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require extra Windows privileges")
	}
	for _, first := range []string{"copilot-cli", "copilot-vscode"} {
		t.Run(first, func(t *testing.T) {
			o := sharedCopilotTestOptions(t)
			realDir := filepath.Join(o.Home, "receiver-real")
			aliasDir := filepath.Join(o.Home, "receiver-alias")
			if err := os.MkdirAll(realDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(realDir, aliasDir); err != nil {
				t.Fatal(err)
			}
			o.Target, o.SharedReceiverConfigFile = first, filepath.Join(aliasDir, "config.json")
			o.StartSharedReceiver = func(string, string) error { return nil }
			firstResult, err := InstallCopilot(o)
			if err != nil {
				t.Fatal(err)
			}
			caPath := filepath.Join(realDir, "tls", "ca.pem")
			caBefore := readCopilotTestFile(t, caPath)
			o.Target = "copilot-cli"
			if first == o.Target {
				o.Target = "copilot-vscode"
			}
			// The second target is fresh and supplies no receiver.caFile. Its
			// canonical path must still identify the first target's managed TLS.
			o.SharedReceiverConfigFile = filepath.Join(realDir, "config.json")
			if _, err := InstallCopilot(o); err != nil {
				t.Fatal("fresh target could not reuse owned TLS through an alias", err)
			}
			if err := SyncCopilotSharedReceiver(o.Home, first, firstResult.ConfigFile, o.SharedReceiverConfigFile); err != nil {
				t.Fatal("ingress synchronization rejected the same receiver file", err)
			}
			cfg, err := shared.LoadConfig(o.SharedReceiverConfigFile)
			if err != nil || len(cfg.Consumers) != 2 {
				t.Fatal("targets did not retain one common receiver", err)
			}
			expireCopilotSharedTestLeaf(t, cfg)
			if _, err := InstallCopilot(o); err != nil {
				t.Fatal("owned leaf renewal rejected the same certificate files", err)
			}
			if !bytes.Equal(caBefore, readCopilotTestFile(t, caPath)) {
				t.Fatal("alias handling replaced the common CA")
			}
			if err := validateCopilotCertificateFiles(map[string]string{"caFile": caPath, "certFile": cfg.TLSCertFile, "keyFile": cfg.TLSKeyFile}, "127.0.0.1"); err != nil {
				t.Fatal("renewed aliased TLS is invalid", err)
			}
			custom := cfg
			custom.TLSCertFile, custom.TLSKeyFile = filepath.Join(o.Home, "custom-cert.pem"), filepath.Join(o.Home, "custom-key.pem")
			writeCopilotTestFile(t, custom.TLSCertFile, readCopilotTestFile(t, cfg.TLSCertFile))
			writeCopilotTestFile(t, custom.TLSKeyFile, readCopilotTestFile(t, cfg.TLSKeyFile))
			if _, _, err := prepareCopilotSharedTLS(o.SharedReceiverConfigFile, o.Target, &custom, true); err == nil {
				t.Fatal("copied custom TLS was treated as connector-owned without an explicit CA")
			}
		})
	}
}
