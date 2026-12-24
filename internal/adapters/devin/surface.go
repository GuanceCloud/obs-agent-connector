package devin

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type process struct {
	image  string
	parent int
}

// Inspect only the executable image, parent ID and pipe metadata, never argv or the
// environment of another process. Stop at the harness's immediate launcher.
func detectSurface(pid int, lookup func(int) process, connected func(int, int) bool) (string, bool) {
	harness := lookup(pid)
	switch strings.ToLower(filepath.Base(harness.image)) {
	case "sh", "bash", "dash", "zsh", "cmd.exe", "powershell.exe", "pwsh.exe":
		pid = harness.parent
		harness = lookup(pid)
	}
	host := os.Getenv("WINDSURF_EXT_HOST_PID")
	ide, backend := os.Getenv("WINDSURF_IDE_TYPE"), os.Getenv("ACP_BACKEND")
	hint := os.Getenv("OBS_DEVIN_SURFACE")
	isolated := filepath.IsAbs(os.Getenv("DEVIN_SESSIONS_DIR"))
	if hint != "" && hint != "cli" && hint != "desktop" {
		return "", true
	}

	// A partial signature can come from an integrated terminal. An explicit
	// launch may fill in missing process evidence, never contradictory evidence.
	hasIDE := host != "" || ide != "" || backend != ""
	if hasIDE {
		n, err := strconv.ParseInt(host, 10, 32)
		if err != nil || n <= 0 || host != strconv.FormatInt(n, 10) || ide != "windsurf" || backend != "windsurf" || hint == "cli" {
			return "", true
		}
		if harness.parent > 0 && host != strconv.Itoa(harness.parent) {
			return "", true
		}
	}
	name := strings.ToLower(filepath.Base(harness.image))
	if harness.parent > 0 && (name == "devin" || name == "devin.exe") && filepath.IsAbs(harness.image) {
		launcher := lookup(harness.parent)
		if harness.image == launcher.image {
			// A third-party ACP daemon can have the same executable pair.
			if hasIDE || hint == "desktop" {
				return "", true
			}
			if connected(pid, harness.parent) {
				return "cli", false
			}
		}
		if bundledPair(harness.image, launcher.image) {
			if hint == "cli" {
				return "", true
			}
			if hasIDE {
				return "desktop", false
			}
		}
		if hint == "desktop" && launcher.image != "" {
			// Different installation layouts can still expose the actual host.
			// Reject shells, terminals and unrelated ACP launchers.
			switch strings.ToLower(filepath.Base(launcher.image)) {
			case "devin-desktop", "devin.exe", "devin helper (plugin)":
			default:
				return "", true
			}
		}
	}
	if hint != "" && isolated {
		return hint, false
	}
	return "", hasIDE || hint != ""
}

func bundledPair(harness, launcher string) bool {
	// A terminal opened inside the editor cannot supply this immediate
	// parent-child relationship. Both executables must belong to one bundle.
	h := strings.ToLower(filepath.ToSlash(harness))
	l := strings.ToLower(filepath.ToSlash(launcher))
	root, ok := strings.CutSuffix(strings.TrimSuffix(h, ".exe"), "/resources/app/extensions/windsurf/devin/bin/devin")
	if !ok || root == "" {
		return false
	}
	return l == root+"/devin-desktop" || l == root+"/devin.exe" ||
		l == root+"/frameworks/devin helper (plugin).app/contents/macos/devin helper (plugin)"
}
