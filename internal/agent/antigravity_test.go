package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestAntigravityDiscovery(t *testing.T) {
	for _, test := range []struct {
		name, directory         string
		executable, hooks, want bool
	}{
		{name: "absent"},
		{name: "App", directory: "antigravity", want: true},
		{name: "IDE", directory: "antigravity-ide", want: true},
		{name: "CLI data", directory: "antigravity-cli", want: true},
		{name: "CLI executable", executable: true, want: true},
		{name: "shared hook file", hooks: true, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			home, bin := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("PATH", bin)
			if test.directory != "" {
				if err := os.MkdirAll(filepath.Join(home, ".gemini", test.directory), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if test.executable {
				name := "agy"
				if runtime.GOOS == "windows" {
					name += ".exe"
				}
				if err := os.WriteFile(filepath.Join(bin, name), []byte("fixture"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if test.hooks {
				path := ExpandHome(antigravityHookFile)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(`{"orca-status":{}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			found := false
			for _, candidate := range DiscoverCandidatesForOS(runtime.GOOS) {
				if candidate.Plugin.Name == "antigravity" {
					found = true
					if candidate.InstalledPath != "" {
						t.Fatal("unrelated hooks were treated as an installed connector")
					}
					if test.executable && candidate.DetectedCmd != "agy" {
						t.Fatalf("CLI detection = %q", candidate.DetectedCmd)
					}
				}
			}
			if found != test.want {
				t.Fatalf("discovered = %v, want %v", found, test.want)
			}
		})
	}
}
