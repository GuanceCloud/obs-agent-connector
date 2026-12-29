package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/devin"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
)

func TestDevinLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX version probe fixture")
	}
	for _, mode := range []string{"remove", "purge", "uninstall", "keep", "remove-trailing", "purge-trailing", "uninstall-trailing", "keep-trailing"} {
		t.Run(mode, func(t *testing.T) {
			mode, trailing := strings.CutSuffix(mode, "-trailing")
			home := t.TempDir()
			exe := filepath.Join(home, "new path", "obs-agent-connector")
			isolateUninstall(t, home, exe)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "custom config"))
			t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
			t.Setenv("DEVIN_CLI_PATH", "")
			probe := filepath.Join(home, "devin")
			t.Setenv("DEVIN_BINARY", probe)
			hooks := devin.HooksPath(home)
			config := agentfiles.ConfigPath(home, "devin")
			root := filepath.Dir(config)
			original := []byte(`{"settings":{},"hooks":{"Stop":[{"hooks":[{"type":"command","command":"user-hook"}]}]}} // keep`)
			remaining := original
			if trailing {
				original = []byte("{/* before, */ \"hooks\":{} /* after, */, // trailing,\n}")
				remaining = []byte("{/* before, */  /* after, */ // trailing,\n}")
			}
			write := func(path string, body []byte) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, body, 0700); err != nil {
					t.Fatal(err)
				}
			}
			read := func(path string) []byte {
				t.Helper()
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			run := func(args ...string) string {
				t.Helper()
				var err error
				out := captureStdout(t, func() { err = Run(args) })
				if err != nil || strings.Contains(out, "synthetic-token") {
					t.Fatalf("%s failed or leaked credentials: %v", args[0], err)
				}
				return out
			}
			write(probe, []byte("#!/bin/sh\necho 'devin 3000.18.2 (b22fc24837bd)'\n"))
			write(exe, []byte("fixture"))
			write(hooks, original)
			claude := filepath.Join(home, ".claude", "settings.json")
			write(claude, []byte(`{"hooks":{},"unrelated":true}`))
			write(config, []byte(`{"enabled":false,"headers":{"custom":"preserved"},"debug":true,"resourceAttributes":{"env":"initial"},"unknown":{"keep":true},"privacy":{"enabled":true}}`))
			const agentID = "agid_00000000000000000000000000000042"
			installArgs := []string{"install", "devin", "--yes", "--endpoint", "http://127.0.0.1:1", "--x-token", "synthetic-token",
				"--agent-id", agentID, "--agent-name", "Example Agent", "--tag", "env=fixture",
				"--tag", "user_id=previous", "--tag", "user_id=fixture-user", "--tag", "user_name=Example User",
				"--tag", "agent_id=forged", "--tag", "agent_name=forged", "--tag", "agent_runtime=forged", "--tag", "devin_surface=forged"}
			run(append(installArgs, "--dry-run")...)
			if !bytes.Equal(read(hooks), original) {
				t.Fatal("preview wrote hooks")
			}
			run(installArgs...)
			first := read(hooks)
			run(installArgs...)
			if !bytes.Equal(first, read(hooks)) || bytes.Count(first, []byte(" hook devin ")) != 6 {
				t.Fatal("duplicate hook")
			}
			saved := read(config)
			cfg, err := devin.ResolveConfig(devin.ConfigOptions{Home: home})
			if err != nil {
				t.Fatal(err)
			}
			for key, want := range map[string]string{
				"user_id": "fixture-user", "user_name": "Example User", "env": "fixture",
				"agent_id": agentID, "agent_name": "Example Agent", "agent_runtime": "devin",
			} {
				if cfg.Resource[key] != want {
					t.Errorf("incorrect installed resource attribute %q", key)
				}
			}
			if _, ok := cfg.Resource["devin_surface"]; ok {
				t.Fatal("tag overrode surface evidence")
			}
			for _, v := range []string{"synthetic-token", "preserved", "fixture", "unknown", "privacy", "debug", "v1/write/otel-llm", "v1/write/otel-metrics"} {
				if !bytes.Contains(saved, []byte(v)) {
					t.Fatal("lost field", v)
				}
			}
			// Simulate a relocated connector and verify update works offline.
			moved := filepath.Join(home, "moved connector")
			if err := os.Rename(exe, moved); err != nil {
				t.Fatal(err)
			}
			currentExecutable = func() (string, error) { return moved, nil }
			if err := os.Remove(probe); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(run("status", "devin"), "6 managed handlers") {
				t.Fatal("status")
			}
			if !strings.Contains(run("list"), "devin") {
				t.Fatal("list omitted Devin")
			}
			run("update", "devin", "--yes", "--no-config")
			if !bytes.Equal(read(config), saved) || bytes.Count(read(hooks), []byte("moved connector")) != 6 {
				t.Fatal("update changed config or retained stale hooks")
			}
			var settings map[string]any
			if err := json.Unmarshal(saved, &settings); err != nil || settings["enabled"] != false {
				t.Fatal("existing enabled flag changed")
			}
			for _, cmd := range []string{"enable", "disable"} {
				run(cmd, "devin")
				var got map[string]any
				settings["enabled"] = cmd == "enable"
				if json.Unmarshal(read(config), &got) != nil || !reflect.DeepEqual(settings, got) {
					t.Fatal("toggle changed other fields")
				}
			}
			saved = read(config)
			write(agentfiles.HookLogPath(home, "devin"), []byte("log"))
			for _, name := range []string{"devin.db", "devin.db-wal", "devin.db-shm", "devin.db-journal", "devin-" + strings.Repeat("a", 64) + ".ack"} {
				write(filepath.Join(root, "state", name), []byte("state"))
			}
			switch mode {
			case "remove":
				run("remove", "devin", "--yes")
			case "purge":
				run("remove", "devin", "--yes", "--purge-config")
			case "uninstall":
				run("uninstall", "--yes")
			case "keep":
				run("uninstall", "--yes", "--keep-config")
			}
			if !bytes.Equal(read(hooks), remaining) || string(read(claude)) != `{"hooks":{},"unrelated":true}` {
				t.Fatal("user settings changed")
			}
			if mode == "keep" {
				entries, err := os.ReadDir(root)
				if err != nil || len(entries) != 1 || !bytes.Equal(saved, read(config)) {
					t.Fatal("keep-config failed")
				}
			} else if _, err := os.Lstat(root); !os.IsNotExist(err) {
				t.Fatal("managed files remain")
			}
		})
	}
}
