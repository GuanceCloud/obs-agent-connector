package install

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/activation"
	shared "github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
)

func sharedCopilotTestOptions(t *testing.T) CopilotOptions {
	t.Helper()
	o := copilotTestOptions(t)
	o.CLICommand = filepath.Join(o.Home, "vendor-cli")
	o.HarnessCommand = filepath.Join(o.Home, "vendor-runtime")
	for _, path := range []string{o.CLICommand, o.HarnessCommand} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range copilotStandardOTelKeys() {
		t.Setenv(key, "")
	}
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	o.CLIProfileFiles = []string{filepath.Join(o.Home, ".bashrc")}
	o.SharedReceiverConfigFile = filepath.Join(o.Home, ".obs-agent-connector", "receiver", "config.json")
	o.StartSharedReceiver = func(path, exe string) error {
		if path != o.SharedReceiverConfigFile || exe != o.DestinationExecutable {
			t.Fatal("shared service startup escaped isolated paths")
		}
		cfg, err := shared.LoadConfig(path)
		if err != nil {
			return err
		}
		if cfg.Consumers["copilot"].ConfigFile == "" {
			t.Fatal("service started before the producer demand was registered")
		}
		return nil
	}
	return o
}

func TestCopilotSharedInstallUsesOnePrivateHTTPSIngressAndNoHooks(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	profile := []byte("# customer profile\nexport CUSTOMER=keep\n")
	writeCopilotTestFile(t, o.CLIProfileFiles[0], profile)
	if err := os.Chmod(o.CLIProfileFiles[0], 0644); err != nil {
		t.Fatal(err)
	}
	settings := []byte("{\n // preserve preferences\n \"github.copilot.chat.otel.enabled\":false,\n \"editor.fontSize\":18\n}\n")
	writeCopilotTestFile(t, o.VSCodeSettingsFiles[0], settings)
	r, err := InstallCopilot(o)
	if err != nil {
		t.Fatal(err)
	}
	if r.FileExporter || len(r.HooksFiles) != 0 || r.HooksFile != "" || r.ReceiverStartFile != "" || !r.ReceiverStarted {
		t.Fatalf("new install enabled a retired collection path: %#v", r)
	}
	cfg, err := shared.LoadConfig(o.SharedReceiverConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != shared.DefaultListen || cfg.Enabled || !cfg.Active() || len(cfg.AuthToken) != 64 {
		t.Fatal("shared receiver demand/defaults were not preserved")
	}
	if _, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile); err != nil {
		t.Fatal(err)
	}
	reg, err := readCopilotRegistration(o.Home)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Version != 2 || reg.SharedReceiverConfig != o.SharedReceiverConfigFile || reg.ActivationVersion != 1 || reg.ActivationFile == "" || len(reg.EnvironmentFiles) != 0 {
		t.Fatal("shared registration incomplete")
	}
	gotProfile := readCopilotTestFile(t, o.CLIProfileFiles[0])
	if !bytes.HasPrefix(gotProfile, profile) || bytes.Contains(gotProfile, []byte(cfg.AuthToken)) || !bytes.Contains(gotProfile, []byte("internal copilot-launch")) {
		t.Fatal("Shell command or private ingress secret was changed")
	}
	ac, err := activation.Load(reg.ActivationFile)
	if err != nil {
		t.Fatal(err)
	}
	if ac.CLI == nil || ac.Harness == nil || ac.CLI.Path != o.CLICommand || ac.Harness.Path != o.HarnessCommand || ac.Environment["NODE_EXTRA_CA_CERTS"] != "" || ac.Environment["OTEL_EXPORTER_OTLP_CERTIFICATE"] == "" || !strings.Contains(ac.Environment["OTEL_EXPORTER_OTLP_HEADERS"], cfg.AuthToken) {
		t.Fatal("private scoped activation omitted the selected native targets or native trust")
	}
	if info, err := os.Stat(reg.RuntimeShimFile); err != nil || !info.Mode().IsRegular() {
		t.Fatal("Harness runtime shim missing", err)
	}
	for _, path := range []string{filepath.Join(o.CopilotHome, "hooks", "obs-agent-connector.json"), filepath.Join(o.Home, ".copilot", "hooks", "obs-agent-connector.json"), filepath.Join(o.Home, ".obs-agent-connector", "copilot", "native")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("new install created business Hooks or native JSONL files")
		}
	}
	_, values, _, _, err := copilotJSONC(readCopilotTestFile(t, o.VSCodeSettingsFiles[0]))
	if err != nil {
		t.Fatal(err)
	}
	if string(values["github.copilot.chat.otel.enabled"]) != "false" || values["chat.agentHost.otel.headers"] != nil || values["chat.agentHost.otel.exporterType"] != nil {
		t.Fatal("legacy Local settings or an ineffective headers setting were changed")
	}
	if string(values[copilotHarnessRuntimeKey]) != string(mustCopilotJSON(t, reg.RuntimeShimFile)) {
		t.Fatal("Harness settings did not select only its provider runtime shim")
	}
	if values["chat.agentHost.otel.enabled"] != nil {
		t.Fatal("installation changed Host-wide OTel")
	}

	if _, err = RemoveAdapter("copilot", o.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readCopilotTestFile(t, o.CLIProfileFiles[0]), profile) || !bytes.Equal(readCopilotTestFile(t, o.VSCodeSettingsFiles[0]), settings) {
		t.Fatal("remove did not restore product settings and the customer profile")
	}
	cfg, err = shared.LoadConfig(o.SharedReceiverConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Consumers["copilot"]; ok || cfg.Active() {
		t.Fatal("removed consumer retained service demand")
	}
}

func TestCopilotSharedNoConfigPreservesAllProducerAndUploadSettings(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	r, err := InstallCopilot(o)
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := readCopilotRegistration(o.Home)
	paths := []string{r.ConfigFile, o.VSCodeSettingsFiles[0], r.CLISettingsFile, o.CLIProfileFiles[0]}
	paths = append(paths, reg.ActivationFile, reg.RuntimeShimFile, copilotRegistrationPath(o.Home))
	before := map[string][]byte{}
	for _, path := range paths {
		before[path] = readCopilotTestFile(t, path)
	}
	o.NoConfig = true
	o.Endpoint = "https://ignored.invalid"
	o.XToken = "ignored-token"
	o.CaptureContent = "none"
	if _, err = InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	for path, body := range before {
		if !bytes.Equal(body, readCopilotTestFile(t, path)) {
			t.Fatalf("no-config altered %s", path)
		}
	}
}

func TestCopilotSharedNoConfigFailureRestoresConsumerAndReceipt(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	beforeConfig, err := shared.LoadConfig(o.SharedReceiverConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(beforeConfig)
	receipt := readCopilotTestFile(t, copilotRegistrationPath(o.Home))
	o.NoConfig = true
	o.StartSharedReceiver = func(string, string) error { return errors.New("simulated restart failure") }
	if _, err := InstallCopilot(o); err == nil {
		t.Fatal("failed update reported success")
	}
	afterConfig, loadErr := shared.LoadConfig(o.SharedReceiverConfigFile)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	after, _ := json.Marshal(afterConfig)
	if !bytes.Equal(before, after) || !bytes.Equal(receipt, readCopilotTestFile(t, copilotRegistrationPath(o.Home))) {
		t.Fatal("failed update changed existing demand or receipt")
	}
	o.SourceExecutable = filepath.Join(o.Home, "missing-runtime")
	if _, err := InstallCopilot(o); err == nil {
		t.Fatal("missing runtime reported success")
	}
	afterConfig, loadErr = shared.LoadConfig(o.SharedReceiverConfigFile)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	after, _ = json.Marshal(afterConfig)
	if !bytes.Equal(before, after) {
		t.Fatal("runtime failure changed service demand")
	}
}

func TestCopilotSharedPreservesCustomerOTelEnvironment(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	const customer = "https://customer-collector.invalid"
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", customer)
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != customer {
		t.Fatal("installation changed its parent exporter")
	}
	reg, _ := readCopilotRegistration(o.Home)
	ac, err := activation.Load(reg.ActivationFile)
	if err != nil || ac.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"] == customer {
		t.Fatal("scoped activation did not select its private collector", err)
	}
	profile := readCopilotTestFile(t, o.CLIProfileFiles[0])
	if bytes.Contains(profile, []byte("export OTEL_")) || bytes.Contains(profile, []byte("otel-env.sh")) {
		t.Fatal("installation exported global telemetry")
	}
}

func TestCopilotSharedPreservesCustomerNodeTrust(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	customerCA := filepath.Join(o.Home, "customer-node-ca.pem")
	before := []byte("customer trust bundle; must not be overwritten\n")
	writeCopilotTestFile(t, customerCA, before)
	t.Setenv("NODE_EXTRA_CA_CERTS", customerCA)
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("NODE_EXTRA_CA_CERTS") != customerCA || !bytes.Equal(before, readCopilotTestFile(t, customerCA)) {
		t.Fatal("installation changed the customer Node trust environment or bundle")
	}
}

func TestCopilotSharedAcceptsMatchingNodeTrust(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	ca := filepath.Join(filepath.Dir(o.SharedReceiverConfigFile), "tls", "ca.pem")
	t.Setenv("NODE_EXTRA_CA_CERTS", ca)
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal("matching customer Node trust was rejected", err)
	}
	if os.Getenv("NODE_EXTRA_CA_CERTS") != ca {
		t.Fatal("installer changed its parent environment")
	}
}

func expireCopilotSharedTestLeaf(t *testing.T, cfg shared.Config) {
	t.Helper()
	leafPair, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(leafPair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(cfg.TLSCertFile)
	caBlock, _ := pem.Decode(readCopilotTestFile(t, filepath.Join(dir, "ca.pem")))
	ca, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	keyBlock, _ := pem.Decode(readCopilotTestFile(t, filepath.Join(dir, "ca-key.pem")))
	key, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	leaf.NotBefore = time.Now().Add(-2 * time.Hour)
	leaf.NotAfter = time.Now().Add(-time.Minute)
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, leaf.PublicKey, key.(crypto.Signer))
	if err != nil {
		t.Fatal(err)
	}
	writeCopilotTestFile(t, cfg.TLSCertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestCopilotSharedExplicitInstallRenewsExpiredLeafWithSameCA(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	r, err := InstallCopilot(o)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := shared.LoadConfig(o.SharedReceiverConfigFile)
	expireCopilotSharedTestLeaf(t, cfg)
	caFile, caKeyFile := filepath.Join(filepath.Dir(cfg.TLSCertFile), "ca.pem"), filepath.Join(filepath.Dir(cfg.TLSCertFile), "ca-key.pem")
	before := map[string][]byte{}
	for _, path := range []string{caFile, caKeyFile, cfg.TLSCertFile, cfg.TLSKeyFile} {
		before[path] = readCopilotTestFile(t, path)
	}
	o.NoConfig = true
	if _, err := InstallCopilot(o); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatal("configuration-preserving update renewed expired TLS", err)
	}
	if err := SyncCopilotSharedReceiver(o.Home, r.ConfigFile, o.SharedReceiverConfigFile); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatal("ordinary synchronization renewed expired TLS", err)
	}
	for path, body := range before {
		if !bytes.Equal(body, readCopilotTestFile(t, path)) {
			t.Fatal("non-install operation changed TLS material")
		}
	}
	o.NoConfig = false
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal("explicit installation could not renew its owned leaf", err)
	}
	if !bytes.Equal(before[caFile], readCopilotTestFile(t, caFile)) || !bytes.Equal(before[caKeyFile], readCopilotTestFile(t, caKeyFile)) {
		t.Fatal("leaf renewal changed the shared CA")
	}
	if bytes.Equal(before[cfg.TLSCertFile], readCopilotTestFile(t, cfg.TLSCertFile)) || bytes.Equal(before[cfg.TLSKeyFile], readCopilotTestFile(t, cfg.TLSKeyFile)) {
		t.Fatal("explicit installation did not replace the expired leaf and key")
	}
	paths := map[string]string{"caFile": caFile, "certFile": cfg.TLSCertFile, "keyFile": cfg.TLSKeyFile}
	if err := validateCopilotCertificateFiles(paths, "127.0.0.1"); err != nil {
		t.Fatal("renewed TLS is invalid", err)
	}
}

func TestCopilotSharedExpiredTLSRefusesMismatchedCAKeyOrCustomPaths(t *testing.T) {
	for _, custom := range []bool{false, true} {
		t.Run(fmt.Sprint("custom-", custom), func(t *testing.T) {
			o := sharedCopilotTestOptions(t)
			r, err := InstallCopilot(o)
			if err != nil {
				t.Fatal(err)
			}
			cfg, _ := shared.LoadConfig(o.SharedReceiverConfigFile)
			expireCopilotSharedTestLeaf(t, cfg)
			dir := filepath.Dir(cfg.TLSCertFile)
			paths := []string{cfg.TLSCertFile, cfg.TLSKeyFile, filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca-key.pem"), r.ConfigFile, o.SharedReceiverConfigFile, copilotRegistrationPath(o.Home)}
			wantError := "does not match"
			if custom {
				customDir := filepath.Join(o.Home, "customer-tls")
				for _, name := range []string{"server.pem", "server-key.pem", "ca.pem"} {
					path := filepath.Join(customDir, name)
					writeCopilotTestFile(t, path, readCopilotTestFile(t, filepath.Join(dir, name)))
					paths = append(paths, path)
				}
				cfg.TLSCertFile, cfg.TLSKeyFile = filepath.Join(customDir, "server.pem"), filepath.Join(customDir, "server-key.pem")
				if err := shared.SaveConfig(o.SharedReceiverConfigFile, cfg); err != nil {
					t.Fatal(err)
				}
				config, _, _ := readJSONObjectIfExists(r.ConfigFile)
				objectValue(config["sharedReceiver"])["caFile"] = filepath.Join(customDir, "ca.pem")
				if err := writeJSONAtomic(r.ConfigFile, config); err != nil {
					t.Fatal(err)
				}
				wantError = "custom shared receiver TLS"
			} else {
				key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				der, _ := x509.MarshalPKCS8PrivateKey(key)
				writeCopilotTestFile(t, filepath.Join(dir, "ca-key.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
			}
			before := map[string][]byte{}
			for _, path := range paths {
				before[path] = readCopilotTestFile(t, path)
			}
			if _, err := InstallCopilot(o); err == nil || !strings.Contains(err.Error(), wantError) {
				t.Fatal("unsafe expired TLS was silently replaced", err)
			}
			for path, body := range before {
				if !bytes.Equal(body, readCopilotTestFile(t, path)) {
					t.Fatal("rejected renewal changed an existing file")
				}
			}
		})
	}
}

func TestCopilotSharedProfileDoesNotExportEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell source test")
	}
	o := sharedCopilotTestOptions(t)
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", `. "$1"; test -z "$COPILOT_OTEL_EXPORTER_TYPE" && test -z "$OTEL_EXPORTER_OTLP_ENDPOINT" && test -z "$NODE_EXTRA_CA_CERTS" && command -v copilot`, "copilot-scope-test", o.CLIProfileFiles[0])
	cmd.Env = []string{"HOME=" + o.Home, "PATH=/usr/bin:/bin"}
	body, err := cmd.CombinedOutput()
	if err != nil || string(body) != "copilot\n" {
		t.Fatalf("profile exported telemetry instead of defining a scoped function: %q %v", body, err)
	}
}

func TestCopilotSharedPreservesConflictingCustomerCommand(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	original := []byte("copilot() { printf customer-command; }\n")
	writeCopilotTestFile(t, o.CLIProfileFiles[0], original)
	if _, err := InstallCopilot(o); err == nil {
		t.Fatal("customer function was overwritten")
	}
	if !bytes.Equal(original, readCopilotTestFile(t, o.CLIProfileFiles[0])) {
		t.Fatal("rejected installation changed the customer's function")
	}
}

func TestCopilotSharedPreservesConfiguredPortAndOtherConsumer(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	cfg := shared.DefaultConfig()
	cfg.Listen = "127.0.0.1:24319"
	if err := shared.SaveConfig(o.SharedReceiverConfigFile, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	cfg, err := shared.LoadConfig(o.SharedReceiverConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:24319" {
		t.Fatal("installation replaced the customer's listener")
	}
	other := filepath.Join(o.Home, "other", "gtrace.json")
	writeCopilotTestFile(t, other, []byte(`{"enabled":true}`))
	if err = shared.SetConsumer(o.SharedReceiverConfigFile, "another-agent", other, true); err != nil {
		t.Fatal(err)
	}
	config, _, _ := readJSONObjectIfExists(filepath.Join(o.Home, ".obs-agent-connector", "copilot", "gtrace.json"))
	config["enabled"] = false
	if err = writeJSONAtomic(filepath.Join(o.Home, ".obs-agent-connector", "copilot", "gtrace.json"), config); err != nil {
		t.Fatal(err)
	}
	calls := 0
	if err = ReconcileCopilotSettings(o.Home, func(path, exe string) error { calls++; return nil }); err != nil {
		t.Fatal(err)
	}
	cfg, err = shared.LoadConfig(o.SharedReceiverConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Active() || cfg.Consumers["copilot"].Enabled || !cfg.Consumers["another-agent"].Enabled || calls != 1 {
		t.Fatal("disabling Copilot stopped another producer")
	}
}

func TestCopilotSharedSyncRefreshesOwnedIngressWithoutChangingUploads(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	r, err := InstallCopilot(o)
	if err != nil {
		t.Fatal(err)
	}
	before, _, _ := readJSONObjectIfExists(r.ConfigFile)
	beforeUpload, _ := json.Marshal(before["headers"])
	reg, _ := readCopilotRegistration(o.Home)
	settings := readCopilotTestFile(t, o.VSCodeSettingsFiles[0])
	v := json.RawMessage(`false`)
	settings, err = patchCopilotJSONC(settings, map[string]*json.RawMessage{"chat.agentHost.otel.captureContent": &v})
	if err != nil {
		t.Fatal(err)
	}
	writeCopilotTestFile(t, o.VSCodeSettingsFiles[0], settings)
	cfg, err := shared.LoadConfig(o.SharedReceiverConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Listen = "127.0.0.1:24320"
	cfg.AuthToken = "replacement-private-ingress-token"
	if err = shared.SaveConfig(o.SharedReceiverConfigFile, cfg); err != nil {
		t.Fatal(err)
	}
	if err = SyncCopilotSharedReceiver(o.Home, r.ConfigFile, o.SharedReceiverConfigFile); err != nil {
		t.Fatal(err)
	}
	after, _, _ := readJSONObjectIfExists(r.ConfigFile)
	afterUpload, _ := json.Marshal(after["headers"])
	if !bytes.Equal(beforeUpload, afterUpload) || before["captureContent"] != after["captureContent"] {
		t.Fatal("ingress refresh changed GTrace upload or capture settings")
	}
	_, values, _, _, err := copilotJSONC(readCopilotTestFile(t, o.VSCodeSettingsFiles[0]))
	if err != nil {
		t.Fatal(err)
	}
	if string(values[copilotHarnessRuntimeKey]) != string(mustCopilotJSON(t, reg.RuntimeShimFile)) || string(values["chat.agentHost.otel.captureContent"]) != "false" {
		t.Fatal("ingress refresh changed provider selection or a customer Host setting")
	}
	ac, err := activation.Load(reg.ActivationFile)
	if err != nil || !strings.Contains(ac.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"], ":24320/agents/copilot") || !strings.Contains(ac.Environment["OTEL_EXPORTER_OTLP_HEADERS"], cfg.AuthToken) {
		t.Fatal("scoped activation retained stale ingress", err)
	}
}

func TestCopilotSharedEnableUsesCommonIngressChangedWhileDisabled(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	r, err := InstallCopilot(o)
	if err != nil {
		t.Fatal(err)
	}
	config, _, _ := readJSONObjectIfExists(r.ConfigFile)
	config["enabled"] = false
	if err := writeJSONAtomic(r.ConfigFile, config); err != nil {
		t.Fatal(err)
	}
	noop := func(string, string) error { return nil }
	if err := ReconcileCopilotSettings(o.Home, noop); err != nil {
		t.Fatal(err)
	}
	if err := shared.UpdateConfig(o.SharedReceiverConfigFile, func(cfg *shared.Config) error {
		cfg.Listen = "127.0.0.1:24321"
		cfg.AuthToken = "new-ingress-token-after-disabled-port-change"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	config["enabled"] = true
	if err := writeJSONAtomic(r.ConfigFile, config); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileCopilotSettings(o.Home, noop); err != nil {
		t.Fatal(err)
	}
	current, _, _ := readJSONObjectIfExists(r.ConfigFile)
	if firstJSONObjectString(objectValue(current["sharedReceiver"]), "endpoint") != "https://127.0.0.1:24321/agents/copilot" {
		t.Fatal("enable retained the endpoint from before the common receiver change")
	}
	registration, _ := readCopilotRegistration(o.Home)
	ac, err := activation.Load(registration.ActivationFile)
	if err != nil || ac.Environment["COPILOT_OTEL_ENABLED"] != "true" || !strings.Contains(ac.Environment["OTEL_EXPORTER_OTLP_ENDPOINT"], ":24321/agents/copilot") || !strings.Contains(ac.Environment["OTEL_EXPORTER_OTLP_HEADERS"], "new-ingress-token-after-disabled-port-change") {
		t.Fatal("enable retained stale scoped activation", err)
	}
	_, settings, _, _, err := copilotJSONC(readCopilotTestFile(t, o.VSCodeSettingsFiles[0]))
	if err != nil || string(settings[copilotHarnessRuntimeKey]) != string(mustCopilotJSON(t, registration.RuntimeShimFile)) || settings["chat.agentHost.otel.enabled"] != nil {
		t.Fatal("enable changed Host-wide settings", err)
	}

}

func TestCopilotSharedRejectsExistingHTTPClientsWithoutChangingFiles(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	cfg := shared.DefaultConfig()
	cfg.Enabled = true
	cfg.Endpoint = "http://127.0.0.1:4318"
	if err := shared.SaveConfig(o.SharedReceiverConfigFile, cfg); err != nil {
		t.Fatal(err)
	}
	before := readCopilotTestFile(t, o.SharedReceiverConfigFile)
	if _, err := InstallCopilot(o); err == nil || !strings.Contains(err.Error(), "HTTP clients") {
		t.Fatal("active HTTP receiver was silently changed to TLS", err)
	}
	if !bytes.Equal(before, readCopilotTestFile(t, o.SharedReceiverConfigFile)) {
		t.Fatal("existing common receiver changed")
	}
	if _, err := os.Stat(copilotRegistrationPath(o.Home)); !os.IsNotExist(err) {
		t.Fatal("failed installation registered an incomplete producer")
	}
}

func TestCopilotSharedFailedStartupRestoresProductFilesAndDemand(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	profile := []byte("export CUSTOMER=keep\n")
	settings := []byte(`{"editor.fontSize":14}`)
	writeCopilotTestFile(t, o.CLIProfileFiles[0], profile)
	writeCopilotTestFile(t, o.VSCodeSettingsFiles[0], settings)
	o.StartSharedReceiver = func(string, string) error { return errors.New("simulated unavailable user manager") }
	if _, err := InstallCopilot(o); err == nil {
		t.Fatal("startup failure hidden")
	}
	if !bytes.Equal(profile, readCopilotTestFile(t, o.CLIProfileFiles[0])) || !bytes.Equal(settings, readCopilotTestFile(t, o.VSCodeSettingsFiles[0])) {
		t.Fatal("failure left producer settings modified")
	}
	cfg, cfgErr := shared.LoadConfig(o.SharedReceiverConfigFile)
	if cfgErr != nil || cfg.Active() || len(cfg.Consumers) != 0 {
		t.Fatal("failure left an active shared consumer", cfgErr)
	}
	if _, err := os.Stat(copilotRegistrationPath(o.Home)); !os.IsNotExist(err) {
		t.Fatal("failure left a false installed receipt")
	}
}

func TestCopilotSharedRollbackPreservesConcurrentForeignConsumerAndTLS(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	other := filepath.Join(o.Home, "other", "gtrace.json")
	writeCopilotTestFile(t, other, []byte(`{"enabled":true}`))
	o.StartSharedReceiver = func(path, executable string) error {
		if err := shared.SetConsumer(path, "another-agent", other, true); err != nil {
			return err
		}
		return errors.New("simulated Copilot startup failure")
	}
	if _, err := InstallCopilot(o); err == nil {
		t.Fatal("startup failure was hidden")
	}
	cfg, err := shared.LoadConfig(o.SharedReceiverConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := cfg.Consumers["copilot"]; exists || !cfg.Consumers["another-agent"].Enabled || !cfg.Active() || cfg.AuthToken == "" {
		t.Fatal("rollback replaced a concurrently registered foreign consumer")
	}
	if _, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile); err != nil {
		t.Fatal("rollback removed TLS material used by another consumer", err)
	}
}

func TestCopilotSharedRemoveServiceFailureClearsActivationAndRetainsRetryState(t *testing.T) {
	for _, withOther := range []bool{false, true} {
		t.Run(fmt.Sprint("other-consumer-", withOther), func(t *testing.T) {
			o := sharedCopilotTestOptions(t)
			profile := []byte("export CUSTOMER=keep\n")
			writeCopilotTestFile(t, o.CLIProfileFiles[0], profile)
			r, err := InstallCopilot(o)
			if err != nil {
				t.Fatal(err)
			}
			registration, _ := readCopilotRegistration(o.Home)
			beforeReceipt := readCopilotTestFile(t, copilotRegistrationPath(o.Home))
			beforeConfig := readCopilotTestFile(t, r.ConfigFile)
			other := filepath.Join(o.Home, "other-agent", "gtrace.json")
			otherBody := []byte(`{"enabled":true,"customer":"keep"}`)
			if withOther {
				writeCopilotTestFile(t, other, otherBody)
				if err := shared.SetConsumer(o.SharedReceiverConfigFile, "another-agent", other, true); err != nil {
					t.Fatal(err)
				}
			}
			failure := errors.New("simulated user service manager failure")
			_, err = RemoveAdapter("copilot", o.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return failure }})
			if !errors.Is(err, failure) || !strings.Contains(err.Error(), "retained for removal retry") {
				t.Fatal("removal did not report the service failure and retry state", err)
			}
			if !bytes.Equal(profile, readCopilotTestFile(t, o.CLIProfileFiles[0])) {
				t.Fatal("failed service cleanup left an owned activation block")
			}
			for _, path := range []string{registration.ActivationFile, registration.RuntimeShimFile} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("failed removal left a private ingress credential environment")
				}
			}
			if !bytes.Equal(beforeReceipt, readCopilotTestFile(t, copilotRegistrationPath(o.Home))) || !bytes.Equal(beforeConfig, readCopilotTestFile(t, r.ConfigFile)) {
				t.Fatal("failed removal lost the ownership receipt or upload configuration")
			}
			cfg, err := shared.LoadConfig(o.SharedReceiverConfigFile)
			if err != nil {
				t.Fatal(err)
			}
			if _, exists := cfg.Consumers["copilot"]; exists || cfg.Active() != withOther {
				t.Fatal("failed removal retained Copilot demand or changed another consumer")
			}
			if withOther && (!bytes.Equal(otherBody, readCopilotTestFile(t, other)) || !cfg.Consumers["another-agent"].Enabled) {
				t.Fatal("failed removal changed another agent's files or demand")
			}
			if _, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile); err != nil {
				t.Fatal("failed removal deleted common TLS material")
			}
			if _, err = RemoveAdapter("copilot", o.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }}); err != nil {
				t.Fatal("retained receipt could not complete a removal retry", err)
			}
		})
	}
}

func TestCopilotLegacyDevelopmentUpdateRequiresExplicitMigration(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	if _, err := installCopilotLegacy(o); err != nil {
		t.Fatal(err)
	}
	before := readCopilotTestFile(t, filepath.Join(o.Home, ".obs-agent-connector", "copilot", "gtrace.json"))
	o.NoConfig = true
	if _, err := InstallCopilot(o); err == nil || !strings.Contains(err.Error(), "run install copilot once") {
		t.Fatal("configuration-preserving update silently migrated collection mode", err)
	}
	if !bytes.Equal(before, readCopilotTestFile(t, filepath.Join(o.Home, ".obs-agent-connector", "copilot", "gtrace.json"))) {
		t.Fatal("migration refusal modified upload configuration")
	}
	o.NoConfig = false
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	reg, err := readCopilotRegistration(o.Home)
	if err != nil || reg.Version != 2 {
		t.Fatal("explicit migration failed", err)
	}
	backup := readCopilotTestFile(t, filepath.Join(o.Home, ".obs-agent-connector", "copilot", "legacy-gtrace.json"))
	var old map[string]any
	if json.Unmarshal(backup, &old) != nil {
		t.Fatal("legacy config backup invalid")
	}
	if _, err = os.Stat(filepath.Join(o.CopilotHome, "hooks", "obs-agent-connector.json")); !os.IsNotExist(err) {
		t.Fatal("migration left the old collector Hook")
	}
}

func mustCopilotJSON(t *testing.T, value any) []byte {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestCopilotGlobalSharedActivationMigratesWithoutChangingCustomerConfig(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	originalProfile := []byte("# customer shell\nexport CUSTOMER=keep\n")
	originalSettings := []byte("{\n // customer editor\n \"editor.fontSize\":14\n}\n")
	writeCopilotTestFile(t, o.CLIProfileFiles[0], originalProfile)
	writeCopilotTestFile(t, o.VSCodeSettingsFiles[0], originalSettings)
	r, err := InstallCopilot(o)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := readCopilotRegistration(o.Home)
	if err != nil {
		t.Fatal(err)
	}
	oldAssets := []string{filepath.Join(o.Home, ".obs-agent-connector", "copilot", "otel-env.sh"), filepath.Join(o.Home, ".obs-agent-connector", "copilot", "otel-env.ps1")}
	oldProfiles, err := prepareCopilotSharedProfiles(o.Home, runtime.GOOS, oldAssets, o.CLIProfileFiles, reg.Profiles)
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range oldProfiles {
		if err = writeCopilotBytes(profile.Path, profile.Installed, os.FileMode(profile.Mode)); err != nil {
			t.Fatal(err)
		}
	}
	baseline, remove, err := restoreCopilotSettings(readCopilotTestFile(t, o.VSCodeSettingsFiles[0]), reg.Settings[0])
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := shared.LoadConfig(o.SharedReceiverConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	oldEntry, oldBody, err := prepareCopilotSettings(o.VSCodeSettingsFiles[0], baseline, !remove, copilotRegistration{}, copilotSharedSettingsValues("https://127.0.0.1:14318/agents/copilot", true, true))
	if err != nil {
		t.Fatal(err)
	}
	writeCopilotTestFile(t, o.VSCodeSettingsFiles[0], oldBody)
	if err = removeCopilotScopedFiles(o.Home, reg); err != nil {
		t.Fatal(err)
	}
	oldEnv := copilotSharedEnvironment(cfg, "https://127.0.0.1:14318/agents/copilot", filepath.Join(filepath.Dir(o.SharedReceiverConfigFile), "tls", "ca.pem"), true)
	for i, path := range oldAssets {
		if err = writeCopilotBytes(path, renderCopilotSharedEnvironment(oldEnv, i == 1), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reg.ActivationVersion, reg.ActivationFile, reg.RuntimeShimFile = 0, "", ""
	reg.Profiles, reg.Settings, reg.EnvironmentFiles = oldProfiles, []copilotManagedSettings{oldEntry}, oldAssets
	if err = writeJSONAtomic(copilotRegistrationPath(o.Home), reg); err != nil {
		t.Fatal(err)
	}
	beforeConfig := readCopilotTestFile(t, r.ConfigFile)
	beforeProfile := readCopilotTestFile(t, o.CLIProfileFiles[0])
	o.NoConfig = true
	if _, err = InstallCopilot(o); err == nil || !strings.Contains(err.Error(), "run install copilot once") {
		t.Fatal("update silently retained global activation", err)
	}
	if !bytes.Equal(beforeProfile, readCopilotTestFile(t, o.CLIProfileFiles[0])) || !bytes.Equal(beforeConfig, readCopilotTestFile(t, r.ConfigFile)) {
		t.Fatal("refused migration changed customer configuration")
	}
	o.NoConfig = false
	if _, err = InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	next, err := readCopilotRegistration(o.Home)
	if err != nil || next.ActivationVersion != 1 || next.ActivationFile == "" || len(next.EnvironmentFiles) != 0 {
		t.Fatal("migration did not record scoped activation", err)
	}
	profile := readCopilotTestFile(t, o.CLIProfileFiles[0])
	if !bytes.HasPrefix(profile, originalProfile) || bytes.Count(profile, []byte(copilotProfileBegin)) != 1 || bytes.Contains(profile, []byte("otel-env.sh")) || bytes.Contains(profile, []byte("export OTEL_")) {
		t.Fatal("migration duplicated activation or retained a global export")
	}
	for _, path := range oldAssets {
		if _, err = os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("migration retained a global environment file", err)
		}
	}
	if !bytes.Equal(beforeConfig, readCopilotTestFile(t, r.ConfigFile)) {
		t.Fatal("activation migration changed existing upload configuration")
	}
	_, values, _, _, err := copilotJSONC(readCopilotTestFile(t, o.VSCodeSettingsFiles[0]))
	if err != nil || values["chat.agentHost.otel.enabled"] != nil || values[copilotHarnessRuntimeKey] == nil {
		t.Fatal("migration retained Host-wide activation", err)
	}
	if _, err = RemoveAdapter("copilot", o.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(originalProfile, readCopilotTestFile(t, o.CLIProfileFiles[0])) || !bytes.Equal(originalSettings, readCopilotTestFile(t, o.VSCodeSettingsFiles[0])) {
		t.Fatal("remove lost the original shell or editor configuration")
	}
}

func TestCopilotScopedProfilePowerShellDoesNotMutateParentEnvironment(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, "profile.ps1")
	entries, err := prepareCopilotScopedProfiles(home, "windows", `C:\User's Files\connector.exe`, `C:\User's Files\activation.json`, `C:\User's Files\copilot.exe`, []string{profile}, nil)
	if err != nil || len(entries) != 1 {
		t.Fatal(err)
	}
	block := string(entries[0].Block)
	if strings.Contains(block, "$env:") || strings.Contains(block, "otel-env.ps1") || !strings.Contains(block, "internal copilot-launch") || !strings.Contains(block, "User''s Files") || !strings.Contains(block, "@args") {
		t.Fatal("PowerShell profile did not use the scoped child launcher")
	}
}

func TestCopilotSharedLockedShimRetainsReceiptAndClearsFutureActivation(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	original := []byte("# customer profile\n")
	writeCopilotTestFile(t, o.CLIProfileFiles[0], original)
	r, err := InstallCopilot(o)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := readCopilotRegistration(o.Home)
	if err != nil {
		t.Fatal(err)
	}
	beforeReceipt, beforeConfig := readCopilotTestFile(t, copilotRegistrationPath(o.Home)), readCopilotTestFile(t, r.ConfigFile)
	// A nonempty directory produces the same cleanup-error branch as a locked
	// executable on Windows, without touching a real runtime or service manager.
	if err = os.Remove(reg.RuntimeShimFile); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(reg.RuntimeShimFile, 0700); err != nil {
		t.Fatal(err)
	}
	writeCopilotTestFile(t, filepath.Join(reg.RuntimeShimFile, "blocked"), []byte("synthetic lock fixture"))
	_, err = RemoveAdapter("copilot", o.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }})
	if err == nil || !strings.Contains(err.Error(), "close VS Code and retry") {
		t.Fatal("shim cleanup failure was hidden", err)
	}
	if !bytes.Equal(beforeReceipt, readCopilotTestFile(t, copilotRegistrationPath(o.Home))) || !bytes.Equal(beforeConfig, readCopilotTestFile(t, r.ConfigFile)) {
		t.Fatal("failed cleanup lost retry metadata")
	}
	if _, err = os.Stat(reg.ActivationFile); !os.IsNotExist(err) {
		t.Fatal("failed cleanup retained private activation")
	}
	if !bytes.Equal(original, readCopilotTestFile(t, o.CLIProfileFiles[0])) {
		t.Fatal("failed cleanup left a managed shell function")
	}
	if err = os.RemoveAll(reg.RuntimeShimFile); err != nil {
		t.Fatal(err)
	}
	if _, err = RemoveAdapter("copilot", o.Home, RemoveOptions{PurgeManaged: true, SharedReceiverReconcile: func(string, string) error { return nil }}); err != nil {
		t.Fatal("cleanup could not be retried", err)
	}
}

func TestCopilotScopedProfilePreservesAliasLoadedBeforeIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash and zsh profile test")
	}
	o := sharedCopilotTestOptions(t)
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	for _, shell := range []string{"bash", "zsh"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		script := `alias copilot='printf customer-command'; . "$1"; eval copilot`
		if shell == "bash" {
			script = "shopt -s expand_aliases; " + script
		}
		cmd := exec.Command(path, "-c", script, "scoped-alias-test", o.CLIProfileFiles[0])
		cmd.Env = []string{"HOME=" + o.Home, "PATH=/usr/bin:/bin"}
		body, err := cmd.CombinedOutput()
		if err != nil || string(body) != "customer-command" {
			t.Fatalf("%s profile broke an existing loaded alias: %q %v", shell, body, err)
		}
	}
}

func TestCopilotScopedExplicitInstallRepairsMissingActivationFromReceipt(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	reg, err := readCopilotRegistration(o.Home)
	if err != nil {
		t.Fatal(err)
	}
	if reg.CLICommand != o.CLICommand || reg.HarnessCommand != o.HarnessCommand {
		t.Fatal("receipt omitted explicit native fallback paths")
	}
	profile := readCopilotTestFile(t, o.CLIProfileFiles[0])
	if !bytes.Contains(profile, []byte("--fallback '"+o.CLICommand+"'")) {
		t.Fatal("Shell launcher omitted its explicit fallback")
	}
	if err := os.Remove(reg.ActivationFile); err != nil {
		t.Fatal(err)
	}
	o.NoConfig = true
	if _, err := InstallCopilot(o); err == nil || !strings.Contains(err.Error(), "install copilot explicitly") {
		t.Fatalf("update did not require an explicit repair: %v", err)
	}
	o.NoConfig, o.CLICommand, o.HarnessCommand = false, "", ""
	t.Setenv("COPILOT_BINARY", filepath.Join(o.Home, "unrelated-executable"))
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	cfg, err := activation.Load(reg.ActivationFile)
	if err != nil || cfg.CLI == nil || cfg.Harness == nil || cfg.CLI.Path != reg.CLICommand || cfg.Harness.Path != reg.HarnessCommand {
		t.Fatalf("explicit repair failed to retain recorded native paths: %v", err)
	}
}

func TestCopilotScopedExplicitAppSelectsMatchingDefaultEditorVariant(t *testing.T) {
	home := t.TempDir()
	app := filepath.Join(home, "Visual Studio Code - Insiders.app")
	t.Setenv("COPILOT_VSCODE_APP", app)
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	native := filepath.Join(app, "Contents", "Resources", "app", "node_modules.asar.unpacked", "@microsoft", "copilot-sdk-darwin-"+arch, "prebuilds", "darwin-"+arch, "copilot-runtime")
	writeCopilotTestFile(t, native, []byte("native fixture"))
	for _, name := range []string{"Code", "Code - Insiders"} {
		writeCopilotTestFile(t, filepath.Join(home, "Library", "Application Support", name, "User", "settings.json"), []byte("{}"))
	}
	o := CopilotOptions{CodexOptions: CodexOptions{Home: home}, GOOS: "darwin"}
	paths := copilotScopedSettingsFiles(o, home, "darwin", copilotRegistration{})
	if len(paths) != 1 || !strings.Contains(filepath.ToSlash(paths[0]), "/Code - Insiders/") {
		t.Fatalf("explicit Insiders app was paired with another editor variant: %v", paths)
	}
}
