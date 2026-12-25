package devin

import (
	"os"
	"path/filepath"
	"runtime"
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
	// Windows hooks can run through cmd and PowerShell or two Git Bash
	// processes. Never skip a shell between the harness and its launcher.
	limit := 1
	if runtime.GOOS == "windows" {
		limit = 2
	}
	for i := 0; i < limit && hookShell(harness.image); i++ {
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
	unavailable := harness.image == "" || harness.parent <= 0
	name := strings.ToLower(filepath.Base(harness.image))
	if harness.parent > 0 && (name == "devin" || name == "devin.exe") && filepath.IsAbs(harness.image) {
		launcher := lookup(harness.parent)
		unavailable = launcher.image == ""
		if harness.image == launcher.image || (runtime.GOOS == "windows" && strings.EqualFold(harness.image, launcher.image)) {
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
			// A Windows extension host and its bundled ACP child have
			// distinct fixed paths, even when hook env forwarding is off.
			if hasIDE || (runtime.GOOS == "windows" && name == "devin.exe" && strings.EqualFold(filepath.Base(launcher.image), "Devin.exe")) {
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
	// A valid extension signature cannot prove Desktop by itself. A
	// disappearing Windows parent also does not contradict a prior hook.
	if runtime.GOOS == "windows" && unavailable && hint == "" {
		return "", false
	}
	return "", hasIDE || hint != ""
}

func hookShell(image string) bool {
	switch strings.ToLower(filepath.Base(image)) {
	case "sh", "bash", "dash", "zsh", "cmd.exe", "powershell.exe", "pwsh.exe":
		return true
	case "sh.exe", "bash.exe", "dash.exe", "zsh.exe":
		return runtime.GOOS == "windows"
	}
	return false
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
