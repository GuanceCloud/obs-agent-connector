package antigravity

import (
	"context"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
	"time"
)

type agentSurface string

const (
	surfaceCLI     agentSurface = "cli"
	surfaceIDE     agentSurface = "ide"
	surfaceDesktop agentSurface = "desktop"

	maxAncestorHops = 8
	ancestorTimeout = 150 * time.Millisecond
	surfaceTimeout  = 400 * time.Millisecond
)

type ancestorProcess struct {
	parentPID int
	command   string
}

type surfaceProbe struct {
	parentPID func() int
	ancestor  func(context.Context, int) (ancestorProcess, error)
	getenv    func(string) string
}

func surfaceFromPath(transcript string) agentSurface {
	segments := strings.Split(strings.ReplaceAll(transcript, "\\", "/"), "/")
	switch {
	case slices.Contains(segments, "antigravity-cli"):
		return surfaceCLI
	case slices.Contains(segments, "antigravity-ide"):
		return surfaceIDE
	case slices.Contains(segments, "antigravity"):
		return surfaceDesktop
	default:
		return ""
	}
}

func detectSurface(transcript string, probe *surfaceProbe) agentSurface {
	if surface := surfaceFromPath(transcript); surface != surfaceDesktop {
		return surface
	}
	if probe == nil {
		probe = &surfaceProbe{getenv: os.Getenv}
		if runtime.GOOS != "windows" {
			probe.parentPID, probe.ancestor = os.Getppid, readAncestor
		}
	}
	if probe.parentPID != nil && probe.ancestor != nil {
		if surface := ancestorSurface(probe.parentPID(), probe.ancestor); surface != "" {
			return surface
		}
	}
	if ideEnvironment(probe.getenv) {
		return surfaceIDE
	}
	return surfaceDesktop
}

func ancestorSurface(pid int, lookup func(context.Context, int) (ancestorProcess, error)) agentSurface {
	ctx, cancel := context.WithTimeout(context.Background(), surfaceTimeout)
	defer cancel()

	var renderer, languageServer, hub bool
	for hop := 0; hop < maxAncestorHops && pid > 1; hop++ {
		if ctx.Err() != nil {
			return ""
		}
		hopCtx, cancelHop := context.WithTimeout(ctx, ancestorTimeout)
		process, err := lookup(hopCtx, pid)
		expired := hopCtx.Err() != nil
		cancelHop()
		if err != nil || expired {
			// An unread ancestor could still contradict a preliminary marker.
			return ""
		}
		pid = process.parentPID
		command := strings.ToLower(strings.ReplaceAll(process.command, "\\", "/"))
		switch {
		case strings.Contains(command, "antigravity ide"), strings.Contains(command, "antigravity-ide"):
			return surfaceIDE
		case strings.Contains(command, "antigravity.app/contents/"):
			return surfaceDesktop
		case strings.Contains(command, "vscode-webview"), strings.Contains(command, "vscode-file"),
			strings.Contains(command, "--vscode-window-config"):
			renderer = true
		}

		args := strings.Fields(command)
		if len(args) == 0 {
			continue
		}
		switch path.Base(strings.Trim(args[0], `"'`)) {
		case "language_server":
			languageServer = languageServer || (hasFlagValue(args[1:], "--override_ide_name", "antigravity") &&
				hasFlagValue(args[1:], "--subclient_type", "hub"))
		case "agy":
			hub = hub || ((slices.Contains(args[1:], "--hub") || slices.Contains(args[1:], "--hub=true")) &&
				slices.ContainsFunc(args[1:], func(arg string) bool {
					return arg == "--app_data_dir" || strings.HasPrefix(arg, "--app_data_dir=")
				}))
		}
	}
	switch {
	case renderer:
		return surfaceIDE
	case languageServer:
		return surfaceDesktop
	case hub:
		return surfaceIDE
	default:
		return ""
	}
}

func hasFlagValue(args []string, flag, value string) bool {
	for index, arg := range args {
		if arg == flag+"="+value || (arg == flag && index+1 < len(args) && args[index+1] == value) {
			return true
		}
	}
	return false
}

func ideEnvironment(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	normalize := strings.NewReplacer(" ", "", "-", "", "_", "", ".", "")
	for _, key := range []string{"__CFBundleIdentifier", "TERM_PROGRAM"} {
		name := normalize.Replace(strings.ToLower(getenv(key)))
		if strings.Contains(name, "antigravityide") {
			return true
		}
	}
	for _, key := range []string{"VSCODE_IPC_HOOK", "VSCODE_PID", "VSCODE_NLS_CONFIG", "VSCODE_CWD"} {
		if strings.TrimSpace(getenv(key)) != "" {
			return true
		}
	}
	return false
}

func replaySurface(transcript string, evidence turnEvidence) agentSurface {
	surface := surfaceFromPath(transcript)
	if surface != surfaceDesktop {
		return surface
	}
	if terminal := evidence.terminal; terminal.Event == stop && isSharedSurface(terminal.Surface) {
		return terminal.Surface
	}
	// A recovery invocation belongs to the next turn. Use the recovered
	// turn's journal to retain the surface that actually ran it.
	for i := len(evidence.events) - 1; i >= 0; i-- {
		event := evidence.events[i]
		switch event.Event {
		case preInvocation, postInvocation, preToolUse, postToolUse:
			if isSharedSurface(event.Surface) {
				return event.Surface
			}
		}
	}
	return surfaceDesktop
}

func isSharedSurface(surface agentSurface) bool {
	return surface == surfaceIDE || surface == surfaceDesktop
}
