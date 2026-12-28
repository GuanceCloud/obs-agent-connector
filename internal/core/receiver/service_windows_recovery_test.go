package receiver

import (
	"bytes"
	"encoding/xml"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWindowsRecoveryTriggerIsStableIndefiniteAndSingleInstance(t *testing.T) {
	s, _ := testUserService(t, "windows")
	p, err := s.paths()
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.definition(p)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.definition(p)
	if err != nil || !bytes.Equal(first, second) {
		t.Fatal("generating a recovery trigger changed the service fingerprint", err)
	}
	var task struct {
		Triggers struct {
			LogonTrigger struct {
				UserID string `xml:"UserId"`
			}
			TimeTrigger struct {
				StartBoundary string
				EndBoundary   string
				Enabled       bool
				Repetition    struct {
					Interval          string
					Duration          string
					StopAtDurationEnd bool
				}
			}
		}
		Settings struct{ MultipleInstancesPolicy string }
	}
	text := strings.Replace(decodedServiceDefinition(t, "windows", first), `encoding="UTF-16"`, `encoding="UTF-8"`, 1)
	if err := xml.Unmarshal([]byte(text), &task); err != nil {
		t.Fatal(err)
	}
	trigger := task.Triggers.TimeTrigger
	start, err := time.Parse(time.RFC3339, trigger.StartBoundary)
	if err != nil || !start.Before(time.Now()) || !trigger.Enabled {
		t.Fatal("recovery is not scheduled for the current login session", err)
	}
	if trigger.Repetition.Interval != "PT1M" || trigger.Repetition.Duration != "" || trigger.EndBoundary != "" || trigger.Repetition.StopAtDurationEnd {
		t.Fatal("recovery expires or stops a long-running receiver")
	}
	if task.Settings.MultipleInstancesPolicy != "IgnoreNew" || task.Triggers.LogonTrigger.UserID == "" {
		t.Fatal("recovery can overlap a healthy receiver or lost user-logon startup")
	}
}

func assertWindowsRecoveryOrder(t *testing.T, calls []string, commands ...string) {
	t.Helper()
	last := -1
	for _, command := range commands {
		found := -1
		for i := last + 1; i < len(calls); i++ {
			if strings.HasPrefix(calls[i], command) {
				found = i
				break
			}
		}
		if found < 0 {
			t.Fatalf("missing ordered recovery operation %q in %v", command, calls)
		}
		last = found
	}
}

func TestWindowsRecoveryIsSuspendedDuringIntentionalRestartAndStop(t *testing.T) {
	s, r := testUserService(t, "windows")
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	p, _ := s.paths()
	definition := snapshotServiceFile(t, p.definition)
	if err := os.WriteFile(s.Executable, []byte("replacement executable"), 0700); err != nil {
		t.Fatal(err)
	}
	before := len(r.calls)
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	assertNoServiceReregistration(t, r.calls[before:])
	assertWindowsRecoveryOrder(t, r.calls[before:],
		"schtasks.exe /Change /TN "+p.id+" /DISABLE",
		"schtasks.exe /End /TN "+p.id,
		"powershell.exe ",
		"schtasks.exe /Change /TN "+p.id+" /ENABLE",
		"schtasks.exe /Run /TN "+p.id)
	definition.assertUnchanged(t, p.definition)
	before = len(r.calls)
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	assertWindowsRecoveryOrder(t, r.calls[before:],
		"schtasks.exe /Change /TN "+p.id+" /DISABLE",
		"schtasks.exe /End /TN "+p.id,
		"powershell.exe ",
		"schtasks.exe /Delete /TN "+p.id)
	if r.registered {
		t.Fatal("intentional stop retained automatic recovery")
	}
}

func TestWindowsRecoveryRestartFailureDoesNotRaceAnOldOrUnverifiedProcess(t *testing.T) {
	for _, phase := range []string{"disable", "wait-stopped", "enable"} {
		t.Run(phase, func(t *testing.T) {
			s, r := testUserService(t, "windows")
			if err := s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			p, _ := s.paths()
			owner := snapshotServiceFile(t, p.owner)
			definition := snapshotServiceFile(t, p.definition)
			if err := os.WriteFile(s.Executable, []byte("new receiver"), 0700); err != nil {
				t.Fatal(err)
			}
			s.runner = func(name string, args ...string) ([]byte, error) {
				out, err := r.run(name, args...)
				line := name + " " + strings.Join(args, " ")
				if phase == "wait-stopped" && name == "powershell.exe" ||
					phase == "disable" && strings.HasSuffix(line, " /DISABLE") ||
					phase == "enable" && strings.HasSuffix(line, " /ENABLE") {
					return nil, errors.New("synthetic task control failure")
				}
				return out, err
			}
			before := len(r.calls)
			if err := s.Reconcile(); err == nil {
				t.Fatal("failed task control was acknowledged as a successful restart")
			}
			for _, call := range r.calls[before:] {
				if call == "schtasks.exe /Run /TN "+p.id {
					t.Fatal("receiver was run after a task-control failure")
				}
			}
			owner.assertUnchanged(t, p.owner)
			definition.assertUnchanged(t, p.definition)
		})
	}
}

func TestWindowsHealthyReconcileRestoresRecoveryAfterFailedRestart(t *testing.T) {
	s, r := testUserService(t, "windows")
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	p, _ := s.paths()
	owner := snapshotServiceFile(t, p.owner)
	definition := snapshotServiceFile(t, p.definition)
	healthy, recoveryEnabled := false, true
	s.ready = func(Config) error {
		if !healthy {
			return errors.New("temporary readiness failure")
		}
		return nil
	}
	s.runner = func(name string, args ...string) ([]byte, error) {
		out, err := r.run(name, args...)
		line := name + " " + strings.Join(args, " ")
		if strings.HasSuffix(line, " /DISABLE") {
			recoveryEnabled = false
		}
		if name == "powershell.exe" {
			return nil, errors.New("could not confirm stopped task")
		}
		if strings.HasSuffix(line, " /ENABLE") {
			recoveryEnabled = true
		}
		return out, err
	}
	if err := s.Reconcile(); err == nil || recoveryEnabled {
		t.Fatal("test did not reach the disabled-task failed-restart state")
	}
	healthy = true
	before := len(r.calls)
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if !recoveryEnabled {
		t.Fatal("healthy fast path left crash recovery disabled")
	}
	assertNoServiceReregistration(t, r.calls[before:])
	for _, call := range r.calls[before:] {
		if strings.Contains(call, " /End ") || strings.Contains(call, " /Run ") {
			t.Fatal("restoring recovery restarted the healthy instance")
		}
	}
	owner.assertUnchanged(t, p.owner)
	definition.assertUnchanged(t, p.definition)
}

func TestWindowsHealthyReconcileReportsDisabledRecoveryManagerFailure(t *testing.T) {
	s, r := testUserService(t, "windows")
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	s.runner = func(name string, args ...string) ([]byte, error) {
		out, err := r.run(name, args...)
		if strings.HasSuffix(name+" "+strings.Join(args, " "), " /ENABLE") {
			return nil, errors.New("task cannot be enabled")
		}
		return out, err
	}
	if err := s.Reconcile(); err == nil || !strings.Contains(err.Error(), "enable receiver recovery task") {
		t.Fatal("healthy process hid a failure to restore its recovery task", err)
	}
}

func TestWindowsStopRetainsOwnershipWhenTaskAbsenceCannotBeVerified(t *testing.T) {
	s, r := testUserService(t, "windows")
	if err := s.Reconcile(); err != nil {
		t.Fatal(err)
	}
	p, _ := s.paths()
	owner := snapshotServiceFile(t, p.owner)
	definition := snapshotServiceFile(t, p.definition)
	config := snapshotServiceFile(t, p.config)
	s.runner = func(name string, args ...string) ([]byte, error) {
		out, err := r.run(name, args...)
		if name == "powershell.exe" {
			return nil, errors.New("task manager access denied")
		}
		return out, err
	}
	before := len(r.calls)
	if err := s.Stop(); err == nil || !strings.Contains(err.Error(), "verify receiver task") {
		t.Fatal("unavailable task manager was treated as absent recovery registration", err)
	}
	for _, call := range r.calls[before:] {
		if strings.Contains(call, " /Change ") || strings.Contains(call, " /End ") || strings.Contains(call, " /Delete ") {
			t.Fatal("unverified registration was modified", call)
		}
	}
	owner.assertUnchanged(t, p.owner)
	definition.assertUnchanged(t, p.definition)
	config.assertUnchanged(t, p.config)
	if !r.registered {
		t.Fatal("task manager failure erased the existing registration")
	}
}

func TestWindowsRegistrationDoesNotTakeOverAnUnverifiedTask(t *testing.T) {
	for _, paused := range []bool{false, true} {
		for _, state := range []string{"unavailable", "registered"} {
			t.Run(map[bool]string{false: "fresh", true: "paused"}[paused]+"/"+state, func(t *testing.T) {
				s, r := testUserService(t, "windows")
				if paused {
					if err := s.Reconcile(); err != nil {
						t.Fatal(err)
					}
					if err := s.Stop(); err != nil {
						t.Fatal(err)
					}
				}
				p, _ := s.paths()
				var originalOwner serviceFileSnapshot
				if paused {
					originalOwner = snapshotServiceFile(t, p.owner)
				}
				before := len(r.calls)
				s.runner = func(name string, args ...string) ([]byte, error) {
					out, err := r.run(name, args...)
					if name == "powershell.exe" {
						if state == "unavailable" {
							return nil, errors.New("task manager access denied")
						}
						return []byte("registered"), nil
					}
					return out, err
				}
				if err := s.Reconcile(); err == nil {
					t.Fatal("unverified or unowned task was taken over")
				}
				for _, call := range r.calls[before:] {
					if name := strings.Fields(call); len(name) > 1 && name[0] == "schtasks.exe" && name[1] != "/Query" {
						t.Fatal("existing task was modified without positive ownership", call)
					}
				}
				if fileExists(p.definition) {
					t.Fatal("failed registration wrote a service definition")
				}
				if paused {
					originalOwner.assertUnchanged(t, p.owner)
				} else if fileExists(p.owner) {
					t.Fatal("failed fresh registration claimed the unverified task")
				}
			})
		}
	}
}
