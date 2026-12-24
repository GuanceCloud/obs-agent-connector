package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/devin"
)

func devinPlugin() Definition {
	return Definition{
		Name: "devin", Backend: BackendBuiltin, PluginName: "obs-agent-connector",
		AgentCommand: "devin", BuiltinHookFile: "~/.config/devin/config.json",
		SupportedPlatforms: []string{"darwin", "linux", "windows"},
		ConfigFiles:        []string{"~/.obs-agent-connector/devin/gtrace.json"},
		EnabledJSONPath:    []string{"enabled"},
		Resolve:            resolveDevin, ResolveInstall: installDevin, DiscoverCommand: discoverDevin,
		ResolveInstalled: func(p Definition) (string, bool) {
			n, err := devinRegistrations(p)
			if err == nil && n > 0 {
				return resolveDevin(p).BuiltinHookFile, true
			}
			return "", false
		},
		StatusDetails: func(p Definition) [][2]string {
			n, err := devinRegistrations(p)
			if err != nil {
				return [][2]string{{"Warning", "Unable to inspect Devin user hooks."}}
			}
			return [][2]string{{"Devin hooks", fmt.Sprintf("%d managed handlers", n)}}
		},
	}
}

func resolveDevin(p Definition) Definition {
	if home, err := os.UserHomeDir(); err == nil {
		p.BuiltinHookFile = devin.HooksPath(home)
		p.Markers = []string{p.BuiltinHookFile}
	}
	return p
}

func devinRegistrations(p Definition) (int, error) {
	body, err := devin.ReadSettings(resolveDevin(p).BuiltinHookFile)
	if err != nil {
		return 0, err
	}
	_, n, err := devin.Reconcile(body, "")
	return n, err
}

func installDevin(p Definition) (Definition, error) {
	command, ok := discoverDevin(runtime.GOOS)
	if !ok {
		return Definition{}, errors.New("install or upgrade the official Devin CLI to 3000.5.20 or later, or install Devin Desktop with a compatible bundled CLI")
	}
	p.AgentCommand = command
	return resolveDevin(p), nil
}

func devinCandidates(goos, home string) []string {
	paths := []string{os.Getenv("DEVIN_BINARY"), os.Getenv("DEVIN_CLI_PATH")}
	if path, err := exec.LookPath("devin"); err == nil {
		paths = append(paths, path)
	}
	bundled := func(root string, exe string) {
		paths = append(paths, filepath.Join(root, "app", "extensions", "windsurf", "devin", "bin", exe))
	}
	if goos == "windows" {
		local := os.Getenv("LOCALAPPDATA")
		paths = append(paths, filepath.Join(local, "devin", "cli", "bin", "devin.exe"))
		for _, root := range []string{filepath.Join(local, "Programs"), os.Getenv("ProgramFiles")} {
			bundled(filepath.Join(root, "Devin", "resources"), "devin.exe")
		}
	} else {
		data := os.Getenv("XDG_DATA_HOME")
		if !filepath.IsAbs(data) {
			data = filepath.Join(home, ".local", "share")
		}
		paths = append(paths, filepath.Join(home, ".local", "bin", "devin"), filepath.Join(data, "devin", "cli", "_versions", "current", "bin", "devin"))
		if goos == "darwin" {
			for _, root := range []string{"/Applications", filepath.Join(home, "Applications")} {
				bundled(filepath.Join(root, "Devin.app", "Contents", "Resources"), "devin")
			}
		} else {
			bundled("/usr/share/devin-desktop/resources", "devin")
			bundled(filepath.Join(home, ".local", "share", "devin-desktop", "resources"), "devin")
		}
	}
	return paths
}

// A same-named community CLI and the Electron application can both be
// called devin. Require the official harness's version and build ID.
var devinVersion = regexp.MustCompile(`^devin 3000\.([0-9]+)\.([0-9]+) \([0-9a-f]{7,40}\)$`)

func discoverDevin(goos string) (string, bool) {
	if goos == "" {
		goos = runtime.GOOS
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	seen := map[string]bool{}
	for _, path := range devinCandidates(goos, home) {
		if !filepath.IsAbs(path) || seen[path] {
			continue
		}
		seen[path] = true
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		cmd := exec.CommandContext(ctx, path, "--version")
		cmd.WaitDelay = 100 * time.Millisecond
		// Discovery does not need API keys, upload settings or a project.
		cmd.Dir = home
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "USERPROFILE=" + home, "SystemRoot=" + os.Getenv("SystemRoot")}
		out, err := cmd.Output()
		match := devinVersion.FindStringSubmatch(strings.TrimSpace(string(out)))
		if err != nil || match == nil {
			continue
		}
		minor, _ := strconv.Atoi(match[1])
		patch, _ := strconv.Atoi(match[2])
		if minor > 5 || minor == 5 && patch >= 20 {
			return path, true
		}
	}
	return "", false
}
