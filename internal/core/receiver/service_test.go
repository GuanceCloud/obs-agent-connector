package receiver

import (
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type serviceCommandRecorder struct {
	calls      []string
	registered bool
	failLoad   bool
}

func (r *serviceCommandRecorder) run(name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, line)
	if name == "powershell.exe" && strings.Contains(line, "Get-Command Get-ScheduledTask -ErrorAction Stop") {
		if r.registered {
			return []byte("registered"), nil
		}
		return []byte("not-found"), nil
	}
	if strings.Contains(line, " print ") || strings.Contains(line, "/Query") || strings.Contains(line, " show ") {
		if !r.registered {
			return []byte("not-found"), errors.New("not registered")
		}
		return []byte("loaded"), nil
	}
	if strings.Contains(line, "bootstrap") || strings.Contains(line, "enable --now") || strings.Contains(line, "/Create") {
		if r.failLoad {
			return nil, errors.New("user manager unavailable")
		}
		r.registered = true
	}
	if strings.Contains(line, "bootout") || strings.Contains(line, "disable --now") || strings.Contains(line, "/Delete") {
		r.registered = false
	}
	return nil, nil
}

func testUserService(t *testing.T, platform string) (Service, *serviceCommandRecorder) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", filepath.Join(home, "custom", "connector.json"))
	executable := filepath.Join(home, "bin with spaces", "obs-agent-connector")
	if err := os.MkdirAll(filepath.Dir(executable), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executable, []byte("test binary"), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(home, "custom", "receiver", "config.json")
	c := DefaultConfig()
	c.Enabled = true
	c.Endpoint = "http://127.0.0.1:24318"
	if err := SaveConfig(config, c); err != nil {
		t.Fatal(err)
	}
	r := &serviceCommandRecorder{}
	s := Service{ConfigPath: config, Executable: executable, platform: platform, homeDir: home, userID: "501", runner: r.run, ready: func(Config) error { return nil }, listenCheck: func(string) error { return nil }}
	return s, r
}

func TestServiceLifecycleUsesUserManagers(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			s, r := testUserService(t, platform)
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			p, _ := s.paths()
			if !fileExists(p.definition) || !fileExists(p.owner) {
				t.Fatal("missing owned service files")
			}
			body, _ := os.ReadFile(p.definition)
			definition := decodedServiceDefinition(t, platform, body)
			if !strings.Contains(definition, "receiver") || !strings.Contains(definition, "config") {
				t.Fatal("service definition is missing receiver invocation")
			}
			if platform == "linux" && !strings.Contains(strings.Join(r.calls, "\n"), "systemctl --user enable --now") {
				t.Fatal(r.calls)
			}
			if err := s.Stop(); err != nil {
				t.Fatal(err)
			}
			if fileExists(p.definition) {
				t.Fatal("stop left service definition")
			}
			if !fileExists(p.config) || !fileExists(p.owner) {
				t.Fatal("upgrade pause lost config or resume ownership")
			}
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			unrelated := filepath.Join(filepath.Dir(p.config), "customer-file")
			_ = os.WriteFile(unrelated, []byte("keep"), 0600)
			if err := s.Remove(false); err != nil {
				t.Fatal(err)
			}
			if fileExists(p.config) || fileExists(p.owner) || fileExists(p.definition) {
				t.Fatal("remove left managed files")
			}
			if !fileExists(unrelated) {
				t.Fatal("remove deleted unrelated file")
			}
		})
	}
}

func TestServiceWindowsTaskNamesAreScopedToUserIdentity(t *testing.T) {
	s, _ := testUserService(t, "windows")
	s.userID = "S-1-5-21-111-222-333-1001"
	first, err := s.paths()
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.paths()
	if err != nil || first.id != again.id {
		t.Fatal("scheduled task name is not stable for the same user", err)
	}
	s.userID = "S-1-5-21-111-222-333-1002"
	second, err := s.paths()
	if err != nil || first.id == second.id {
		t.Fatal("different users share a machine-wide scheduled task name", err)
	}
	if !strings.HasPrefix(first.id, "obs-agent-connector-receiver-") || strings.ContainsAny(first.id, "\\/\"' \r\n") {
		t.Fatal("scheduled task name contains an unsafe user identity")
	}
}

func TestServiceLinuxIgnoresRelativeXDGConfigHome(t *testing.T) {
	s, _ := testUserService(t, "linux")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join("relative", "config"))
	p, err := s.paths()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(s.homeDir, ".config", "systemd", "user", p.id)
	if !filepath.IsAbs(p.definition) || p.definition != want {
		t.Fatalf("relative XDG path escaped the user's config directory: %q", p.definition)
	}
}

func TestServiceKeepsConfigAndRecoversCustomOwnerPath(t *testing.T) {
	s, _ := testUserService(t, "darwin")
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	original, _ := canonicalServicePath(s.ConfigPath)
	s.ConfigPath = ""
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", filepath.Join(t.TempDir(), "different.json"))
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	p, err := s.paths()
	if err != nil {
		t.Fatal(err)
	}
	if p.config != original {
		t.Fatalf("resume config = %s, want %s", p.config, original)
	}
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(true); err != nil {
		t.Fatal(err)
	}
	if !fileExists(original) || fileExists(p.owner) || fileExists(p.definition) {
		t.Fatal("keep-config did not remove only service")
	}
}

func TestServiceRemoveSerializesConsumerRegistrationThroughStop(t *testing.T) {
	s, r := testUserService(t, "darwin")
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	consumerPath := filepath.Join(s.homeDir, "consumer.json")
	registeredDuringStop := false
	s.runner = func(name string, args ...string) ([]byte, error) {
		if name == "launchctl" && len(args) > 0 && args[0] == "bootout" {
			registeredDuringStop = true
			if err := SetConsumer(s.ConfigPath, "new-agent", consumerPath, true); err == nil {
				t.Fatal("consumer registration raced through service removal")
			}
		}
		return r.run(name, args...)
	}
	if err := s.Remove(false); err != nil {
		t.Fatal(err)
	}
	if !registeredDuringStop {
		t.Fatal("service manager was not exercised")
	}
	// A caller receives a retryable conflict while removal owns the config,
	// and may register after removal without losing the successful edit.
	if err := SetConsumer(s.ConfigPath, "new-agent", consumerPath, true); err != nil {
		t.Fatal(err)
	}
	before := len(r.calls)
	if err := s.Remove(true); err == nil || !strings.Contains(err.Error(), "required by enabled integrations") {
		t.Fatalf("removal ignored enabled consumer: %v", err)
	}
	if len(r.calls) != before {
		t.Fatal("enabled integration caused a service manager call")
	}
	cfg, err := LoadConfig(s.ConfigPath)
	if err != nil || !cfg.Consumers["new-agent"].Enabled {
		t.Fatal("successful registration was lost")
	}
}

func TestServiceRejectsDifferentConfigAndUnownedDefinitions(t *testing.T) {
	s, r := testUserService(t, "linux")
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	p, _ := s.paths()
	other := s
	other.ConfigPath = filepath.Join(t.TempDir(), "config.json")
	c := DefaultConfig()
	c.Enabled = true
	c.Endpoint = "http://127.0.0.1:24318"
	if err := SaveConfig(other.ConfigPath, c); err != nil {
		t.Fatal(err)
	}
	before := len(r.calls)
	if err := other.Reconcile(); err == nil {
		t.Fatal("different config took over service")
	}
	if len(r.calls) != before {
		t.Fatal("conflicting config invoked service manager")
	}
	if err := os.WriteFile(p.definition, []byte("customer edited unit"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(); err == nil {
		t.Fatal("modified definition was deleted")
	}
	if err := os.Remove(p.owner); err != nil {
		t.Fatal(err)
	}
	if err := s.Reconcile(); err == nil {
		t.Fatal("unowned definition was replaced")
	}
}

func TestServiceDisabledDoesNotStartAndManagerFailureIsVisible(t *testing.T) {
	s, r := testUserService(t, "linux")
	if err := os.Remove(s.ConfigPath); err != nil {
		t.Fatal(err)
	}
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 0 {
		t.Fatal("absent config called manager")
	}
	c := DefaultConfig()
	c.Enabled = true
	c.Endpoint = "http://127.0.0.1:24318"
	if err := SaveConfig(s.ConfigPath, c); err != nil {
		t.Fatal(err)
	}
	r.failLoad = true
	if err := s.Reconcile(); err == nil {
		t.Fatal("manager failure was reported as success")
	}
}

func TestServiceRegistrationRefusesExistingUnownedTask(t *testing.T) {
	s, r := testUserService(t, "windows")
	r.registered = true
	if err := s.Reconcile(); err == nil {
		t.Fatal("replaced unowned scheduled task")
	}
	for _, call := range r.calls {
		if strings.Contains(call, "/Create") {
			t.Fatal("created conflicting task")
		}
	}
}

func TestServiceDefinitionEscapesArguments(t *testing.T) {
	s, _ := testUserService(t, "linux")
	p, _ := s.paths()
	p.executable = "/tmp/a%u/$NAME/connector"
	p.config = "/tmp/a\"b\\c/config.json"
	b, err := s.definition(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "a%%u/$$NAME") || !strings.Contains(string(b), `a\"b\\c`) {
		t.Fatalf("unsafe systemd definition: %s", b)
	}
	if got := quoteWindowsServiceArg(`C:\a b\`); got != `"C:\a b\\"` {
		t.Fatalf("Windows argument = %s", got)
	}
}

func TestServiceReconcileIsIdempotentAndFailedReadinessKeepsRegistration(t *testing.T) {
	s, r := testUserService(t, "darwin")
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	before := len(r.calls)
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != before {
		t.Fatal("healthy reconcile restarted service")
	}
	p, _ := s.paths()
	originalOwner, err := os.ReadFile(p.owner)
	if err != nil {
		t.Fatal(err)
	}
	s.ready = func(Config) error { return errors.New("unexpected service fingerprint") }
	if err := s.Reconcile(); err == nil {
		t.Fatal("failed readiness reported success")
	}
	if !fileExists(p.definition) || !r.registered {
		t.Fatal("failed restart removed the existing registration")
	}
	owner, err := s.checkOwner(p)
	if err != nil {
		t.Fatal(err)
	}
	if owner == nil || owner.Paused {
		t.Fatal("failed restart changed the existing ownership")
	}
	currentOwner, err := os.ReadFile(p.owner)
	if err != nil || string(currentOwner) != string(originalOwner) {
		t.Fatal("failed restart updated the owner record")
	}
}

func TestServiceReconcileRefreshesChangedExecutable(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			s, r := testUserService(t, platform)
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			p, err := s.paths()
			if err != nil {
				t.Fatal(err)
			}
			original, err := s.checkOwner(p)
			if err != nil || original == nil || original.ExecutableHash != fmt.Sprintf("%x", sha256.Sum256([]byte("test binary"))) {
				t.Fatalf("initial executable digest was not recorded: %#v, %v", original, err)
			}
			definition := snapshotServiceFile(t, p.definition)
			replace := func(body []byte) {
				t.Helper()
				temporary := s.Executable + ".replacement"
				if err := os.WriteFile(temporary, body, 0700); err != nil {
					t.Fatal(err)
				}
				if err := replaceFile(temporary, s.Executable); err != nil {
					t.Fatal(err)
				}
			}
			before := len(r.calls)
			replace([]byte("test binary"))
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			allowed := ""
			if platform == "windows" {
				allowed = "schtasks.exe /Change /TN " + p.id + " /ENABLE"
			}
			if strings.Join(r.calls[before:], "\n") != allowed {
				t.Fatal("same executable content restarted the service")
			}
			before = len(r.calls)
			changed := []byte("updated binary at the same path")
			replace(changed)
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			if len(r.calls) == before || !r.registered {
				t.Fatal("changed executable did not reload the service")
			}
			assertOnlyServiceRestart(t, platform, p, r.calls[before:])
			definition.assertUnchanged(t, p.definition)
			current, err := s.checkOwner(p)
			if err != nil || current == nil || current.ExecutableHash != fmt.Sprintf("%x", sha256.Sum256(changed)) || current.DefinitionHash != original.DefinitionHash {
				t.Fatalf("changed executable digest was not recorded with the unchanged definition: %#v, %v", current, err)
			}
			before = len(r.calls)
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			if strings.Join(r.calls[before:], "\n") != allowed {
				t.Fatal("updated service restarted again without another binary change")
			}
			if err := s.Stop(); err != nil {
				t.Fatal(err)
			}
			changed = []byte("replacement while paused")
			replace(changed)
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			current, err = s.checkOwner(p)
			if err != nil || current == nil || current.Paused || !r.registered || current.ExecutableHash != fmt.Sprintf("%x", sha256.Sum256(changed)) {
				t.Fatalf("paused upgrade did not resume with the new executable digest: %#v, %v", current, err)
			}
		})
	}
}

func TestServiceRejectsIncompleteOwnershipDigests(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		for _, field := range []string{"executable", "definition"} {
			t.Run(platform+"/"+field, func(t *testing.T) {
				s, r := testUserService(t, platform)
				if err := s.Reconcile(); err != nil {
					t.Fatal(err)
				}
				p, _ := s.paths()
				owner, err := s.checkOwner(p)
				if err != nil || owner == nil {
					t.Fatalf("read service owner: %#v, %v", owner, err)
				}
				if field == "executable" {
					owner.ExecutableHash = ""
				} else {
					owner.DefinitionHash = "not-a-sha256"
				}
				body, _ := json.Marshal(owner)
				if err := writeServiceFile(p.owner, body, 0600); err != nil {
					t.Fatal(err)
				}
				definition := snapshotServiceFile(t, p.definition)
				before := len(r.calls)
				if err := s.Reconcile(); err == nil {
					t.Fatal("incomplete ownership record was accepted")
				}
				if len(r.calls) != before {
					t.Fatal("invalid ownership invoked a service manager")
				}
				definition.assertUnchanged(t, p.definition)
			})
		}
	}
}

func TestServiceExecutableHashFailurePreservesRunningService(t *testing.T) {
	s, r := testUserService(t, "darwin")
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	p, err := s.paths()
	if err != nil {
		t.Fatal(err)
	}
	beforeOwner, err := os.ReadFile(p.owner)
	if err != nil {
		t.Fatal(err)
	}
	beforeDefinition, err := os.ReadFile(p.definition)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.Executable); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.Executable, 0700); err != nil {
		t.Fatal(err)
	}
	before := len(r.calls)
	if err := s.Reconcile(); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("invalid executable was accepted: %v", err)
	}
	if len(r.calls) != before || !r.registered {
		t.Fatal("executable hash failure changed the running service")
	}
	afterOwner, err := os.ReadFile(p.owner)
	if err != nil || string(afterOwner) != string(beforeOwner) {
		t.Fatal("executable hash failure changed the owner record")
	}
	afterDefinition, err := os.ReadFile(p.definition)
	if err != nil || string(afterDefinition) != string(beforeDefinition) {
		t.Fatal("executable hash failure changed the service definition")
	}
}

func TestServicePreservesOwnedSystemdPathWhenXDGChanges(t *testing.T) {
	s, _ := testUserService(t, "linux")
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	original, _ := s.paths()
	newDir := filepath.Join(t.TempDir(), "new-xdg")
	t.Setenv("XDG_CONFIG_HOME", newDir)
	unrelated := filepath.Join(newDir, "systemd", "user", original.id)
	_ = os.MkdirAll(filepath.Dir(unrelated), 0700)
	_ = os.WriteFile(unrelated, []byte("unrelated service"), 0600)
	resolved, err := s.paths()
	if err != nil {
		t.Fatal(err)
	}
	if resolved.definition != original.definition {
		t.Fatal("lost owned definition after XDG change")
	}
	if err = s.Stop(); err != nil {
		t.Fatal(err)
	}
	if fileExists(original.definition) || !fileExists(unrelated) {
		t.Fatal("removed wrong service definition")
	}
}

func TestServiceReadyProbeChecksIdentityFingerprintAndTLS(t *testing.T) {
	for _, tlsEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("tls=%t", tlsEnabled), func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.AuthToken = strings.Repeat("s", 32)
			var correct atomic.Bool
			correct.Store(true)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+cfg.AuthToken {
					http.Error(w, "unauthorized", 401)
					return
				}
				fingerprint := ConfigFingerprint(cfg)
				if !correct.Load() {
					fingerprint = "other-config"
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"service": serviceOwner, "status": "ready", "fingerprint": fingerprint})
			})
			server := httptest.NewUnstartedServer(handler)
			if tlsEnabled {
				server.StartTLS()
			} else {
				server.Start()
			}
			defer server.Close()
			cfg.Listen = server.Listener.Addr().String()
			if tlsEnabled {
				cfg.TLSCertFile = filepath.Join(t.TempDir(), "receiver.pem")
				_ = os.WriteFile(cfg.TLSCertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600)
			}
			if err := waitServiceReady(cfg, 500*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			correct.Store(false)
			if err := waitServiceReady(cfg, 80*time.Millisecond); err == nil {
				t.Fatal("accepted another config's health")
			}
		})
	}
}
