package receiver

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pausedRelocationService(t *testing.T, platform string) (Service, *serviceCommandRecorder, servicePaths, serviceFileSnapshot) {
	t.Helper()
	s, recorder := testUserService(t, platform)
	s.runner = func(name string, args ...string) ([]byte, error) {
		line := name + " " + strings.Join(args, " ")
		if name == "powershell.exe" && strings.Contains(line, "ObjectNotFound") {
			recorder.calls = append(recorder.calls, line)
			if recorder.registered {
				return []byte("registered"), nil
			}
			return []byte("not-found"), nil
		}
		return recorder.run(name, args...)
	}
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	p, err := s.paths()
	if err != nil {
		t.Fatal(err)
	}
	owner := snapshotServiceFile(t, p.owner)
	s.Executable = filepath.Join(s.homeDir, "relocated", "obs-agent-connector")
	if err := os.MkdirAll(filepath.Dir(s.Executable), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Executable, []byte("relocated binary"), 0700); err != nil {
		t.Fatal(err)
	}
	return s, recorder, p, owner
}

func TestPausedServiceRelocationWaitsForActiveDemandAndReadiness(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			s, recorder, p, owner := pausedRelocationService(t, platform)
			cfg, err := LoadConfig(s.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Enabled = false
			if err = SaveConfig(s.ConfigPath, cfg); err != nil {
				t.Fatal(err)
			}
			config := snapshotServiceFile(t, s.ConfigPath)
			before := len(recorder.calls)
			if err = s.Reconcile(); err != nil {
				t.Fatal("inactive install could not coexist with its dormant old executable", err)
			}
			owner.assertUnchanged(t, p.owner)
			config.assertUnchanged(t, s.ConfigPath)
			assertNoServiceReregistration(t, recorder.calls[before:])
			if recorder.registered || fileExists(p.definition) {
				t.Fatal("inactive relocation started a receiver")
			}
			cfg.Enabled = true
			if err = SaveConfig(s.ConfigPath, cfg); err != nil {
				t.Fatal(err)
			}
			s.ready = func(Config) error {
				owner.assertUnchanged(t, p.owner)
				return nil
			}
			if err = s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			newExecutable, err := canonicalServicePath(s.Executable)
			if err != nil {
				t.Fatal(err)
			}
			var updated serviceDefinition
			body, err := os.ReadFile(p.owner)
			if err != nil || json.Unmarshal(body, &updated) != nil {
				t.Fatal("cannot read relocated ownership", err)
			}
			if updated.Executable != newExecutable || updated.Paused || !recorder.registered || updated.ConfigPath != p.config || updated.ConnectorConfig != p.connectorConfig {
				t.Fatal("successful relocation did not retain config/user ownership")
			}
			definition, err := os.ReadFile(p.definition)
			if err != nil || !strings.Contains(decodedServiceDefinition(t, platform, definition), newExecutable) {
				t.Fatal("relocated task still points to the old executable", err)
			}
		})
	}
}

func TestPausedServiceRelocationRetainsOwnerOnStartupFailure(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		for _, failure := range []string{"load", "readiness"} {
			t.Run(platform+"/"+failure, func(t *testing.T) {
				s, recorder, p, owner := pausedRelocationService(t, platform)
				if failure == "load" {
					recorder.failLoad = true
				} else {
					s.ready = func(Config) error { return errors.New("fixture readiness failure") }
				}
				if err := s.Reconcile(); err == nil {
					t.Fatal("failed relocation was reported successful")
				}
				owner.assertUnchanged(t, p.owner)
				if recorder.registered || fileExists(p.definition) {
					t.Fatal("failed relocation left a registered replacement")
				}
				recorder.failLoad = false
				s.ready = func(Config) error { return nil }
				if err := s.Reconcile(); err != nil {
					t.Fatal("paused ownership could not retry relocation", err)
				}
			})
		}
	}
}

func TestPausedServiceRelocationRefusesUnverifiedOwnership(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		for _, scenario := range []string{"active-owner", "definition-present", "registered", "manager-error", "different-config", "different-platform", "invalid-digest", "missing-executable", "relative-executable"} {
			t.Run(platform+"/"+scenario, func(t *testing.T) {
				s, recorder, p, _ := pausedRelocationService(t, platform)
				body, err := os.ReadFile(p.owner)
				if err != nil {
					t.Fatal(err)
				}
				var owner serviceDefinition
				if err = json.Unmarshal(body, &owner); err != nil {
					t.Fatal(err)
				}
				switch scenario {
				case "active-owner":
					owner.Paused = false
				case "definition-present":
					if err = os.MkdirAll(filepath.Dir(p.definition), 0700); err != nil {
						t.Fatal(err)
					}
					if err = os.WriteFile(p.definition, []byte("must remain untouched"), 0600); err != nil {
						t.Fatal(err)
					}
				case "registered":
					recorder.registered = true
				case "manager-error":
					s.runner = func(string, ...string) ([]byte, error) { return nil, errors.New("fixture access denied") }
				case "different-config":
					cfg, err := LoadConfig(s.ConfigPath)
					if err != nil {
						t.Fatal(err)
					}
					s.ConfigPath = filepath.Join(s.homeDir, "other-receiver.json")
					if err = SaveConfig(s.ConfigPath, cfg); err != nil {
						t.Fatal(err)
					}
				case "different-platform":
					owner.Platform = "other"
				case "invalid-digest":
					owner.ExecutableHash = "invalid"
				case "missing-executable":
					owner.Executable = ""
				case "relative-executable":
					owner.Executable = "bin/obs-agent-connector"
				}
				body, err = json.MarshalIndent(owner, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(p.owner, body, 0600); err != nil {
					t.Fatal(err)
				}
				original := snapshotServiceFile(t, p.owner)
				before := len(recorder.calls)
				if err = s.Reconcile(); err == nil {
					t.Fatal("unverified receiver owner was taken over")
				}
				original.assertUnchanged(t, p.owner)
				assertNoServiceReregistration(t, recorder.calls[before:])
			})
		}
	}
}

func TestWindowsRegistrationAbsenceRequiresAvailableManager(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		err          error
		absent       bool
	}{
		{name: "missing task", output: "not-found", absent: true},
		{name: "registered task", output: "registered"},
		{name: "missing cmdlet", err: errors.New("Get-ScheduledTask is unavailable")},
		{name: "access denied", err: errors.New("access denied")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Service{runner: func(name string, args ...string) ([]byte, error) {
				if name != "powershell.exe" || len(args) == 0 {
					t.Fatal("registration check did not use the Windows manager probe")
				}
				script := args[len(args)-1]
				lookup := strings.Index(script, "Get-Command Get-ScheduledTask -ErrorAction Stop")
				try := strings.Index(script, "try {")
				if lookup < 0 || try <= lookup {
					t.Fatal("missing manager could be caught as an absent task")
				}
				return []byte(tc.output), tc.err
			}}
			absent, err := s.registrationAbsent(servicePaths{platform: "windows", id: "fixture-receiver"})
			if absent != tc.absent || (err != nil) != (tc.err != nil) {
				t.Fatalf("absent=%t err=%v for manager result %q/%v", absent, err, tc.output, tc.err)
			}
		})
	}
}
