package install

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/activation"
	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	shared "github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
)

// InstallCopilot configures the producer and registers its demand on shared
// ingress. Native OTel is the sole business-data source; no Hook is installed.
func InstallCopilot(options CopilotOptions) (CopilotResult, error) {
	name := options.Target
	if !copilottarget.Valid(name) {
		return CopilotResult{}, errors.New("a Copilot CLI or VS Code target is required")
	}
	home := options.Home
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return CopilotResult{}, err
		}
	}
	goos := options.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	options.Home, options.GOOS = home, goos
	previous, err := readCopilotRegistration(home, name)
	if err != nil {
		return CopilotResult{}, err
	}
	if err = validateCopilotActivationReceipt(home, name, previous); err != nil {
		return CopilotResult{}, err
	}

	configFile := firstInstallPath(options.ConfigFile, firstInstallPath(previous.ConfigFile, agentfiles.ConfigPath(home, name)))
	current, exists, err := readJSONObjectIfExists(configFile)
	if err != nil {
		return CopilotResult{}, fmt.Errorf("parse Copilot GTrace config: %w", err)
	}
	if options.NoConfig && (previous.Version != 2 || previous.ActivationVersion != copilotScopedActivationVersion || previous.ActivationFile == "") {
		return CopilotResult{}, fmt.Errorf("Copilot is not installed; run install %s first", name)
	}
	if options.NoConfig && !exists {
		return CopilotResult{}, errors.New("Copilot GTrace configuration is missing; reinstall the selected target to configure its upload destination")
	}
	next := current
	if !options.NoConfig {
		next, err = mergeCodexGTraceConfig(current, options.CodexOptions, exists)
		if err != nil {
			return CopilotResult{}, err
		}
	}
	if !options.NoConfig {
		attrs := objectValue(next["resourceAttributes"])
		attrs["agent_runtime"] = name
		next["resourceAttributes"] = attrs
	}
	metadata := copilotReceiverReference(next)
	receiverPath := options.SharedReceiverConfigFile
	if receiverPath == "" {
		receiverPath = firstJSONObjectString(metadata, "configFile")
	}
	if receiverPath == "" {
		receiverPath = previous.SharedReceiverConfig
	}
	if receiverPath == "" {
		// Tests and nondefault homes must not fall back to the real user's service.
		actualHome, _ := os.UserHomeDir()
		if filepath.Clean(home) != filepath.Clean(actualHome) {
			receiverPath = filepath.Join(home, ".obs-agent-connector", "receiver", "config.json")
		} else {
			receiverPath, err = (shared.Service{}).ResolvedConfigPath()
			if err != nil {
				return CopilotResult{}, err
			}
		}
	}
	receiverPath, err = filepath.Abs(receiverPath)
	if err != nil {
		return CopilotResult{}, err
	}
	unlock, err := lockCopilotManagement(receiverPath)
	if err != nil {
		return CopilotResult{}, err
	}
	defer unlock()
	// Receiver discovery above is read-only. Reject a stale plan if another
	// operation completed for this same target before this lock was acquired.
	latest, err := readCopilotRegistration(home, name)
	if err != nil {
		return CopilotResult{}, err
	}
	latestConfig, latestExists, err := readJSONObjectIfExists(configFile)
	if err != nil {
		return CopilotResult{}, err
	}
	if !reflect.DeepEqual(previous, latest) || exists != latestExists || !reflect.DeepEqual(current, latestConfig) {
		return CopilotResult{}, errors.New("Copilot target configuration changed during setup; retry the operation")
	}
	rcfg, err := shared.LoadConfig(receiverPath)
	if err != nil {
		return CopilotResult{}, err
	}
	originalReceiver := rcfg
	enabled := true
	if v, ok := next["enabled"].(bool); ok {
		enabled = v
	}
	executable := options.DestinationExecutable
	if executable == "" {
		executable, err = RuntimePath(home)
	}
	if err == nil {
		executable, err = filepath.Abs(executable)
	}
	if err != nil {
		return CopilotResult{}, err
	}
	start := options.StartSharedReceiver
	if start == nil {
		start = func(path, exe string) error { return (shared.Service{ConfigPath: path, Executable: exe}).Reconcile() }
	}
	if options.NoConfig {
		if rcfg.TLSCertFile == "" || rcfg.TLSKeyFile == "" || rcfg.AuthToken == "" {
			return CopilotResult{}, fmt.Errorf("Copilot shared TLS configuration is incomplete; run install %s explicitly", name)
		}
		caPath, _, err := prepareCopilotSharedTLS(receiverPath, name, &rcfg, false, firstJSONObjectString(metadata, "caFile"))
		if err != nil {
			return CopilotResult{}, err
		}
		transaction, err := snapshotCopilotFiles([]string{configFile, previous.ActivationFile, previous.RuntimeShimFile, copilotRegistrationPath(home, name)})
		if err != nil {
			return CopilotResult{}, err
		}
		if _, err = InstallRuntime(home, options.SourceExecutable, options.DestinationExecutable); err != nil {
			return CopilotResult{}, err
		}
		host, port, err := net.SplitHostPort(rcfg.Listen)
		if err != nil {
			return CopilotResult{}, err
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		endpoint := "https://" + net.JoinHostPort(host, port) + "/agents/" + name
		env := scopedCopilotEnvironment(copilotSharedEnvironment(rcfg, endpoint, caPath, enabled), strings.ToLower(firstJSONObjectString(next, "captureContent", "capture_content")) != "none")
		if err = refreshCopilotScopedActivation(options, home, goos, previous, env); err != nil {
			return CopilotResult{}, errors.Join(err, transaction.restore())
		}
		metadata["configFile"], metadata["caFile"], metadata["endpoint"] = receiverPath, caPath, endpoint
		if setCopilotReceiverReference(next, metadata) {
			if err = writeJSONAtomic(configFile, next); err != nil {
				return CopilotResult{}, errors.Join(err, transaction.restore())
			}
		}
		if err = shared.SetConsumer(receiverPath, name, configFile, enabled); err != nil {
			return CopilotResult{}, errors.Join(err, transaction.restore())
		}
		if err = start(receiverPath, executable); err != nil {
			err = errors.Join(err, transaction.restore())
			if restoreErr := rollbackCopilotSharedConfig(receiverPath, name, configFile, enabled, originalReceiver, rcfg, true); restoreErr != nil {
				return CopilotResult{}, fmt.Errorf("%w; restore Copilot receiver demand: %v", err, restoreErr)
			}
			return CopilotResult{}, err
		}
		result := copilotSharedResult(previous, configFile, enabled)
		result.Configured = false
		return result, nil
	}
	caPath, writes, err := prepareCopilotSharedTLS(receiverPath, name, &rcfg, true, firstJSONObjectString(metadata, "caFile"))
	if err != nil {
		return CopilotResult{}, err
	}
	tlsWrites := writes
	writes = map[string][]byte{}
	host, port, err := net.SplitHostPort(rcfg.Listen)
	if err != nil {
		return CopilotResult{}, err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if !copilotLoopbackHost(host) {
		return CopilotResult{}, errors.New("Copilot automatic installation requires a shared listener reachable through loopback")
	}
	endpoint := "https://" + net.JoinHostPort(host, port) + "/agents/" + name
	metadata["configFile"], metadata["caFile"], metadata["endpoint"] = receiverPath, caPath, endpoint
	setCopilotReceiverReference(next, metadata)
	activationFile := copilotActivationPath(home, name)
	settings := copilotScopedSettingsFiles(options, home, goos, previous)
	cliTarget, harnessTarget, err := prepareCopilotTargets(options, previous, settings)
	if err != nil {
		return CopilotResult{}, err
	}
	shimFile := ""
	if harnessTarget != nil {
		shimFile = copilotRuntimeShimPath(home, goos, name)
	}
	var profiles []copilotManagedProfile
	if cliTarget != nil {
		profiles, err = prepareCopilotScopedProfiles(home, goos, executable, activationFile, cliTarget.Path, options.CLIProfileFiles, previous.Profiles)
		if err != nil {
			return CopilotResult{}, err
		}
	}
	capture := strings.ToLower(firstJSONObjectString(next, "captureContent", "capture_content")) != "none"
	reg := copilotRegistration{Target: name, Version: 2, ConfigFile: configFile, Executable: executable, SharedReceiverConfig: receiverPath, Profiles: profiles, ActivationVersion: copilotScopedActivationVersion, ActivationFile: activationFile, RuntimeShimFile: shimFile}
	if cliTarget != nil {
		reg.CLICommand = cliTarget.Path
	}
	if harnessTarget != nil {
		reg.HarnessCommand = harnessTarget.Path
	}

	productWrites := map[string][]byte{}
	var productDeletes []string
	selected := map[string]bool{}
	for _, path := range settings {
		selected[filepath.Clean(path)] = true
	}
	allSettings := append([]string(nil), settings...)
	for _, old := range previous.Settings {
		if !selected[filepath.Clean(old.Path)] {
			allSettings = append(allSettings, old.Path)
		}
	}
	for _, path := range allSettings {
		body, readErr := os.ReadFile(path)
		if readErr != nil && !os.IsNotExist(readErr) {
			return CopilotResult{}, readErr
		}
		shim := ""
		if selected[filepath.Clean(path)] {
			shim = shimFile
		}
		entry, nextBody, prepareErr := prepareCopilotScopedSettings(path, body, readErr == nil, previous, shim)
		if prepareErr != nil {
			return CopilotResult{}, prepareErr
		}
		if len(entry.Keys) > 0 {
			reg.Settings = append(reg.Settings, entry)
		}
		if len(entry.Keys) == 0 && !entry.OriginalExists && len(bytes.TrimSpace(nextBody)) == 0 {
			productDeletes = append(productDeletes, path)
		} else {
			productWrites[path] = nextBody
		}
	}
	if harnessTarget != nil && len(reg.Settings) == 0 {
		harnessTarget = nil
		shimFile = ""
		reg.RuntimeShimFile = ""
		reg.HarnessCommand = ""
		if cliTarget == nil {
			return CopilotResult{}, errors.New("the Copilot Harness runtime setting was changed by the customer; automatic activation was not overwritten")
		}
	}
	env := scopedCopilotEnvironment(copilotSharedEnvironment(rcfg, endpoint, caPath, enabled), capture)
	activationConfig := activation.Config{Target: name, Version: activation.SchemaVersion, CLI: cliTarget, Harness: harnessTarget, Environment: env}
	activationBody, err := json.MarshalIndent(activationConfig, "", "  ")
	if err != nil {
		return CopilotResult{}, err
	}
	writes[activationFile] = append(activationBody, '\n')
	// Capture only explicit managed/product files. User transcript and source
	// telemetry files are never read, removed, or placed into the transaction.
	paths := append([]string{configFile, copilotRegistrationPath(home, name), shimFile}, productDeletes...)
	for path := range writes {
		paths = append(paths, path)
	}
	for path := range productWrites {
		paths = append(paths, path)
	}
	for _, p := range profiles {
		paths = append(paths, p.Path)
	}
	for _, old := range previous.Profiles {
		paths = append(paths, old.Path)
	}
	for _, old := range previous.Settings {
		paths = append(paths, old.Path)
	}
	paths = append(paths, previous.ActivationFile, previous.RuntimeShimFile)
	transaction, err := snapshotCopilotFiles(paths)
	if err != nil {
		return CopilotResult{}, err
	}
	receiverChanged, consumerRegistered := false, false
	rollback := func(cause error) (CopilotResult, error) {
		if receiverChanged {
			if restoreErr := rollbackCopilotSharedConfig(receiverPath, name, configFile, enabled, originalReceiver, rcfg, consumerRegistered); restoreErr != nil {
				cause = fmt.Errorf("%w; restore Copilot receiver demand: %v", cause, restoreErr)
			}
		}
		if restoreErr := transaction.restore(); restoreErr != nil {
			return CopilotResult{}, fmt.Errorf("%w; restore Copilot files: %v", cause, restoreErr)
		}
		return CopilotResult{}, cause
	}
	if _, err = InstallRuntime(home, options.SourceExecutable, options.DestinationExecutable); err != nil {
		return rollback(err)
	}
	if shimFile != "" {
		if err = copyExecutable(executable, shimFile); err != nil {
			return rollback(err)
		}
	}
	if cliTarget == nil {
		if err = removeCopilotProfiles(previous.Profiles); err != nil {
			return rollback(err)
		}
	}
	if previous.RuntimeShimFile != "" && shimFile == "" {
		if err = os.Remove(previous.RuntimeShimFile); err != nil && !os.IsNotExist(err) {
			return rollback(err)
		}
	}
	for path, body := range writes {
		if err = writeCopilotBytes(path, body, 0600); err != nil {
			return rollback(err)
		}
	}
	if err = shared.UpdateConfig(receiverPath, func(current *shared.Config) error {
		if current.Listen != originalReceiver.Listen || current.AuthToken != originalReceiver.AuthToken || current.TLSCertFile != originalReceiver.TLSCertFile || current.TLSKeyFile != originalReceiver.TLSKeyFile {
			return errors.New("shared receiver ingress changed during Copilot installation; retry the operation")
		}
		if current.TLSCertFile == "" && copilotHasForeignDemand(*current, name) {
			return errors.New("another shared receiver client was enabled during Copilot installation; migrate its HTTP endpoint before retrying")
		}
		if len(tlsWrites) > 0 && originalReceiver.TLSCertFile != "" {
			// Revalidate renewal under the same lock as common configuration
			// updates. A concurrent renewal can make these writes unnecessary.
			_, tlsWrites, err = prepareCopilotSharedTLS(receiverPath, name, current, true, caPath)
			if err != nil {
				return err
			}
		}
		for path, body := range tlsWrites {
			if err := writeCopilotBytes(path, body, 0600); err != nil {
				return err
			}
		}
		current.AuthToken, current.TLSCertFile, current.TLSKeyFile = rcfg.AuthToken, rcfg.TLSCertFile, rcfg.TLSKeyFile
		return nil
	}); err != nil {
		return rollback(err)
	}
	receiverChanged = true
	if err = writeJSONAtomic(configFile, next); err != nil {
		return rollback(err)
	}
	if err = writeJSONAtomic(copilotRegistrationPath(home, name), reg); err != nil {
		return rollback(err)
	}
	for _, path := range productDeletes {
		if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
			return rollback(err)
		}
	}
	for path, body := range productWrites {
		if err = writeCopilotSettingsBytes(path, body); err != nil {
			return rollback(err)
		}
	}
	for _, p := range profiles {
		if err = writeCopilotBytes(p.Path, p.Installed, os.FileMode(p.Mode)); err != nil {
			return rollback(err)
		}
	}
	for i := range reg.Settings {
		for key, value := range reg.Settings[i].Keys {
			value.Before = nil
			reg.Settings[i].Keys[key] = value
		}
	}
	for i := range reg.Profiles {
		reg.Profiles[i].BeforeBlock = nil
	}
	if err = writeJSONAtomic(copilotRegistrationPath(home, name), reg); err != nil {
		return rollback(err)
	}
	if err = shared.SetConsumer(receiverPath, name, configFile, enabled); err != nil {
		return rollback(err)
	}
	consumerRegistered = true
	if err = start(receiverPath, executable); err != nil {
		return rollback(fmt.Errorf("start shared Copilot ingress: %w", err))
	}
	return copilotSharedResult(reg, configFile, enabled), nil
}

func copilotSharedResult(reg copilotRegistration, configFile string, started bool) CopilotResult {
	r := CopilotResult{Target: reg.Target, Executable: reg.Executable, ConfigFile: configFile, CLIActivationFile: reg.ActivationFile, ReceiverStarted: started, Configured: true}
	if cfg, err := activation.Load(reg.ActivationFile); err == nil {
		if cfg.CLI != nil {
			r.CLICommand = cfg.CLI.Path
		}
		if cfg.Harness != nil && reg.RuntimeShimFile != "" && len(reg.Settings) > 0 {
			r.HarnessCommand = cfg.Harness.Path
		}
	}

	for _, p := range reg.Profiles {
		r.CLIProfileFiles = append(r.CLIProfileFiles, p.Path)
	}
	for _, s := range reg.Settings {
		r.VSCodeSettingsFiles = append(r.VSCodeSettingsFiles, s.Path)
	}
	return r
}

func copilotHasForeignDemand(cfg shared.Config, target string) bool {
	if cfg.Enabled {
		return true
	}
	for name, consumer := range cfg.Consumers {
		if name != target && consumer.Enabled {
			return true
		}
	}
	return false
}

func copilotRegistrationStillCurrent(home string, registration copilotRegistration) error {
	current, err := readCopilotRegistration(home, registration.Target)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, registration) {
		return errors.New("Copilot registration changed during setup; retry the operation")
	}
	return nil
}

// The service manager resolves existing configuration paths, so aliases such
// as /var and /private/var can legitimately identify the same owned files.
func copilotSameFilePath(left, right string) bool {
	if filepath.Clean(left) == filepath.Clean(right) {
		return true
	}
	a, err := os.Stat(left)
	if err != nil {
		return false
	}
	b, err := os.Stat(right)
	return err == nil && os.SameFile(a, b)
}

// Restore only this installation's fields. Another consumer may have started
// using the new HTTPS listener meanwhile; retain that listener in that case.
// Small generated TLS files are deliberately retained rather than deleting
// certificate material that another consumer could now depend on.
func rollbackCopilotSharedConfig(path, target, configFile string, enabled bool, before, installed shared.Config, registered bool) error {
	return shared.UpdateConfig(path, func(current *shared.Config) error {
		if registered {
			consumer, exists := current.Consumers[target]
			if !exists || consumer.ConfigFile != configFile || consumer.Enabled != enabled {
				return errors.New("Copilot receiver registration changed concurrently; newer configuration was preserved")
			}
			if old, ok := before.Consumers[target]; ok {
				current.Consumers[target] = old
			} else {
				delete(current.Consumers, target)
			}
		}
		foreignChanged := current.Enabled != before.Enabled
		for name, consumer := range current.Consumers {
			old, existed := before.Consumers[name]
			if name != target && (!existed || old.Enabled != consumer.Enabled || old.ConfigFile != consumer.ConfigFile) {
				foreignChanged = true
			}
		}
		if !foreignChanged && current.Listen == installed.Listen && current.AuthToken == installed.AuthToken && current.TLSCertFile == installed.TLSCertFile && current.TLSKeyFile == installed.TLSKeyFile {
			current.AuthToken, current.TLSCertFile, current.TLSKeyFile = before.AuthToken, before.TLSCertFile, before.TLSKeyFile
		}
		return nil
	})
}

func prepareCopilotSharedTLS(configPath, target string, c *shared.Config, renewOwned bool, explicitCA ...string) (string, map[string][]byte, error) {
	writes := map[string][]byte{}
	activeOther := c.Enabled
	for name, consumer := range c.Consumers {
		if name != target && consumer.Enabled {
			activeOther = true
		}
	}
	if activeOther && c.TLSCertFile == "" {
		return "", nil, errors.New("the shared receiver already serves HTTP clients; migrate those clients to HTTPS before installing Copilot")
	}
	if c.AuthToken == "" {
		if activeOther {
			return "", nil, errors.New("the active shared receiver has no ingress authentication; configure a receiver token before installing Copilot")
		}
		var token [32]byte
		if _, err := rand.Read(token[:]); err != nil {
			return "", nil, err
		}
		c.AuthToken = hex.EncodeToString(token[:])
	}
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return "", nil, err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if c.TLSCertFile != "" {
		pair, err := tls.LoadX509KeyPair(c.TLSCertFile, c.TLSKeyFile)
		if err != nil {
			return "", nil, errors.New("shared receiver TLS certificate and key are invalid")
		}
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil || leaf.VerifyHostname(host) != nil {
			return "", nil, errors.New("shared receiver certificate does not cover its local Copilot endpoint")
		}
		now := time.Now()
		if now.Before(leaf.NotBefore) {
			return "", nil, errors.New("shared receiver TLS certificate is not currently valid")
		}
		if now.After(leaf.NotAfter) {
			if !renewOwned {
				return "", nil, fmt.Errorf("shared receiver TLS certificate expired; run install %s explicitly to renew owned TLS, or replace customer-managed TLS", target)
			}
			return renewCopilotOwnedSharedLeaf(configPath, *c, leaf, host, explicitCA...)
		}
		ca := filepath.Join(filepath.Dir(configPath), "tls", "ca.pem")
		if !copilotSameFilePath(c.TLSCertFile, filepath.Join(filepath.Dir(configPath), "tls", "server.pem")) || !copilotSameFilePath(c.TLSKeyFile, filepath.Join(filepath.Dir(configPath), "tls", "server-key.pem")) {
			ca = ""
			if len(explicitCA) > 0 {
				ca = explicitCA[0]
			}
			if ca == "" {
				return "", nil, errors.New("custom shared receiver TLS requires an explicit client CA in Copilot receiver.caFile; a server leaf certificate is not assumed to be a CA")
			}
		}
		caBody, err := os.ReadFile(ca)
		if err != nil {
			return "", nil, errors.New("shared receiver certificate trust file is unavailable")
		}
		roots := x509.NewCertPool()
		for len(caBody) > 0 {
			block, rest := pem.Decode(caBody)
			if block == nil {
				break
			}
			caBody = rest
			if certificate, parseErr := x509.ParseCertificate(block.Bytes); block.Type == "CERTIFICATE" && parseErr == nil && certificate.IsCA {
				roots.AddCert(certificate)
			}
		}
		intermediates := x509.NewCertPool()
		for _, body := range pair.Certificate[1:] {
			if certificate, parseErr := x509.ParseCertificate(body); parseErr == nil {
				intermediates.AddCert(certificate)
			}
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: host}); err != nil {
			return "", nil, errors.New("shared receiver TLS cannot be verified using its configured client CA")
		}
		return ca, writes, nil
	}
	dir := filepath.Join(filepath.Dir(configPath), "tls")
	paths := map[string]string{"caFile": filepath.Join(dir, "ca.pem"), "certFile": filepath.Join(dir, "server.pem"), "keyFile": filepath.Join(dir, "server-key.pem")}
	writes, err = newCopilotCertificates(paths, filepath.Join(dir, "ca-key.pem"))
	if err != nil {
		return "", nil, err
	}
	c.TLSCertFile = paths["certFile"]
	c.TLSKeyFile = paths["keyFile"]
	return paths["caFile"], writes, nil
}

func copilotSharedEnvironment(cfg shared.Config, endpoint, ca string, enabled bool) map[string]string {
	values := map[string]string{"COPILOT_OTEL_ENABLED": fmt.Sprint(enabled), "COPILOT_OTEL_EXPORTER_TYPE": "otlp-http", "COPILOT_OTEL_FILE_EXPORTER_PATH": "", "OTEL_EXPORTER_OTLP_ENDPOINT": endpoint, "OTEL_EXPORTER_OTLP_PROTOCOL": "http/json", "OTEL_EXPORTER_OTLP_CERTIFICATE": ca, "OTEL_EXPORTER_OTLP_HEADERS": "Authorization=Bearer%20" + cfg.AuthToken}
	return values
}

func copilotStandardOTelKeys() []string {
	keys := []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_CERTIFICATE", "OTEL_EXPORTER_OTLP_HEADERS"}
	for _, signal := range []string{"TRACES", "METRICS", "LOGS"} {
		for _, setting := range []string{"ENDPOINT", "PROTOCOL", "CERTIFICATE", "HEADERS"} {
			keys = append(keys, "OTEL_EXPORTER_OTLP_"+signal+"_"+setting)
		}
	}
	return keys
}

type copilotFileSnapshot struct {
	path   string
	body   []byte
	exists bool
	mode   os.FileMode
}
type copilotFileTransaction []copilotFileSnapshot

func snapshotCopilotFiles(paths []string) (copilotFileTransaction, error) {
	seen := map[string]bool{}
	var snapshots copilotFileTransaction
	for _, path := range paths {
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		info, err := os.Stat(path)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if err == nil && info.IsDir() {
			return nil, fmt.Errorf("managed Copilot path is a directory: %s", path)
		}
		body, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		snapshot := copilotFileSnapshot{path: path, body: body, exists: err == nil, mode: 0600}
		if info != nil {
			snapshot.mode = info.Mode().Perm()
		}
		snapshots = append(snapshots, snapshot)
	}
	return snapshots, nil
}
func (t copilotFileTransaction) restore() error {
	var errs []error
	for _, s := range t {
		if s.exists {
			if err := writeCopilotBytes(s.path, s.body, s.mode); err != nil {
				errs = append(errs, err)
			}
		} else if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ReconcileCopilotShared changes only still-owned native settings and the
// consumer's demand; it never starts a Copilot-specific receiver process.
func reconcileCopilotShared(home string, registration copilotRegistration, reconcile ...func(string, string) error) error {
	name := registration.Target
	if registration.ActivationVersion != copilotScopedActivationVersion || registration.ActivationFile == "" {
		return fmt.Errorf("Copilot activation is incomplete; run install %s", name)
	}
	config, _, err := readJSONObjectIfExists(registration.ConfigFile)
	if err != nil {
		return err
	}
	enabled := true
	if value, ok := config["enabled"].(bool); ok {
		enabled = value
	}
	rcfg, err := shared.LoadConfig(registration.SharedReceiverConfig)
	if err != nil {
		return err
	}
	metadata := copilotReceiverReference(config)
	ca := firstJSONObjectString(metadata, "caFile")
	if enabled {
		if rcfg.TLSCertFile == "" || rcfg.TLSKeyFile == "" || rcfg.AuthToken == "" {
			return errors.New("Copilot requires HTTPS and an ingress token on the shared receiver")
		}
		var pending map[string][]byte
		ca, pending, err = prepareCopilotSharedTLS(registration.SharedReceiverConfig, name, &rcfg, false, ca)
		if err != nil {
			return err
		}
		if len(pending) != 0 {
			return errors.New("configure shared receiver TLS before enabling Copilot")
		}
	}
	host, port, err := net.SplitHostPort(rcfg.Listen)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if !copilotLoopbackHost(host) || ca == "" {
		return fmt.Errorf("Copilot shared ingress requires a local endpoint and client CA; reinstall %s", name)
	}
	endpoint := "https://" + net.JoinHostPort(host, port) + "/agents/" + name
	environment := scopedCopilotEnvironment(copilotSharedEnvironment(rcfg, endpoint, ca, enabled), strings.ToLower(firstJSONObjectString(config, "captureContent", "capture_content")) != "none")
	metadata["configFile"], metadata["endpoint"], metadata["caFile"] = registration.SharedReceiverConfig, endpoint, ca
	if setCopilotReceiverReference(config, metadata) {
		if err := writeJSONAtomic(registration.ConfigFile, config); err != nil {
			return err
		}
	}
	values := map[string]json.RawMessage{}
	if registration.RuntimeShimFile != "" {
		values[copilotHarnessRuntimeKey], _ = json.Marshal(registration.RuntimeShimFile)
	}
	for i, entry := range registration.Settings {
		body, err := os.ReadFile(entry.Path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		_, current, _, _, err := copilotJSONC(body)
		if err != nil {
			return err
		}
		baseline, remove, restoreErr := restoreCopilotSettings(body, entry)
		if restoreErr != nil {
			return restoreErr
		}
		entry.Original, entry.OriginalExists = baseline, !remove
		replacements := map[string]*json.RawMessage{}
		for key, value := range values {
			owned, ok := entry.Keys[key]
			if !ok || !copilotOwnsSetting(current[key], owned) {
				continue
			}
			v := value
			replacements[key] = &v
			owned.Installed = value
			owned.Before = nil
			entry.Keys[key] = owned
		}
		next, err := patchCopilotJSONC(body, replacements)
		if err != nil {
			return err
		}
		entry.Installed = next
		registration.Settings[i] = entry
		if err = writeCopilotSettingsBytes(entry.Path, next); err != nil {
			return err
		}
	}
	activationConfig, err := activation.Load(registration.ActivationFile)
	if err != nil {
		return err
	}
	activationConfig.Environment = environment
	if err = writeCopilotScopedActivation(registration.ActivationFile, activationConfig); err != nil {
		return err
	}
	if err = writeJSONAtomic(copilotRegistrationPath(home, registration.Target), registration); err != nil {
		return err
	}
	if err = shared.SetConsumer(registration.SharedReceiverConfig, registration.Target, registration.ConfigFile, enabled); err != nil {
		return err
	}
	if len(reconcile) > 0 && reconcile[0] != nil {
		return reconcile[0](registration.SharedReceiverConfig, registration.Executable)
	}
	return (shared.Service{ConfigPath: registration.SharedReceiverConfig, Executable: registration.Executable}).Reconcile()
}

// SyncCopilotSharedReceiver refreshes only connector-owned ingress activation
// after a shared listener, token, or TLS configuration change. The caller owns
// service reconciliation; this helper does not launch a process.
func SyncCopilotSharedReceiver(home, name, configFile, receiverConfigPath string) error {
	unlock, err := lockCopilotManagement(receiverConfigPath)
	if err != nil {
		return err
	}
	defer unlock()
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	registration, err := readCopilotRegistration(home, name)
	if err != nil {
		return err
	}
	if registration.Version != 2 || !copilotSameFilePath(registration.ConfigFile, configFile) || !copilotSameFilePath(registration.SharedReceiverConfig, receiverConfigPath) {
		return errors.New("Copilot shared receiver registration does not match this configuration")
	}
	cfg, err := shared.LoadConfig(receiverConfigPath)
	if err != nil {
		return err
	}
	if cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" || cfg.AuthToken == "" {
		return errors.New("Copilot requires HTTPS and an ingress token on the shared receiver")
	}
	config, _, err := readJSONObjectIfExists(configFile)
	if err != nil {
		return err
	}
	metadata := copilotReceiverReference(config)
	ca, writes, err := prepareCopilotSharedTLS(receiverConfigPath, name, &cfg, false, firstJSONObjectString(metadata, "caFile"))
	if err != nil {
		return err
	}
	if len(writes) != 0 {
		return errors.New("Copilot receiver TLS must be configured before activation can be refreshed")
	}
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if !copilotLoopbackHost(host) {
		return errors.New("Copilot automatic activation requires a loopback receiver address")
	}
	metadata["configFile"] = receiverConfigPath
	metadata["caFile"] = ca
	metadata["endpoint"] = "https://" + net.JoinHostPort(host, port) + "/agents/" + name
	setCopilotReceiverReference(config, metadata)
	if err := writeJSONAtomic(configFile, config); err != nil {
		return err
	}
	return reconcileCopilotShared(home, registration, func(string, string) error { return nil })
}

func removeCopilotShared(home string, registration copilotRegistration, options RemoveOptions) (RemoveResult, error) {
	unlock, err := lockCopilotManagement(registration.SharedReceiverConfig)
	if err != nil {
		return RemoveResult{}, err
	}
	defer unlock()
	if err := copilotRegistrationStillCurrent(home, registration); err != nil {
		return RemoveResult{}, err
	}
	if err := shared.SetConsumer(registration.SharedReceiverConfig, registration.Target, "", false); err != nil {
		return RemoveResult{}, err
	}
	reconcile := options.SharedReceiverReconcile
	if reconcile == nil {
		reconcile = func(path, executable string) error {
			return (shared.Service{ConfigPath: path, Executable: executable}).Reconcile()
		}
	}
	if err := reconcile(registration.SharedReceiverConfig, registration.Executable); err != nil {
		cleanupErr := removeCopilotSharedActivation(home, registration)
		return RemoveResult{Adapter: registration.Target, ConfigFile: registration.ConfigFile}, errors.Join(
			fmt.Errorf("shared receiver reconciliation failed; Copilot registration and GTrace config were retained for removal retry: %w", err),
			cleanupErr,
		)
	}
	if err := removeCopilotSharedActivation(home, registration); err != nil {
		return RemoveResult{Adapter: registration.Target, ConfigFile: registration.ConfigFile}, err
	}
	result, err := removeCopilotSettings(home, registration, options)
	if err != nil {
		return result, err
	}
	return result, nil
}

// Stop failures must not leave future shells launching managed telemetry.
// Keep the receipt and product settings so removal can be retried without
// guessing ownership. Already running processes retain their own environment.
func removeCopilotSharedActivation(home string, registration copilotRegistration) error {
	var failures []error
	for _, profile := range registration.Profiles {
		if err := removeCopilotProfiles([]copilotManagedProfile{profile}); err != nil {
			failures = append(failures, fmt.Errorf("remove Copilot shell activation: %w", err))
		}
	}
	if err := removeCopilotScopedFiles(home, registration); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}
