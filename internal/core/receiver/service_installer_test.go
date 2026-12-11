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

// These tests execute a copied installer against local archives and fake
// binaries. They never invoke a real service manager or access the network.
func TestServiceUnixInstallerLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix installer")
	}
	for _, tc := range []struct {
		name, newCapability                 string
		owned, failPrepare, failNew, legacy bool
	}{
		{name: "in-place upgrade custom owned config", owned: true, newCapability: "true"},
		{name: "older downloaded binary preserves stop compatibility", owned: true},
		{name: "non-JSON successful capability probe preserves stop compatibility", owned: true, newCapability: "help"},
		{name: "false capability preserves stop compatibility", owned: true, newCapability: "false"},
		{name: "binary-only hook integration custom connector env", newCapability: "true"},
		{name: "in-place failed restart restores previous binary", owned: true, failNew: true, newCapability: "true"},
		{name: "older downloaded failed restart restores previous binary", owned: true, failNew: true},
		{name: "stop failure never replaces binary", owned: true, failPrepare: true},
		{name: "legacy binary upgrade", legacy: true, newCapability: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			bin := filepath.Join(home, "install bin")
			fixtures := filepath.Join(home, "fixtures")
			tools := filepath.Join(home, "test tools")
			for _, p := range []string{bin, fixtures, tools} {
				if err := os.MkdirAll(p, 0700); err != nil {
					t.Fatal(err)
				}
			}
			old := installerTestBinary("old", tc.legacy, "")
			next := installerTestBinary("new", false, tc.newCapability)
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
			_, _ = tw.Write([]byte(next))
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			archiveBody, _ := os.ReadFile(archive)
			digest := sha256.Sum256(archiveBody)
			_ = os.WriteFile(filepath.Join(fixtures, "SHA256SUMS"), []byte(fmt.Sprintf("%x  %s\n", digest, asset)), 0600)
			curl := `#!/bin/sh
out=""
while [ "$#" -gt 0 ]; do
  case "$1" in -o) shift; out="$1" ;; http*) url="$1" ;; esac
  shift
done
name="${url##*/}"; name="${name%%\?*}"
cp "$TEST_RECEIVER_FIXTURES/$name" "$out"
`
			_ = os.WriteFile(filepath.Join(tools, "curl"), []byte(curl), 0755)
			body, err := os.ReadFile(filepath.Join("..", "..", "..", "scripts", "install.sh"))
			if err != nil {
				t.Fatal(err)
			}
			script := filepath.Join(home, "install.sh")
			_ = os.WriteFile(script, body, 0700)
			if tc.owned {
				p := filepath.Join(home, ".obs-agent-connector", "receiver", "service-owner.json")
				_ = os.MkdirAll(filepath.Dir(p), 0700)
				_ = os.WriteFile(p, []byte("test-owned"), 0600)
			}
			log := filepath.Join(home, "calls.log")
			connectorConfig := filepath.Join(home, "custom config", "connector.json")
			preserved := map[string]string{
				connectorConfig: `{"customer":"connector settings","endpoint":"https://example.invalid"}`,
				filepath.Join(home, ".obs-agent-connector", "claude", "gtrace.json"): `{"enabled":true,"customer":"other Agent settings"}`,
			}
			if tc.owned {
				preserved[filepath.Join(home, ".obs-agent-connector", "receiver", "config.json")] = `{"enabled":true,"listen":"127.0.0.1:24318","customer":"receiver settings"}`
			}
			for path, body := range preserved {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", script, "--binary-only", "--version", "test", "--install-dir", bin, "--download-base-url", "https://fixtures.invalid/releases")
			cmd.Env = append(os.Environ(), "HOME="+home, "SHELL=/bin/sh", "PATH="+tools+string(os.PathListSeparator)+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "OBS_AGENT_CONNECTOR_CONFIG="+connectorConfig, "TEST_RECEIVER_FIXTURES="+fixtures, "TEST_RECEIVER_COMMAND_LOG="+log, fmt.Sprintf("TEST_RECEIVER_FAIL_PREPARE=%t", tc.failPrepare), fmt.Sprintf("TEST_RECEIVER_FAIL_NEW=%t", tc.failNew))
			out, err := cmd.CombinedOutput()
			if (err != nil) != (tc.failNew || tc.failPrepare) {
				t.Fatalf("installer err=%v output=%s", err, out)
			}
			got, _ := os.ReadFile(target)
			if tc.failNew || tc.failPrepare {
				if string(got) != old {
					t.Fatalf("old binary was not preserved: %s\n%s", got, out)
				}
			} else if string(got) != next {
				t.Fatal("new binary not installed")
			}
			calls, _ := os.ReadFile(log)
			lines := string(calls)
			wantOldStop := !tc.legacy && tc.newCapability != "true"
			if strings.Contains(lines, "old prepare-upgrade\n") != wantOldStop {
				t.Fatalf("old stop does not match new binary capability: %s", lines)
			}
			if tc.failNew {
				newReconcile := strings.Index(lines, "new reconcile\n")
				stopNew := strings.Index(lines, "new prepare-upgrade\n")
				resumeOld := strings.Index(lines, "old reconcile\n")
				if newReconcile < 0 || stopNew <= newReconcile || resumeOld <= stopNew {
					t.Fatalf("missing rollback lifecycle: %s", lines)
				}
			} else if !tc.failPrepare {
				want := "new reconcile\n"
				if !tc.owned {
					want = "new reconcile --config " + filepath.Join(filepath.Dir(connectorConfig), "receiver", "config.json") + "\n"
				}
				if !strings.Contains(lines, want) {
					t.Fatalf("missing reconcile %q: %s", want, lines)
				}
			}
			if !tc.owned && strings.Contains(lines, "new prepare-upgrade\n") {
				t.Fatalf("Hook-only installation stopped a receiver: %s", lines)
			}
			for path, want := range preserved {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Fatalf("installer changed preserved configuration %s: %v", path, err)
				}
			}
			if !tc.owned {
				if _, err := os.Stat(filepath.Join(home, ".obs-agent-connector", "receiver")); !os.IsNotExist(err) {
					t.Fatal("Hook-only installation created receiver state")
				}
			}
		})
	}
}

func installerTestBinary(version string, legacy bool, capability string) string {
	legacyFlag := "false"
	if legacy {
		legacyFlag = "true"
	}
	return "#!/bin/sh\n# version=" + version + "\n" + `if [ "$1" = receiver ] && [ "$2" = --help ]; then
  if [ ` + legacyFlag + ` = true ]; then exit 1; else exit 0; fi
fi
if [ "$1" = receiver ] && [ "$2" = capabilities ]; then
  case '` + capability + `' in
    true) printf '%s\n' '{"in_place_restart":true}'; exit 0 ;;
    false) printf '%s\n' '{"in_place_restart":false}'; exit 0 ;;
    help) printf '%s\n' 'Unknown command. Receiver help follows.'; exit 0 ;;
    *) exit 1 ;;
  esac
fi
if [ "$1" = receiver ]; then
  shift
  printf '%s %s\n' '` + version + `' "$*" >> "$TEST_RECEIVER_COMMAND_LOG"
  if [ "$1" = prepare-upgrade ] && [ '` + version + `' = old ] && [ "$TEST_RECEIVER_FAIL_PREPARE" = true ]; then exit 1; fi
  if [ "$1" = reconcile ] && [ '` + version + `' = new ] && [ "$TEST_RECEIVER_FAIL_NEW" = true ]; then exit 1; fi
  exit 0
fi
exit 0
`
}
