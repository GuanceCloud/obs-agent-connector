package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	ompbridge "github.com/GuanceCloud/obs-agent-connector/internal/adapters/omp/bridge"
	pibridge "github.com/GuanceCloud/obs-agent-connector/internal/adapters/pi/bridge"
)

func TestPrivacyNativeBridge(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is needed to replay native extension events")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	connector := filepath.Join(t.TempDir(), "obs-agent-connector")
	if runtime.GOOS == "windows" {
		connector += ".exe"
	}
	build := exec.CommandContext(ctx, filepath.Join(runtime.GOROOT(), "bin", "go"),
		"build", "-o", connector, "../../cmd/obs-agent-connector")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build native hook executable: %v\n%s", err, output)
	}

	for _, adapter := range []struct{ name, source string }{
		{"omp", ompbridge.Extension},
		{"pi", pibridge.Extension},
	} {
		t.Run(adapter.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			policyPath := filepath.Join(home, "connector.json")
			t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", policyPath)
			writeFile(t, policyPath, []byte(redactionPolicy))

			endpoint, requests := startReceiver(t, false, func(path string) {
				if path == tracePath {
					checkNativeHandoff(t, filepath.Join(home, "state", "queue"))
				}
			})
			cfg := filepath.Join(home, "runtime.json")
			writeRuntimeConfig(t, cfg, endpoint, "full")
			executable, _ := json.Marshal(connector)
			configFile, _ := json.Marshal(cfg)
			extension := strings.NewReplacer(
				"__CONNECTOR_EXECUTABLE__", string(executable),
				"__CONNECTOR_CONFIG__", string(configFile),
			).Replace(adapter.source)
			module := filepath.Join(home, "extension.mjs")
			writeFile(t, module, []byte(extension))

			replay := exec.CommandContext(ctx, node, filepath.Join("testdata", "privacy-native-replay.mjs"), module)
			if output, err := replay.CombinedOutput(); err != nil {
				t.Fatalf("replay native extension events: %v\n%s", err, output)
			}

			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				if attempts := requests(); len(attempts) >= 2 {
					got := decodeUpload(t, attempts)
					got.assertMetadata(t)
					got.assertRedacted(t)
					got.assertTraceMarker(t, "privacy-attachment-marker", false)
					return
				}
				select {
				case <-deadline.C:
					t.Fatalf("native bridge exported %d of 2 signals", len(requests()))
				case <-ticker.C:
				}
			}
		})
	}
}

func checkNativeHandoff(t *testing.T, dir string) {
	t.Helper()
	snapshots, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(snapshots) != 1 {
		t.Error("expected one persisted native handoff while exporting")
		return
	}
	body, err := os.ReadFile(snapshots[0])
	if err != nil {
		t.Error("cannot read persisted native handoff")
		return
	}
	for _, marker := range []string{phone, credential, "privacy-assistant-marker", "privacy-attachment-marker"} {
		if bytes.Contains(body, []byte(marker)) {
			t.Errorf("forbidden fixture marker %q persisted in native handoff", marker)
		}
	}
	for _, marker := range []string{"privacy-user-marker [REDACTED]", "fixture-value-replaced", "fixture_credential"} {
		if !bytes.Contains(body, []byte(marker)) {
			t.Errorf("missing expected fixture marker %q in persisted native handoff", marker)
		}
	}
}
