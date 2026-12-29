package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDevinDiscovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixtures")
	}
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "PATH", "XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		t.Setenv(key, home)
	}
	t.Setenv("DEVIN_BINARY", "")
	t.Setenv("DEVIN_CLI_PATH", "")
	write := func(path, version string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n[ \"$1\" = --version ] || exit 7\necho '"+version+"'\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	cli := filepath.Join(home, "devin")
	bundle := filepath.Join(home, ".local", "share", "devin-desktop", "resources", "app", "extensions", "windsurf", "devin", "bin", "devin")
	official := "devin 3000.18.2 (b22fc24837bd)"
	for _, bad := range []string{"devin 1.3.1", "devin 3000.5.19 (abcdef1234)", "3000.18.2", "devin 3000.18.2 (community)"} {
		write(cli, bad)
		if path, ok := discoverDevin("linux"); ok && path == cli {
			t.Fatal("false discovery", bad)
		}
	}
	write(bundle, official)
	if path, ok := discoverDevin("linux"); !ok || path != bundle {
		t.Fatal("desktop only", path)
	}
	write(cli, official)
	if path, ok := discoverDevin("linux"); !ok || path != cli {
		t.Fatal("both clients", path)
	}
	if err := os.Remove(bundle); err != nil {
		t.Fatal(err)
	}
	if path, ok := discoverDevin("linux"); !ok || path != cli {
		t.Fatal("cli only", path)
	}
	if _, err := Select("devin-cli"); err == nil {
		t.Fatal("unexpected alias")
	}
}

func TestDevinPluginMatrix(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "docs", "plugins.md"))
	if err != nil {
		t.Fatal(err)
	}
	p := Get("devin")
	if !SupportsPlatform(p, "windows") || len(p.EnabledJSONPath) != 1 {
		t.Fatal("missing supported platform or runtime toggle")
	}
	for section, row := range map[string]string{"Windows Support": "- `devin`", "Runtime Toggle": "| `devin` | `" + p.EnabledJSONPath[0] + "` |"} {
		_, rest, found := strings.Cut(string(body), "## "+section+"\n")
		part, _, _ := strings.Cut(rest, "\n## ")
		if !found || !strings.Contains(part, "\n"+row+"\n") {
			t.Errorf("missing Devin entry in %s", section)
		}
	}
}
