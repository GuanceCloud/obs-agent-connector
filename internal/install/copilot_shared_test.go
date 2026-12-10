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

	shared "github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
)

func sharedCopilotTestOptions(t *testing.T) CopilotOptions {
	t.Helper()
	o := copilotTestOptions(t)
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
	profile := []byte("# customer profile\nalias copilot='customer-command'\n")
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
	if reg.Version != 2 || reg.SharedReceiverConfig != o.SharedReceiverConfigFile || len(reg.EnvironmentFiles) != 2 {
		t.Fatal("shared registration incomplete")
	}
	gotProfile := readCopilotTestFile(t, o.CLIProfileFiles[0])
	if !bytes.HasPrefix(gotProfile, profile) || bytes.Contains(gotProfile, []byte(cfg.AuthToken)) || bytes.Contains(gotProfile, []byte("copilot()")) {
		t.Fatal("Shell command or private ingress secret was changed")
	}
	for _, path := range reg.EnvironmentFiles {
		body := readCopilotTestFile(t, path)
		if !bytes.Contains(body, []byte("/agents/copilot")) || !bytes.Contains(body, []byte("OTEL_EXPORTER_OTLP_CERTIFICATE")) || !bytes.Contains(body, []byte("NODE_EXTRA_CA_CERTS")) || !bytes.Contains(body, []byte(cfg.AuthToken)) || bytes.Contains(body, []byte("fixture-token")) {
			t.Fatal("private environment omitted native OTLP settings or leaked upload credentials")
		}
		info, _ := os.Stat(path)
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Fatal("ingress token environment file is not private")
		}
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
	if string(values["github.copilot.chat.otel.enabled"]) != "false" || values["chat.agentHost.otel.headers"] != nil || string(values["chat.agentHost.otel.exporterType"]) != "\"otlp-http\"" {
		t.Fatal("legacy Local settings or an ineffective headers setting were changed")
	}
	if string(values["chat.agentHost.otel.otlpEndpoint"]) != `"https://127.0.0.1:14318/agents/copilot/v1/traces"` {
		t.Fatal("Harness endpoint omitted its complete trace route")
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
	paths = append(paths, reg.EnvironmentFiles...)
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

func TestCopilotSharedRejectsCustomerOTelEnvironmentBeforeWriting(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://customer-collector.invalid")
	if _, err := InstallCopilot(o); err == nil || !strings.Contains(err.Error(), "existing OTEL_EXPORTER_OTLP_ENDPOINT") {
		t.Fatal("customer endpoint was silently redirected", err)
	}
	if _, err := os.Stat(o.SharedReceiverConfigFile); !os.IsNotExist(err) {
		t.Fatal("conflicting environment changed shared configuration")
	}
	if _, err := os.Stat(copilotRegistrationPath(o.Home)); !os.IsNotExist(err) {
		t.Fatal("conflicting environment left an installed receipt")
	}
}

func TestCopilotSharedPreservesCustomerNodeTrustByRejectingConflict(t *testing.T) {
	o := sharedCopilotTestOptions(t)
	customerCA := filepath.Join(o.Home, "customer-node-ca.pem")
	before := []byte("customer trust bundle; must not be overwritten\n")
	writeCopilotTestFile(t, customerCA, before)
	t.Setenv("NODE_EXTRA_CA_CERTS", customerCA)
	if _, err := InstallCopilot(o); err == nil || !strings.Contains(err.Error(), "existing NODE_EXTRA_CA_CERTS") {
		t.Fatal("customer Node trust was silently replaced", err)
	}
	if os.Getenv("NODE_EXTRA_CA_CERTS") != customerCA || !bytes.Equal(before, readCopilotTestFile(t, customerCA)) {
		t.Fatal("installation changed the customer Node trust environment or bundle")
	}
	if _, err := os.Stat(copilotRegistrationPath(o.Home)); !os.IsNotExist(err) {
		t.Fatal("conflicting Node trust left an installed receipt")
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

func TestCopilotSharedShellSourceKeepsOriginalCommandAndNativeSettings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell source test")
	}
	o := sharedCopilotTestOptions(t)
	writeCopilotTestFile(t, o.CLIProfileFiles[0], []byte("copilot() { printf '%s' 'customer-function'; }\n"))
	if _, err := InstallCopilot(o); err != nil {
		t.Fatal(err)
	}
	// This shell only sources the fixture profile and prints static values. It
	// never executes Copilot, a model, or a service manager.
	cmd := exec.Command("/bin/sh", "-c", ". \"$1\"; copilot; printf '\\n%s\\n%s\\n%s\\n' \"$COPILOT_OTEL_EXPORTER_TYPE\" \"$OTEL_EXPORTER_OTLP_ENDPOINT\" \"$OTEL_EXPORTER_OTLP_PROTOCOL\"", "copilot-env-test", o.CLIProfileFiles[0])
	cmd.Env = []string{"HOME=" + o.Home, "PATH=/usr/bin:/bin"}
	body, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("source private env: %v", err)
	}
	want := "customer-function\notlp-http\nhttps://127.0.0.1:14318/agents/copilot\nhttp/json\n"
	if string(body) != want {
		t.Fatal("profile did not preserve the original command and native exporter settings")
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
	settings = bytes.Replace(settings, []byte(`"chat.agentHost.otel.captureContent": true`), []byte(`"chat.agentHost.otel.captureContent": false`), 1)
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
	if !bytes.Contains(values["chat.agentHost.otel.otlpEndpoint"], []byte(":24320/agents/copilot")) || string(values["chat.agentHost.otel.captureContent"]) != "false" {
		t.Fatal("ingress refresh lost a user setting override or retained the old endpoint")
	}
	for _, path := range reg.EnvironmentFiles {
		body := readCopilotTestFile(t, path)
		if !bytes.Contains(body, []byte(cfg.AuthToken)) || !bytes.Contains(body, []byte(":24320/agents/copilot")) {
			t.Fatal("private exporter environment retained stale ingress settings")
		}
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
	for _, path := range registration.EnvironmentFiles {
		body := readCopilotTestFile(t, path)
		if !bytes.Contains(body, []byte(":24321/agents/copilot")) || !bytes.Contains(body, []byte("new-ingress-token-after-disabled-port-change")) || !bytes.Contains(body, []byte("true")) {
			t.Fatal("enable retained a stale private exporter environment")
		}
	}
	_, settings, _, _, err := copilotJSONC(readCopilotTestFile(t, o.VSCodeSettingsFiles[0]))
	if err != nil || !bytes.Contains(settings["chat.agentHost.otel.otlpEndpoint"], []byte(":24321/agents/copilot")) || string(settings["chat.agentHost.otel.enabled"]) != "true" {
		t.Fatal("enable retained a stale Harness endpoint", err)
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
			for _, path := range registration.EnvironmentFiles {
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
