package receiver

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"
)

const serviceOwner = "obs-agent-connector-receiver"

// Service manages one receiver per operating-system user. Its configuration is
// independent of Agent installation and may live outside the default directory.
type Service struct {
	ConfigPath  string
	Executable  string
	platform    string
	homeDir     string
	userID      string
	runner      func(string, ...string) ([]byte, error)
	ready       func(Config) error
	listenCheck func(string) error
}

type ServiceStatus struct {
	ConfigPath string `json:"config_path"`
	Manager    string `json:"manager"`
	Enabled    bool   `json:"enabled"`
	Installed  bool   `json:"installed"`
	Running    bool   `json:"running"`
}

type serviceDefinition struct {
	Owner           string `json:"owner"`
	ConfigPath      string `json:"config_path"`
	ConnectorConfig string `json:"connector_config,omitempty"`
	Executable      string `json:"executable"`
	ExecutableHash  string `json:"executable_sha256"`
	Platform        string `json:"platform"`
	DefinitionHash  string `json:"definition_sha256"`
	DefinitionPath  string `json:"definition_path"`
	Paused          bool   `json:"paused,omitempty"`
}

type servicePaths struct {
	config, connectorConfig, executable, home, platform, id, definition, owner, lock string
}

// Reconcile installs and starts an enabled receiver using the user's service
// manager. Disabled or absent configurations do not create a service.
func (s Service) Reconcile() error {
	p, err := s.paths()
	if err != nil {
		return err
	}
	if !fileExists(p.config) && !fileExists(p.owner) && !fileExists(p.definition) {
		return nil
	}
	lock, err := lockService(p.lock)
	if err != nil {
		return err
	}
	defer lock.Close()
	cfg, err := LoadConfig(p.config)
	if err != nil {
		return err
	}
	if !cfg.Active() {
		return s.stopLocked(p)
	}
	if err = cfg.ValidateFiles(); err != nil {
		return err
	}
	executableHash, err := serviceExecutableHash(p.executable)
	if err != nil {
		return fmt.Errorf("receiver executable: %w", err)
	}
	owner, err := s.checkOwner(p)
	if err != nil {
		return err
	}
	if p.platform == "windows" && (owner == nil || owner.Paused) {
		absent, probeErr := s.registrationAbsent(p)
		if probeErr != nil {
			return fmt.Errorf("verify receiver task before registration: %w", probeErr)
		}
		if !absent {
			return errors.New("receiver service name is already registered without active connector ownership")
		}
	} else if owner == nil && s.registered(p) {
		return errors.New("receiver service name is already registered without connector ownership")
	}
	definition, err := s.definition(p)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(definition)
	definitionHash := hex.EncodeToString(hash[:])
	if owner == nil || owner.Paused {
		// Check only a first start or a stopped service, before creating its
		// definition or ownership record. A healthy owned receiver already
		// occupies its address and must keep its existing fast path below.
		check := s.listenCheck
		if check == nil {
			check = checkListenAddress
		}
		if err = check(cfg.Listen); err != nil {
			return &ListenAddressError{Address: cfg.Listen, ConfigPath: p.config, Err: err}
		}
	}
	if owner != nil && !owner.Paused {
		if owner.DefinitionHash == definitionHash && fileExists(p.definition) {
			if owner.ExecutableHash == executableHash && s.probeReady(cfg, 300*time.Millisecond) == nil {
				if p.platform == "windows" {
					// A failed stop/restart can leave an otherwise healthy task
					// disabled. Explicit reconciliation must restore its recovery
					// schedule without replacing the running receiver instance.
					if _, err = s.run("schtasks.exe", "/Change", "/TN", p.id, "/ENABLE"); err != nil {
						return fmt.Errorf("enable receiver recovery task: %w", err)
					}
				}
				return nil
			}
			if s.registered(p) {
				// Keep the existing registration and definition. Re-registering a
				// launch agent can produce another macOS background-item notice.
				if err = s.restart(p); err != nil {
					return fmt.Errorf("restart receiver service: %w", err)
				}
				if err = s.probeReady(cfg, 5*time.Second); err != nil {
					return fmt.Errorf("receiver service restart readiness: %w", err)
				}
				// Record the new executable only after its service is ready. A
				// failed restart retains the old digest so reconciliation retries.
				owner.ExecutableHash = executableHash
				body, _ := json.MarshalIndent(owner, "", "  ")
				return writeServiceFile(p.owner, append(body, '\n'), 0600)
			}
		}
		if err = s.unload(p); err != nil {
			return err
		}
	}
	if err = writeServiceFile(p.definition, definition, 0600); err != nil {
		return err
	}
	record := serviceDefinition{Owner: serviceOwner, ConfigPath: p.config, ConnectorConfig: p.connectorConfig, Executable: p.executable, ExecutableHash: executableHash, Platform: p.platform, DefinitionHash: definitionHash, DefinitionPath: p.definition}
	body, _ := json.MarshalIndent(record, "", "  ")
	relocating := owner != nil && owner.Executable != p.executable
	if !relocating {
		if err = writeServiceFile(p.owner, append(body, '\n'), 0600); err != nil {
			return err
		}
	}
	if err = s.load(p); err != nil {
		return s.failedStart(p, record, err, relocating)
	}
	if err = s.probeReady(cfg, 5*time.Second); err != nil {
		return s.failedStart(p, record, err, relocating)
	}
	if relocating {
		// A dormant owner's previous executable remains authoritative until
		// the new task is ready. Failed relocation can safely retry either path.
		if err = writeServiceFile(p.owner, append(body, '\n'), 0600); err != nil {
			return s.failedStart(p, record, err, true)
		}
	}
	return nil
}

// Hash only during service reconciliation, never on the telemetry request path.
// Reject non-regular files before opening so an invalid executable cannot block
// reconciliation on a pipe or replace a healthy service without a known digest.
func serviceExecutableHash(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("receiver executable is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, err = io.Copy(hash, f)
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// Stop unregisters the managed service and stops it, preserving configuration.
// Installers use it before replacing the executable, including on Windows.
func (s Service) Stop() error {
	p, err := s.paths()
	if err != nil {
		return err
	}
	if !fileExists(p.owner) && !fileExists(p.definition) {
		return nil
	}
	lock, err := lockService(p.lock)
	if err != nil {
		return err
	}
	defer lock.Close()
	return s.stopLocked(p)
}

func (s Service) stopLocked(p servicePaths) error {
	owner, err := s.checkOwner(p)
	if err != nil {
		return err
	}
	if owner == nil {
		return nil
	}
	if owner.Paused && owner.Executable != p.executable {
		// checkOwner verified that no definition or registered task exists.
		// An inactive installer need not adopt or rewrite the dormant owner.
		return nil
	}
	if !owner.Paused {
		if err = s.unload(p); err != nil {
			return err
		}
	}
	if err = removeServiceFile(p.definition); err != nil {
		return err
	}
	if p.platform == "linux" {
		if _, err = s.run("systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
	}
	owner.Paused = true
	body, _ := json.MarshalIndent(owner, "", "  ")
	return writeServiceFile(p.owner, append(body, '\n'), 0600)
}

// Remove only deletes explicitly managed files; unrelated files in the receiver
// directory are preserved, even when configuration is purged.
func (s Service) Remove(keepConfig bool) error {
	p, err := s.paths()
	if err != nil {
		return err
	}
	if !fileExists(p.config) && !fileExists(p.owner) && !fileExists(p.definition) {
		return nil
	}
	lock, err := lockService(p.lock)
	if err != nil {
		return err
	}
	defer lock.Close()
	// Keep consumer registration serialized through the final demand check and
	// removal. Lifecycle operations always take the service lock before this
	// config lock; SetConsumer releases its config lock before reconciliation.
	configLock, err := lockRuntime(p.config + ".write.lock")
	if err != nil {
		return errors.New("receiver configuration is being updated; retry the operation")
	}
	defer configLock.Close()
	cfg, err := LoadConfig(p.config)
	if err != nil {
		return err
	}
	for _, consumer := range cfg.Consumers {
		if consumer.Enabled {
			return errors.New("shared receiver is required by enabled integrations; disable or remove those integrations first")
		}
	}
	if err = s.stopLocked(p); err != nil {
		return err
	}
	if err = removeServiceFile(p.owner); err != nil {
		return err
	}
	if !keepConfig {
		if err = removeServiceFile(p.config); err != nil {
			return err
		}
		_ = os.Remove(filepath.Dir(p.config))
	}
	return nil
}

func (s Service) Status() (ServiceStatus, error) {
	p, err := s.paths()
	if err != nil {
		return ServiceStatus{}, err
	}
	status := ServiceStatus{ConfigPath: p.config, Manager: p.platform}
	switch p.platform {
	case "darwin":
		status.Manager = "launchd"
	case "linux":
		status.Manager = "systemd --user"
	case "windows":
		status.Manager = "Task Scheduler"
	}
	if cfg, e := LoadConfig(p.config); e == nil {
		status.Enabled = cfg.Active()
	} else {
		return status, e
	}
	owner, err := s.checkOwner(p)
	if err != nil {
		return status, err
	}
	status.Installed = owner != nil && !owner.Paused && fileExists(p.definition)
	if status.Installed {
		cfg, e := LoadConfig(p.config)
		if e != nil {
			return status, e
		}
		status.Running = waitServiceReady(cfg, 300*time.Millisecond) == nil
	}
	return status, nil
}

func (s Service) paths() (servicePaths, error) {
	var p servicePaths
	var err error
	p.home = s.homeDir
	if p.home == "" {
		p.home, err = os.UserHomeDir()
		if err != nil {
			return p, err
		}
	}
	base := filepath.Join(p.home, ".obs-agent-connector", "receiver")
	p.owner = filepath.Join(base, "service-owner.json")
	p.lock = filepath.Join(base, "service.lock")
	var existing serviceDefinition
	if body, e := os.ReadFile(p.owner); e == nil {
		if json.Unmarshal(body, &existing) != nil || existing.Owner != serviceOwner {
			return p, errors.New("invalid receiver service ownership record")
		}
	} else if !os.IsNotExist(e) {
		return p, e
	}
	p.config = s.ConfigPath
	if p.config == "" {
		p.config = existing.ConfigPath
	}
	if p.config == "" {
		p.config, err = DefaultConfigPath()
		if err != nil {
			return p, err
		}
	}
	p.config, err = canonicalServicePath(p.config)
	if err != nil {
		return p, err
	}
	// User service managers do not inherit the installing terminal's environment.
	// Retain the selected shared privacy configuration across service restarts.
	p.connectorConfig = existing.ConnectorConfig
	if p.connectorConfig == "" {
		p.connectorConfig = strings.TrimSpace(os.Getenv("OBS_AGENT_CONNECTOR_CONFIG"))
		if p.connectorConfig == "" {
			p.connectorConfig = filepath.Join(p.home, ".obs-agent-connector", "config.json")
		}
	}
	p.connectorConfig, err = canonicalServicePath(p.connectorConfig)
	if err != nil {
		return p, err
	}
	p.executable = s.Executable
	if p.executable == "" {
		p.executable, err = os.Executable()
		if err != nil {
			return p, err
		}
	}
	p.executable, err = canonicalServicePath(p.executable)
	if err != nil {
		return p, err
	}
	p.platform = s.platform
	if p.platform == "" {
		p.platform = runtime.GOOS
	}
	switch p.platform {
	case "darwin":
		p.id = "com.guance.obs-agent-connector.receiver"
		p.definition = filepath.Join(p.home, "Library", "LaunchAgents", p.id+".plist")
	case "linux":
		p.id = "obs-agent-connector-receiver.service"
		configHome := os.Getenv("XDG_CONFIG_HOME")
		// XDG paths must be absolute. A relative value must never put the
		// service definition under whichever directory invoked the connector.
		if !filepath.IsAbs(configHome) {
			configHome = filepath.Join(p.home, ".config")
		}
		p.definition = filepath.Join(configHome, "systemd", "user", p.id)
	case "windows":
		identity := s.uid()
		if identity == "" {
			return p, errors.New("cannot resolve user ID for receiver scheduled task")
		}
		// Task Scheduler names are machine-wide, unlike launchd GUI domains
		// and systemd user managers. Scope the task to the current user's SID.
		userHash := sha256.Sum256([]byte(identity))
		p.id = "obs-agent-connector-receiver-" + hex.EncodeToString(userHash[:16])
		p.definition = filepath.Join(base, "service-task.xml")
	default:
		return p, fmt.Errorf("receiver user services are unsupported on %s", p.platform)
	}
	if existing.DefinitionPath != "" {
		if !filepath.IsAbs(existing.DefinitionPath) {
			return p, errors.New("invalid receiver service definition path")
		}
		p.definition = existing.DefinitionPath
	}
	return p, nil
}

// ResolvedConfigPath follows an existing owned service when no explicit path is supplied.
func (s Service) ResolvedConfigPath() (string, error) { p, err := s.paths(); return p.config, err }

func (s Service) probeReady(cfg Config, budget time.Duration) error {
	if s.ready != nil {
		return s.ready(cfg)
	}
	return waitServiceReady(cfg, budget)
}

func (s Service) failedStart(p servicePaths, record serviceDefinition, startErr error, keepOwner bool) error {
	if err := s.unload(p); err != nil {
		return fmt.Errorf("%w; failed to unregister receiver after startup failure: %v", startErr, err)
	}
	if err := removeServiceFile(p.definition); err != nil {
		return fmt.Errorf("%w; failed to remove receiver service: %v", startErr, err)
	}
	if p.platform == "linux" {
		if _, err := s.run("systemctl", "--user", "daemon-reload"); err != nil {
			return fmt.Errorf("%w; failed to reload user manager: %v", startErr, err)
		}
	}
	if keepOwner {
		return startErr
	}
	record.Paused = true
	body, _ := json.MarshalIndent(record, "", "  ")
	if err := writeServiceFile(p.owner, append(body, '\n'), 0600); err != nil {
		return fmt.Errorf("%w; failed to save paused receiver state: %v", startErr, err)
	}
	return startErr
}

func canonicalServicePath(path string) (string, error) {
	if strings.ContainsAny(path, "\r\n\x00") {
		return "", errors.New("receiver service paths cannot contain line breaks or NUL")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if resolved, e := filepath.EvalSymlinks(abs); e == nil {
		return resolved, nil
	}
	return filepath.Clean(abs), nil
}

func (s Service) checkOwner(p servicePaths) (*serviceDefinition, error) {
	body, err := os.ReadFile(p.owner)
	if os.IsNotExist(err) {
		if fileExists(p.definition) {
			return nil, errors.New("receiver service file exists without connector ownership; refusing to replace it")
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var owner serviceDefinition
	if json.Unmarshal(body, &owner) != nil || owner.Owner != serviceOwner || owner.Platform != p.platform {
		return nil, errors.New("invalid receiver service ownership record")
	}
	if !validServiceDigest(owner.ExecutableHash) || !validServiceDigest(owner.DefinitionHash) {
		return nil, errors.New("invalid receiver service ownership digests")
	}
	if !filepath.IsAbs(owner.Executable) {
		return nil, errors.New("invalid receiver service executable path")
	}
	if owner.ConfigPath != p.config {
		return nil, fmt.Errorf("receiver service already belongs to a different config: %s", owner.ConfigPath)
	}
	if owner.Executable != p.executable {
		allowed, err := s.pausedOwnerCanRelocate(p, owner)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, fmt.Errorf("receiver service already belongs to a different executable: %s", owner.Executable)
		}
	}
	definition, err := os.ReadFile(p.definition)
	if os.IsNotExist(err) {
		return &owner, nil
	}
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(definition)
	if hex.EncodeToString(hash[:]) != owner.DefinitionHash {
		return nil, errors.New("receiver service file was modified outside the connector; refusing to replace or remove it")
	}
	return &owner, nil
}

func validServiceDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func (s Service) run(name string, args ...string) ([]byte, error) {
	if s.runner != nil {
		return s.runner(name, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s failed; a working user service manager is required: %w", name, err)
	}
	return out, nil
}

func (s Service) uid() string {
	if s.userID != "" {
		return s.userID
	}
	if u, err := user.Current(); err == nil {
		return u.Uid
	}
	return ""
}

func (s Service) registered(p servicePaths) bool {
	switch p.platform {
	case "darwin":
		_, err := s.run("launchctl", "print", "gui/"+s.uid()+"/"+p.id)
		return err == nil
	case "linux":
		out, err := s.run("systemctl", "--user", "show", p.id, "--property=LoadState", "--value")
		return err == nil && strings.TrimSpace(string(out)) != "not-found" && strings.TrimSpace(string(out)) != ""
	case "windows":
		_, err := s.run("schtasks.exe", "/Query", "/TN", p.id, "/XML")
		return err == nil
	}
	return false
}

func (s Service) load(p servicePaths) error {
	switch p.platform {
	case "darwin":
		if s.uid() == "" {
			return errors.New("cannot resolve user ID for launchd receiver service")
		}
		_, err := s.run("launchctl", "bootstrap", "gui/"+s.uid(), p.definition)
		return err
	case "linux":
		if _, err := s.run("systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		_, err := s.run("systemctl", "--user", "enable", "--now", p.id)
		return err
	case "windows":
		if _, err := s.run("schtasks.exe", "/Create", "/TN", p.id, "/XML", p.definition, "/F"); err != nil {
			return err
		}
		_, err := s.run("schtasks.exe", "/Run", "/TN", p.id)
		return err
	}
	return errors.New("unsupported receiver service manager")
}

// restart replaces the running instance without removing its startup task or
// rewriting its service definition. The caller verifies ownership and readiness.
func (s Service) restart(p servicePaths) error {
	switch p.platform {
	case "darwin":
		if s.uid() == "" {
			return errors.New("cannot resolve user ID for launchd receiver service")
		}
		_, err := s.run("launchctl", "kickstart", "-k", "gui/"+s.uid()+"/"+p.id)
		return err
	case "linux":
		_, err := s.run("systemctl", "--user", "restart", p.id)
		return err
	case "windows":
		// Suspend periodic recovery before stopping the old process. Otherwise a
		// trigger can race with an intentional restart or executable replacement.
		if _, err := s.run("schtasks.exe", "/Change", "/TN", p.id, "/DISABLE"); err != nil {
			return err
		}
		// End can fail for an already idle task. Confirm that the task stopped
		// before running it again, retaining its existing trigger and definition.
		_, endErr := s.run("schtasks.exe", "/End", "/TN", p.id)
		if _, err := s.run("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference = 'Stop'; $deadline = [DateTime]::UtcNow.AddSeconds(5); do { $t = Get-ScheduledTask -TaskName '"+p.id+"'; if ($t.State -ne 'Running') { exit 0 }; Start-Sleep -Milliseconds 100 } while ([DateTime]::UtcNow -lt $deadline); exit 2"); err != nil {
			if endErr != nil {
				return endErr
			}
			return errors.New("receiver scheduled task did not stop")
		}
		if err := waitServiceStopped(p.config); err != nil {
			return err
		}
		if _, err := s.run("schtasks.exe", "/Change", "/TN", p.id, "/ENABLE"); err != nil {
			return err
		}
		_, err := s.run("schtasks.exe", "/Run", "/TN", p.id)
		return err
	}
	return errors.New("unsupported receiver service manager")
}

func (s Service) unload(p servicePaths) error {
	switch p.platform {
	case "darwin":
		if !s.registered(p) {
			return nil
		}
		if _, err := s.run("launchctl", "bootout", "gui/"+s.uid()+"/"+p.id); err != nil {
			return err
		}
		return waitServiceStopped(p.config)
	case "linux":
		if _, err := s.run("systemctl", "--user", "disable", "--now", p.id); err != nil {
			return err
		}
		return waitServiceStopped(p.config)
	case "windows":
		absent, err := s.registrationAbsent(p)
		if err != nil {
			return fmt.Errorf("verify receiver task before stopping recovery: %w", err)
		}
		if absent {
			return nil
		}
		// Stop future triggers before ending the process. Deliberate stop,
		// disable, upgrade and removal must never be undone by crash recovery.
		if _, err := s.run("schtasks.exe", "/Change", "/TN", p.id, "/DISABLE"); err != nil {
			return err
		}
		// An idle task may report an End error, so verify its state and deletion.
		_, endErr := s.run("schtasks.exe", "/End", "/TN", p.id)
		if _, err := s.run("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference = 'Stop'; $deadline = [DateTime]::UtcNow.AddSeconds(5); do { $t = Get-ScheduledTask -TaskName '"+p.id+"'; if ($t.State -ne 'Running') { exit 0 }; Start-Sleep -Milliseconds 100 } while ([DateTime]::UtcNow -lt $deadline); exit 2"); err != nil {
			if endErr != nil {
				return endErr
			}
			return errors.New("receiver scheduled task did not stop")
		}
		if _, err := s.run("schtasks.exe", "/Delete", "/TN", p.id, "/F"); err != nil {
			return err
		}
		return waitServiceStopped(p.config)
	}
	return errors.New("unsupported receiver service manager")
}

func (s Service) definition(p servicePaths) ([]byte, error) {
	escape := func(value string) string {
		var b strings.Builder
		_ = xml.EscapeText(&b, []byte(value))
		return b.String()
	}
	switch p.platform {
	case "darwin":
		return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>` + escape(p.id) + `</string>
<key>ProgramArguments</key><array><string>` + escape(p.executable) + `</string><string>receiver</string><string>run</string><string>--config</string><string>` + escape(p.config) + `</string><string>--connector-config</string><string>` + escape(p.connectorConfig) + `</string></array>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>ThrottleInterval</key><integer>10</integer>
<key>StandardOutPath</key><string>/dev/null</string><key>StandardErrorPath</key><string>/dev/null</string>
</dict></plist>
`), nil
	case "linux":
		quote := func(value string) string {
			value = strings.ReplaceAll(value, "%", "%%")
			value = strings.ReplaceAll(value, "$", "$$")
			value = strings.ReplaceAll(value, "\\", "\\\\")
			value = strings.ReplaceAll(value, "\"", "\\\"")
			return "\"" + value + "\""
		}
		return []byte("# Managed by obs-agent-connector.\n[Unit]\nDescription=OBS Agent Connector shared OTLP receiver\n[Service]\nExecStart=" + quote(p.executable) + " receiver run --config " + quote(p.config) + " --connector-config " + quote(p.connectorConfig) + "\nRestart=on-failure\nRestartSec=5\nTimeoutStopSec=10\nStandardOutput=null\nStandardError=journal\n[Install]\nWantedBy=default.target\n"), nil
	case "windows":
		username := os.Getenv("USERDOMAIN") + "\\" + os.Getenv("USERNAME")
		if u, err := user.Current(); err == nil {
			username = u.Username
		}
		if username == "\\" || username == "" {
			return nil, errors.New("cannot resolve user for receiver scheduled task")
		}
		args := "receiver run --config " + quoteWindowsServiceArg(p.config) + " --connector-config " + quoteWindowsServiceArg(p.connectorConfig)
		// RestartOnFailure alone does not reliably restart a terminated action.
		// A repeating trigger retries once a minute; IgnoreNew prevents another
		// process while healthy. Its fixed UTC anchor keeps reconciliation stable,
		// and omitting Duration allows recovery throughout a long login session.
		definition := `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
<RegistrationInfo><Description>Managed by obs-agent-connector</Description></RegistrationInfo>
<Triggers>
<LogonTrigger><Enabled>true</Enabled><UserId>` + escape(username) + `</UserId></LogonTrigger>
<TimeTrigger><StartBoundary>2000-01-01T00:00:00Z</StartBoundary><Enabled>true</Enabled><Repetition><Interval>PT1M</Interval><StopAtDurationEnd>false</StopAtDurationEnd></Repetition></TimeTrigger>
</Triggers>
<Principals><Principal id="Author"><UserId>` + escape(username) + `</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
<Settings><MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy><DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries><StopIfGoingOnBatteries>false</StopIfGoingOnBatteries><StartWhenAvailable>true</StartWhenAvailable><Enabled>true</Enabled><ExecutionTimeLimit>PT0S</ExecutionTimeLimit><RestartOnFailure><Interval>PT1M</Interval><Count>3</Count></RestartOnFailure></Settings>
<Actions Context="Author"><Exec><Command>` + escape(p.executable) + `</Command><Arguments>` + escape(args) + `</Arguments></Exec></Actions></Task>
`
		// Task Scheduler reads file-based XML as UTF-16. Include its byte-order
		// mark and preserve non-ASCII account, executable and config paths.
		encoded := utf16.Encode([]rune(definition))
		body := make([]byte, 2, 2+len(encoded)*2)
		body[0], body[1] = 0xff, 0xfe
		for _, unit := range encoded {
			body = append(body, byte(unit), byte(unit>>8))
		}
		return body, nil
	}
	return nil, errors.New("unsupported receiver service manager")
}

func waitServiceStopped(configPath string) error {
	path := filepath.Join(filepath.Dir(configPath), "runtime.lock")
	if !fileExists(path) {
		return nil
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		lock, err := lockRuntime(path)
		if err == nil {
			return lock.Close()
		}
		if time.Now().After(deadline) {
			return errors.New("receiver process did not release its runtime lock within shutdown budget")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func quoteWindowsServiceArg(value string) string {
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for _, r := range value {
		if r == '\\' {
			slashes++
			continue
		}
		if r == '"' {
			b.WriteString(strings.Repeat("\\", slashes*2+1))
			b.WriteRune(r)
		} else {
			b.WriteString(strings.Repeat("\\", slashes))
			b.WriteRune(r)
		}
		slashes = 0
	}
	b.WriteString(strings.Repeat("\\", slashes*2))
	b.WriteByte('"')
	return b.String()
}

func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }
func removeServiceFile(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func writeServiceFile(path string, body []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".receiver-service-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(body)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return replaceFile(f.Name(), path)
}

func waitServiceReady(cfg Config, budget time.Duration) error {
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	if host == "::" {
		host = "::1"
	}
	scheme := "http"
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	if cfg.TLSCertFile != "" {
		scheme = "https"
		body, e := os.ReadFile(cfg.TLSCertFile)
		if e != nil {
			return e
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(body) {
			return errors.New("invalid receiver TLS certificate")
		}
		block, _ := pem.Decode(body)
		if block == nil {
			return errors.New("invalid receiver TLS certificate")
		}
		leaf, e := x509.ParseCertificate(block.Bytes)
		if e != nil {
			return e
		}
		serverName := host
		if leaf.VerifyHostname(host) != nil {
			if len(leaf.DNSNames) > 0 {
				serverName = strings.Replace(leaf.DNSNames[0], "*.", "receiver.", 1)
			} else if len(leaf.IPAddresses) > 0 {
				serverName = leaf.IPAddresses[0].String()
			}
		}
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: serverName}
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	client := &http.Client{Transport: transport, Timeout: 300 * time.Millisecond, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	endpoint := scheme + "://" + net.JoinHostPort(host, port) + "/health"
	for {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if e != nil {
			return e
		}
		if cfg.AuthToken != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
		}
		resp, e := client.Do(req)
		if e == nil {
			var health struct {
				Service     string `json:"service"`
				Status      string `json:"status"`
				Fingerprint string `json:"fingerprint"`
			}
			e = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&health)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && e == nil && health.Service == serviceOwner && health.Status == "ready" && health.Fingerprint == ConfigFingerprint(cfg) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("receiver service did not become ready with the expected configuration within startup budget")
		case <-time.After(50 * time.Millisecond):
		}
	}
}
