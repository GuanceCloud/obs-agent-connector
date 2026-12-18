package receiver

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestServiceUnixInstallerUsesVerifiedCandidateForPausedOwner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix installer")
	}
	for _, scenario := range []string{"paused", "active", "unknown", "refused", "bad-checksum", "reconcile-failure"} {
		t.Run(scenario, func(t *testing.T) {
			home := t.TempDir()
			bin, fixtures, tools := filepath.Join(home, "install bin"), filepath.Join(home, "fixtures"), filepath.Join(home, "tools")
			for _, path := range []string{bin, fixtures, tools} {
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			old := installerTestBinary("old", true)
			next := `#!/bin/sh
if [ "$1" = receiver ] && [ "$2" = --help ]; then exit 0; fi
if [ "$1" = receiver ]; then
  shift
  printf 'candidate %s\n' "$*" >> "$TEST_RECEIVER_COMMAND_LOG"
  case "$1" in
    prepare-upgrade)
      # The core owns these checks; model its explicit success/refusal here.
      # A forced default --config would silently select a different receiver.
      [ "$#" -eq 1 ] || exit 9
      case "$TEST_RECEIVER_SCENARIO" in paused|reconcile-failure) exit 0 ;; *) exit 8 ;; esac
      ;;
    reconcile) [ "$TEST_RECEIVER_SCENARIO" != reconcile-failure ] || exit 7 ;;
  esac
fi
exit 0
`
			target := filepath.Join(bin, "obs-agent-connector")
			if err := os.WriteFile(target, []byte(old), 0755); err != nil {
				t.Fatal(err)
			}
			asset := "obs-agent-connector-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
			archive := filepath.Join(fixtures, asset)
			f, err := os.Create(archive)
			if err != nil {
				t.Fatal(err)
			}
			gz := gzip.NewWriter(f)
			tw := tar.NewWriter(gz)
			if err = tw.WriteHeader(&tar.Header{Name: strings.TrimSuffix(asset, ".tar.gz"), Mode: 0755, Size: int64(len(next))}); err != nil {
				t.Fatal(err)
			}
			if _, err = tw.Write([]byte(next)); err != nil {
				t.Fatal(err)
			}
			for _, close := range []func() error{tw.Close, gz.Close, f.Close} {
				if err = close(); err != nil {
					t.Fatal(err)
				}
			}
			body, err := os.ReadFile(archive)
			if err != nil {
				t.Fatal(err)
			}
			digest := fmt.Sprintf("%x", sha256.Sum256(body))
			if scenario == "bad-checksum" {
				digest = strings.Repeat("0", 64)
			}
			if err = os.WriteFile(filepath.Join(fixtures, "SHA256SUMS"), []byte(digest+"  "+asset+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			curl := `#!/bin/sh
while [ "$#" -gt 0 ]; do
  case "$1" in -o) shift; out="$1" ;; http*) url="$1" ;; esac
  shift
done
name="${url##*/}"; name="${name%%\?*}"
cp "$TEST_RECEIVER_FIXTURES/$name" "$out"
`
			if err = os.WriteFile(filepath.Join(tools, "curl"), []byte(curl), 0755); err != nil {
				t.Fatal(err)
			}
			installer, err := os.ReadFile(filepath.Join("..", "..", "..", "scripts", "install.sh"))
			if err != nil {
				t.Fatal(err)
			}
			// The installer can relocate its own script after installation.
			// Execute a disposable copy, never the repository's source file.
			script := filepath.Join(home, "install.sh")
			if err = os.WriteFile(script, installer, 0700); err != nil {
				t.Fatal(err)
			}
			ownerPath := filepath.Join(home, ".obs-agent-connector", "receiver", "service-owner.json")
			customConfig := filepath.Join(home, "old owner custom", "receiver.json")
			connectorConfig := filepath.Join(home, "different installer config", "connector.json")
			preserved := map[string]string{
				ownerPath:       fmt.Sprintf(`{"owner":"obs-agent-connector-receiver","paused":%t,"config_path":%q,"executable":"/different/source/obs-agent-connector"}`, scenario != "active", customConfig),
				customConfig:    `{"enabled":false,"listen":"127.0.0.1:14318"}`,
				connectorConfig: `{"endpoint":"https://customer.invalid","customer":"preserve"}`,
				filepath.Join(home, ".obs-agent-connector", "claude", "gtrace.json"): `{"enabled":true,"customer":"other Agent"}`,
			}
			for path, body := range preserved {
				if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			log := filepath.Join(home, "calls.log")
			cmd := exec.Command("sh", script, "--binary-only", "--version", "test", "--install-dir", bin, "--download-base-url", "https://fixtures.invalid/releases")
			cmd.Env = append(os.Environ(), "HOME="+home, "SHELL=/bin/sh", "PATH="+tools+string(os.PathListSeparator)+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "OBS_AGENT_CONNECTOR_CONFIG="+connectorConfig, "TEST_RECEIVER_FIXTURES="+fixtures, "TEST_RECEIVER_COMMAND_LOG="+log, "TEST_RECEIVER_SCENARIO="+scenario)
			out, err := cmd.CombinedOutput()
			success := scenario == "paused"
			if (err == nil) != success {
				t.Fatalf("unexpected installer outcome: %v\n%s", err, out)
			}
			got, readErr := os.ReadFile(target)
			want := old
			if success {
				want = next
			}
			if readErr != nil || string(got) != want {
				t.Fatal("candidate refusal/failure did not preserve the correct binary", readErr)
			}
			calls, _ := os.ReadFile(log)
			if scenario == "bad-checksum" {
				if len(calls) != 0 || !strings.Contains(string(out), "Checksum verification failed") {
					t.Fatal("unverified candidate was executed")
				}
			} else if !strings.HasPrefix(string(calls), "candidate prepare-upgrade\n") {
				t.Fatalf("verified candidate did not validate recorded ownership before replacement: %s", calls)
			}
			if !success && scenario != "reconcile-failure" && strings.Contains(string(calls), "reconcile") {
				t.Fatal("refused candidate proceeded to reconciliation")
			}
			for path, want := range preserved {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Fatal("installer changed customer configuration or paused ownership", path, err)
				}
			}
		})
	}
}
