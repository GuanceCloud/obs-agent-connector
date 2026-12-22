package receiver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestListenAddressErrorPreservesBindCause(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		inUse bool
	}{
		{"address in use", syscall.EADDRINUSE, true},
		{"Windows address in use", syscall.Errno(10048), true},
		{"permission denied", syscall.EACCES, false},
		{"Windows access or reserved port", syscall.Errno(10013), false},
		{"address unavailable", syscall.EADDRNOTAVAIL, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := &net.OpError{Op: "listen", Net: "tcp", Err: &os.SyscallError{Syscall: "bind", Err: tc.cause}}
			err := fmt.Errorf("start: %w", &ListenAddressError{Address: "127.0.0.1:14318", Err: cause})
			var bind *ListenAddressError
			if !errors.As(err, &bind) || bind.InUse() != tc.inUse || !errors.Is(err, tc.cause) {
				t.Fatalf("bind cause or classification lost: %v", err)
			}
			if tc.inUse {
				if bind.Error() != "shared receiver cannot start because 127.0.0.1:14318 is already in use" {
					t.Fatal(bind)
				}
			} else if strings.Contains(bind.Error(), "already in use") || !strings.Contains(bind.Error(), cause.Error()) {
				t.Fatalf("different bind error mislabeled: %v", err)
			}
		})
	}
}

func TestServeReportsTypedOccupiedListenAddress(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	s := testReceiver(t, Config{Listen: busy.Addr().String(), Endpoint: "http://127.0.0.1:1"})
	err = s.Serve(context.Background())
	var bind *ListenAddressError
	var op *net.OpError
	if !errors.As(err, &bind) || !bind.InUse() || bind.Address != busy.Addr().String() || bind.ConfigPath != "" || !errors.As(err, &op) {
		t.Fatalf("actual bind failure did not preserve address and cause: %v", err)
	}
}

func TestServiceListenPreflightPreservesFreshAndPausedState(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		for _, paused := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/paused=%t", platform, paused), func(t *testing.T) {
				s, recorder := testUserService(t, platform)
				if paused {
					if err := s.Reconcile(); err != nil {
						t.Fatal(err)
					}
					if err := s.Stop(); err != nil {
						t.Fatal(err)
					}
				}
				busy, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer busy.Close()
				cfg, err := LoadConfig(s.ConfigPath)
				if err != nil {
					t.Fatal(err)
				}
				cfg.Listen = busy.Addr().String()
				cfg.Consumers = map[string]Consumer{"other-agent": {Enabled: true, ConfigFile: filepath.Join(s.homeDir, "other-agent", "gtrace.json")}}
				if err = SaveConfig(s.ConfigPath, cfg); err != nil {
					t.Fatal(err)
				}
				p, err := s.paths()
				if err != nil {
					t.Fatal(err)
				}
				config := snapshotServiceFile(t, p.config)
				var owner serviceFileSnapshot
				if paused {
					owner = snapshotServiceFile(t, p.owner)
				}
				s.listenCheck = nil // Exercise a real ephemeral occupied socket.
				before := len(recorder.calls)
				err = s.Reconcile()
				var bind *ListenAddressError
				if !errors.As(err, &bind) || !bind.InUse() || bind.Address != cfg.Listen || bind.ConfigPath != p.config {
					t.Fatalf("missing actionable occupied-address error: %v", err)
				}
				config.assertUnchanged(t, p.config)
				if paused {
					owner.assertUnchanged(t, p.owner)
				} else if fileExists(p.owner) {
					t.Fatal("fresh preflight failure wrote ownership")
				}
				if fileExists(p.definition) || recorder.registered {
					t.Fatal("preflight failure registered a service")
				}
				assertNoServiceReregistration(t, recorder.calls[before:])
				connection, err := net.DialTimeout("tcp", cfg.Listen, time.Second)
				if err != nil {
					t.Fatal("preflight interrupted the existing listener", err)
				}
				_ = connection.Close()
			})
		}
	}
}

func TestServiceListenPreflightPreservesDifferentBindError(t *testing.T) {
	s, recorder := testUserService(t, "linux")
	s.listenCheck = func(string) error { return &os.SyscallError{Syscall: "bind", Err: syscall.EACCES} }
	err := s.Reconcile()
	var bind *ListenAddressError
	if !errors.As(err, &bind) || bind.InUse() || !errors.Is(err, syscall.EACCES) || strings.Contains(err.Error(), "already in use") {
		t.Fatalf("permission error mislabeled or lost: %v", err)
	}
	p, _ := s.paths()
	if fileExists(p.owner) || fileExists(p.definition) || recorder.registered {
		t.Fatal("failed bind check wrote service state")
	}
}

func TestServiceListenPreflightDoesNotProbeHealthyOwnedReceiver(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			s, recorder := testUserService(t, platform)
			cfg, err := LoadConfig(s.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			cfg.AuthToken = strings.Repeat("a", 32)
			var healthChecks atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/health" || r.Header.Get("Authorization") != "Bearer "+cfg.AuthToken {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				healthChecks.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]string{"service": serviceOwner, "status": "ready", "fingerprint": ConfigFingerprint(cfg)})
			}))
			defer server.Close()
			cfg.Listen = server.Listener.Addr().String()
			if err = SaveConfig(s.ConfigPath, cfg); err != nil {
				t.Fatal(err)
			}
			server.Start()
			if err = s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			p, _ := s.paths()
			owner := snapshotServiceFile(t, p.owner)
			definition := snapshotServiceFile(t, p.definition)
			before := len(recorder.calls)
			s.ready = nil // Authenticate the real already-bound health endpoint.
			s.listenCheck = func(string) error {
				t.Error("healthy owned listener was checked as a foreign conflict")
				return syscall.EADDRINUSE
			}
			if err = s.Reconcile(); err != nil {
				t.Fatal(err)
			}
			allowed := ""
			if platform == "windows" {
				allowed = "schtasks.exe /Change /TN " + p.id + " /ENABLE"
			}
			if healthChecks.Load() != 1 || strings.Join(recorder.calls[before:], "\n") != allowed {
				t.Fatal("healthy receiver was restarted or not authenticated", recorder.calls[before:])
			}
			owner.assertUnchanged(t, p.owner)
			definition.assertUnchanged(t, p.definition)
		})
	}
}

func TestServiceListenPreflightSkipsDisabledReceiver(t *testing.T) {
	s, recorder := testUserService(t, "linux")
	cfg, err := LoadConfig(s.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Enabled = false
	if err = SaveConfig(s.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	s.listenCheck = func(string) error {
		t.Error("disabled receiver checked a listener")
		return syscall.EADDRINUSE
	}
	if err = s.Reconcile(); err != nil || len(recorder.calls) != 0 {
		t.Fatal("disabled receiver touched its service manager", err, recorder.calls)
	}
}
