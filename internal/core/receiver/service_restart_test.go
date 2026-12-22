package receiver

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type serviceFileSnapshot struct {
	body []byte
	info os.FileInfo
}

func snapshotServiceFile(t *testing.T, path string) serviceFileSnapshot {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return serviceFileSnapshot{body: body, info: info}
}

func (before serviceFileSnapshot) assertUnchanged(t *testing.T, path string) {
	t.Helper()
	after := snapshotServiceFile(t, path)
	if string(before.body) != string(after.body) || !os.SameFile(before.info, after.info) || !before.info.ModTime().Equal(after.info.ModTime()) {
		t.Fatalf("service operation rewrote %s", path)
	}
}

func serviceRestartCommand(platform string, p servicePaths) string {
	switch platform {
	case "darwin":
		return "launchctl kickstart -k gui/501/" + p.id
	case "linux":
		return "systemctl --user restart " + p.id
	case "windows":
		return "schtasks.exe /Run /TN " + p.id
	}
	return ""
}

func assertOnlyServiceRestart(t *testing.T, platform string, p servicePaths, calls []string) {
	t.Helper()
	assertNoServiceReregistration(t, calls)
	command := serviceRestartCommand(platform, p)
	count := 0
	for _, call := range calls {
		if call == command {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected one existing-task restart %q, got %v", command, calls)
	}
	if platform == "windows" && !strings.Contains(strings.Join(calls, "\n"), "schtasks.exe /End /TN "+p.id) {
		t.Fatal("Windows task was run without first ending its old instance")
	}
}

func assertNoServiceReregistration(t *testing.T, calls []string) {
	t.Helper()
	for _, call := range calls {
		for _, forbidden := range []string{"launchctl bootstrap ", "launchctl bootout ", "systemctl --user enable ", "systemctl --user disable ", "daemon-reload", "schtasks.exe /Create ", "schtasks.exe /Delete "} {
			if strings.Contains(call, forbidden) {
				t.Fatalf("existing service registration was replaced: %s", call)
			}
		}
	}
}

func TestServiceRestartPreservesConsumersAndOtherAgentConfiguration(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			s, r := testUserService(t, platform)
			preserved := map[string]serviceFileSnapshot{}
			for _, name := range []string{"first-native-agent", "second-native-agent", "hook-only-agent"} {
				path := filepath.Join(s.homeDir, name, "gtrace.json")
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(`{"enabled":true,"endpoint":"http://127.0.0.1:24318","resourceAttributes":{"agent_name":"`+name+`"}}`), 0600); err != nil {
					t.Fatal(err)
				}
				if name != "hook-only-agent" {
					if err := SetConsumer(s.ConfigPath, name, path, true); err != nil {
						t.Fatal(err)
					}
				}
				preserved[path] = snapshotServiceFile(t, path)
			}
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			p, _ := s.paths()
			preserved[p.config] = snapshotServiceFile(t, p.config)
			preserved[p.definition] = snapshotServiceFile(t, p.definition)
			if err := os.WriteFile(s.Executable, []byte("new shared receiver code"), 0700); err != nil {
				t.Fatal(err)
			}
			before := len(r.calls)
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			assertOnlyServiceRestart(t, platform, p, r.calls[before:])
			for path, original := range preserved {
				original.assertUnchanged(t, path)
			}
			if !r.registered {
				t.Fatal("shared receiver lost its startup registration")
			}
		})
	}
}

func TestServiceRestartFailureRetainsStateForRetry(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		for _, failure := range []string{"restart-command", "readiness"} {
			t.Run(platform+"/"+failure, func(t *testing.T) {
				s, r := testUserService(t, platform)
				if err := s.Reconcile(); err != nil {
					t.Fatal(err)
				}
				p, _ := s.paths()
				owner := snapshotServiceFile(t, p.owner)
				definition := snapshotServiceFile(t, p.definition)
				config := snapshotServiceFile(t, p.config)
				changed := []byte("updated code must not be acknowledged before readiness")
				if err := os.WriteFile(s.Executable, changed, 0700); err != nil {
					t.Fatal(err)
				}
				if failure == "restart-command" {
					s.runner = func(name string, args ...string) ([]byte, error) {
						out, err := r.run(name, args...)
						if name+" "+strings.Join(args, " ") == serviceRestartCommand(platform, p) {
							return nil, errors.New("synthetic restart failure")
						}
						return out, err
					}
				} else {
					s.ready = func(Config) error { return errors.New("synthetic readiness failure") }
				}
				before := len(r.calls)
				if err := s.Reconcile(); err == nil {
					t.Fatal("failed restart was reported as successful")
				}
				assertOnlyServiceRestart(t, platform, p, r.calls[before:])
				owner.assertUnchanged(t, p.owner)
				definition.assertUnchanged(t, p.definition)
				config.assertUnchanged(t, p.config)
				if !r.registered {
					t.Fatal("failed restart removed the existing startup task")
				}
				s.runner = r.run
				s.ready = func(Config) error { return nil }
				before = len(r.calls)
				if err := s.Reconcile(); err != nil {
					t.Fatal(err)
				}
				assertOnlyServiceRestart(t, platform, p, r.calls[before:])
				current, err := s.checkOwner(p)
				if err != nil || current == nil || current.ExecutableHash != fmt.Sprintf("%x", sha256.Sum256(changed)) {
					t.Fatalf("retry did not acknowledge the new code: %#v, %v", current, err)
				}
			})
		}
	}
}

func TestServiceRestartRecoversUnhealthyRegisteredTask(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			s, r := testUserService(t, platform)
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			p, _ := s.paths()
			definition := snapshotServiceFile(t, p.definition)
			restarted := false
			s.ready = func(Config) error {
				if !restarted {
					return errors.New("old service is unhealthy")
				}
				return nil
			}
			s.runner = func(name string, args ...string) ([]byte, error) {
				out, err := r.run(name, args...)
				if name+" "+strings.Join(args, " ") == serviceRestartCommand(platform, p) {
					restarted = true
				}
				return out, err
			}
			before := len(r.calls)
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			assertOnlyServiceRestart(t, platform, p, r.calls[before:])
			definition.assertUnchanged(t, p.definition)
		})
	}
}

func TestServiceWindowsRestartConfirmsStoppedTaskBeforeRun(t *testing.T) {
	for _, idle := range []bool{false, true} {
		t.Run(fmt.Sprintf("idle=%t", idle), func(t *testing.T) {
			s, r := testUserService(t, "windows")
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			p, _ := s.paths()
			owner := snapshotServiceFile(t, p.owner)
			definition := snapshotServiceFile(t, p.definition)
			if err := os.WriteFile(s.Executable, []byte("new Windows receiver"), 0700); err != nil {
				t.Fatal(err)
			}
			s.runner = func(name string, args ...string) ([]byte, error) {
				out, err := r.run(name, args...)
				if name == "schtasks.exe" && len(args) > 0 && args[0] == "/End" {
					return nil, errors.New("synthetic End result")
				}
				if name == "powershell.exe" && !idle {
					return nil, errors.New("task is still running")
				}
				return out, err
			}
			before := len(r.calls)
			err := s.Reconcile()
			calls := r.calls[before:]
			assertNoServiceReregistration(t, calls)
			definition.assertUnchanged(t, p.definition)
			if idle {
				if err != nil {
					t.Fatalf("idle task End error blocked restart: %v", err)
				}
				assertOnlyServiceRestart(t, "windows", p, calls)
			} else {
				if err == nil {
					t.Fatal("task still running was reported as successfully restarted")
				}
				for _, call := range calls {
					if call == serviceRestartCommand("windows", p) {
						t.Fatal("new task was started while the old one was still running")
					}
				}
				owner.assertUnchanged(t, p.owner)
			}
			if !r.registered {
				t.Fatal("task stop handling removed its registration")
			}
		})
	}
}

func TestServiceMissingRegistrationOrChangedDefinitionReinstalls(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		for _, reason := range []string{"missing-task", "missing-definition", "changed-definition"} {
			t.Run(platform+"/"+reason, func(t *testing.T) {
				s, r := testUserService(t, platform)
				if err := s.Reconcile(); err != nil {
					t.Fatal(err)
				}
				p, _ := s.paths()
				desired := snapshotServiceFile(t, p.definition)
				switch reason {
				case "missing-task":
					r.registered = false
					s.ready = func(Config) error {
						if !r.registered {
							return errors.New("service is absent")
						}
						return nil
					}
				case "missing-definition":
					if err := os.Remove(p.definition); err != nil {
						t.Fatal(err)
					}
				case "changed-definition":
					// Represent a valid connector-owned definition from an earlier
					// template, rather than a customer edit lacking a matching owner.
					old := strings.Replace(string(desired.body), "<integer>10</integer>", "<integer>11</integer>", 1)
					if platform == "linux" {
						old = strings.Replace(string(desired.body), "RestartSec=5", "RestartSec=6", 1)
					} else if platform == "windows" {
						// Earlier connector versions wrote UTF-8 task files. Decode
						// first so the old-template fixture actually differs.
						old = decodedServiceDefinition(t, platform, desired.body)
						old = strings.Replace(old, `encoding="UTF-16"`, `encoding="UTF-8"`, 1)
						old = strings.Replace(old, "Managed by obs-agent-connector", "Managed by an earlier obs-agent-connector", 1)
					}
					owner, err := s.checkOwner(p)
					if err != nil || owner == nil {
						t.Fatalf("read owner: %#v, %v", owner, err)
					}
					owner.DefinitionHash = fmt.Sprintf("%x", sha256.Sum256([]byte(old)))
					body, err := json.Marshal(owner)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(p.owner, body, 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(p.definition, []byte(old), 0600); err != nil {
						t.Fatal(err)
					}
				}
				before := len(r.calls)
				if err := s.Reconcile(); err != nil {
					t.Fatal(err)
				}
				calls := strings.Join(r.calls[before:], "\n")
				load := "launchctl bootstrap "
				if platform == "linux" {
					load = "systemctl --user enable --now "
				} else if platform == "windows" {
					load = "schtasks.exe /Create "
				}
				if !strings.Contains(calls, load) || !r.registered {
					t.Fatalf("missing or changed task was not registered: %s", calls)
				}
				actual, err := os.ReadFile(p.definition)
				if err != nil || string(actual) != string(desired.body) {
					t.Fatal("service definition was not restored to the current template")
				}
			})
		}
	}
}
