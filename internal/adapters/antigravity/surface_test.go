package antigravity

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/state"
)

const (
	sharedTranscript = "/fixture/.gemini/antigravity/brain/transcript.jsonl"
	fixtureHub       = "~/.gemini/bin/agy --hub --hub-port=52480 --app_data_dir=antigravity"
	fixtureIDEHelper = "/Applications/Antigravity IDE.app/Contents/Frameworks/Antigravity IDE Helper (Plugin).app/Contents/MacOS/Antigravity IDE Helper (Plugin) --user-data-dir=/fixture/Application Support/Antigravity IDE --standard-schemes=vscode-webview,vscode-file"
	fixtureAppServer = "/Applications/Antigravity.app/Contents/Resources/bin/language_server --standalone --override_ide_name antigravity --subclient_type hub --app_data_dir antigravity"
)

func ancestorFixture(commands ...string) *surfaceProbe {
	return &surfaceProbe{
		parentPID: func() int {
			if len(commands) == 0 {
				return 1
			}
			return 2
		},
		ancestor: func(_ context.Context, pid int) (ancestorProcess, error) {
			index := pid - 2
			if index < 0 || index >= len(commands) {
				return ancestorProcess{}, errAncestor
			}
			parent := 1
			if index+1 < len(commands) {
				parent = pid + 1
			}
			return ancestorProcess{parentPID: parent, command: commands[index]}, nil
		},
	}
}

func TestSharedSurfaceAncestry(t *testing.T) {
	for _, fixture := range []struct {
		name string
		args []string
		want agentSurface
	}{
		{"macOS IDE", []string{"/bin/sh -c connector hook", fixtureHub, fixtureIDEHelper,
			"/Applications/Antigravity IDE.app/Contents/MacOS/Electron"}, surfaceIDE},
		{"macOS desktop app with stale VS Code environment", []string{"/bin/sh -c connector hook", fixtureAppServer,
			"/Applications/Antigravity.app/Contents/MacOS/Antigravity"}, surfaceDesktop},
		{"desktop app overrides a hub", []string{fixtureHub,
			"/Applications/Antigravity.app/Contents/MacOS/Antigravity"}, surfaceDesktop},
		{"desktop language server flags override a hub", []string{fixtureHub,
			"/fixture/language_server --override_ide_name=antigravity --subclient_type=hub"}, surfaceDesktop},
		{"IDE helper above a language server", []string{"/fixture/language_server --override_ide_name antigravity --subclient_type hub",
			fixtureIDEHelper}, surfaceIDE},
		{"renderer markers", []string{"/fixture/renderer --standard-schemes=vscode-webview,vscode-file"}, surfaceIDE},
		{"window configuration marker", []string{"/fixture/renderer --vscode-window-config=/fixture/config"}, surfaceIDE},
		{"hyphenated IDE identity", []string{"/fixture/ANTIGRAVITY-IDE/desktop"}, surfaceIDE},
		{"reparented hub", []string{fixtureHub}, surfaceIDE},
		{"reparented hub with separated flags", []string{"agy --hub --app_data_dir antigravity"}, surfaceIDE},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			probe := ancestorFixture(fixture.args...)
			probe.getenv = func(key string) string {
				t.Fatalf("environment consulted after the process tree identified the surface (%s)", key)
				return ""
			}
			if fixture.want == surfaceDesktop {
				// Strong desktop evidence must win even with inherited VS Code state.
				probe.getenv = func(key string) string {
					if key == "VSCODE_IPC_HOOK" {
						return "/fixture/stale-vscode.sock"
					}
					return ""
				}
			}
			if got := detectSurface(sharedTranscript, probe); got != fixture.want {
				t.Fatalf("got surface %q, want %q", got, fixture.want)
			}
		})
	}
}

func TestSurfacePathPrecedenceSkipsProbes(t *testing.T) {
	for _, fixture := range []struct {
		path string
		want agentSurface
	}{
		{"/fixture/.gemini/antigravity-cli/brain/transcript.jsonl", surfaceCLI},
		{"/fixture/.gemini/antigravity-ide/brain/transcript.jsonl", surfaceIDE},
		{"/fixture/.gemini/antigravity-other/brain/transcript.jsonl", ""},
	} {
		probe := ancestorFixture(fixtureIDEHelper)
		probe.parentPID = func() int {
			t.Fatalf("queried process ancestry for %q", fixture.path)
			return 1
		}
		probe.getenv = func(string) string {
			t.Fatalf("queried the IDE environment for %q", fixture.path)
			return ""
		}
		if got := detectSurface(fixture.path, probe); got != fixture.want {
			t.Errorf("got surface %q, want %q", got, fixture.want)
		}
	}
}

func TestSharedSurfaceEnvironmentFallback(t *testing.T) {
	for _, fixture := range []struct {
		name, command string
		lookupFails   bool
		environment   map[string]string
		want          agentSurface
	}{
		{"empty ancestry with VS Code IPC", "", false, map[string]string{"VSCODE_IPC_HOOK": "/fixture/vscode.sock"}, surfaceIDE},
		{"lookup error with IDE bundle ID", "", true, map[string]string{"__CFBundleIdentifier": "com.google.AntigravityIDE"}, surfaceIDE},
		{"reparented hook with IDE terminal", "", false, map[string]string{"TERM_PROGRAM": "Antigravity IDE"}, surfaceIDE},
		{"environment-only lookup with VS Code PID", "", false, map[string]string{"VSCODE_PID": "200"}, surfaceIDE},
		{"unidentified application", "/bin/sh -c connector", false, map[string]string{"TERM_PROGRAM": "Antigravity"}, surfaceDesktop},
		{"empty environment after an error", "", true, nil, surfaceDesktop},
		{"hub without shared data flag", "agy --hub", false, nil, surfaceDesktop},
		{"shared data flag without hub", "agy --app_data_dir=antigravity", false, nil, surfaceDesktop},
		{"shell mentions hub", "/bin/sh -c 'agy --hub --app_data_dir=antigravity'", false, nil, surfaceDesktop},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			probe := &surfaceProbe{getenv: func(key string) string { return fixture.environment[key] }}
			switch {
			case fixture.lookupFails:
				probe.parentPID = func() int { return 2 }
				probe.ancestor = func(context.Context, int) (ancestorProcess, error) { return ancestorProcess{}, errAncestor }
			case fixture.command != "":
				ancestry := ancestorFixture(fixture.command)
				probe.parentPID, probe.ancestor = ancestry.parentPID, ancestry.ancestor
			}
			if got := detectSurface(sharedTranscript, probe); got != fixture.want {
				t.Errorf("got surface %q, want %q", got, fixture.want)
			}
		})
	}
}

func TestAncestorProbeBounds(t *testing.T) {
	t.Run("hop limit", func(t *testing.T) {
		calls := 0
		got := ancestorSurface(2, func(ctx context.Context, pid int) (ancestorProcess, error) {
			calls++
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > ancestorTimeout {
				t.Fatal("ancestor probe did not have a short deadline")
			}
			return ancestorProcess{parentPID: pid + 1}, nil
		})
		if calls != maxAncestorHops || got != "" {
			t.Fatalf("got %d ancestor calls and surface %q", calls, got)
		}
	})
	t.Run("timeout after a hub", func(t *testing.T) {
		probe := &surfaceProbe{
			parentPID: func() int { return 2 },
			ancestor: func(ctx context.Context, pid int) (ancestorProcess, error) {
				if pid == 2 {
					return ancestorProcess{parentPID: 3, command: fixtureHub}, nil
				}
				<-ctx.Done()
				return ancestorProcess{}, ctx.Err()
			},
		}
		if got := detectSurface(sharedTranscript, probe); got != surfaceDesktop {
			t.Fatalf("incomplete hub ancestry produced surface %q", got)
		}
	})
}

func TestParseProcParent(t *testing.T) {
	for _, fixture := range []struct {
		stat string
		want int
	}{
		{"194 (agy) S 109 195 195 0 -1", 109},
		{"194 (Antigravity Helper (Plugin))) S 610 195 195", 610},
		{"1 (init) S 0 0 0", 0},
	} {
		if got, err := parseProcParent(fixture.stat); err != nil || got != fixture.want {
			t.Errorf("got parent PID %d and error %v, want %d", got, err, fixture.want)
		}
	}
	for _, stat := range []string{"", "194 agy S 109", "194 (agy) S", "194 (agy) S -1", "194 (agy) S x"} {
		if _, err := parseProcParent(stat); err == nil {
			t.Errorf("accepted malformed stat %q", stat)
		}
	}
}

func TestParsePSAncestor(t *testing.T) {
	got, err := parsePSAncestor("  245\t " + fixtureIDEHelper + "\n")
	if err != nil || got.parentPID != 245 || got.command != fixtureIDEHelper {
		t.Fatalf("did not parse the parent PID and complete command: %v", err)
	}
	for _, text := range []string{"", "PPID COMMAND", "245", "-1 agy --hub", "x agy --hub"} {
		if _, err := parsePSAncestor(text); err == nil {
			t.Errorf("accepted malformed output %q", text)
		}
	}
}

func TestLinuxAncestorRead(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux proc reader")
	}
	process, err := readProcAncestor(os.Getpid())
	if err != nil || process.parentPID != os.Getppid() || process.command == "" {
		t.Fatalf("failed to read parent PID and command from proc: %v", err)
	}
}

func TestReplaySurfacePrecedence(t *testing.T) {
	for _, fixture := range []struct {
		path string
		stop agentSurface
		pre  agentSurface
		want agentSurface
	}{
		{"/fixture/antigravity-cli/transcript.jsonl", surfaceIDE, surfaceIDE, surfaceCLI},
		{"/fixture/antigravity-ide/transcript.jsonl", surfaceDesktop, surfaceDesktop, surfaceIDE},
		{"/fixture/unknown/transcript.jsonl", surfaceIDE, surfaceIDE, ""},
		{sharedTranscript, surfaceDesktop, surfaceIDE, surfaceDesktop},
		{sharedTranscript, "", surfaceIDE, surfaceIDE},
		{sharedTranscript, "fixture-untrusted-value", surfaceIDE, surfaceIDE},
		{sharedTranscript, "", surfaceCLI, surfaceDesktop},
		{sharedTranscript, "", "", surfaceDesktop},
	} {
		evidence := turnEvidence{terminal: journalEvent{Event: stop, Surface: fixture.stop},
			events: []journalEvent{{Event: preToolUse, Surface: fixture.pre}}}
		if got := replaySurface(fixture.path, evidence); got != fixture.want {
			t.Errorf("got surface %q, want %q for %q", got, fixture.want, fixture.path)
		}
	}
}

func TestDetachedWorkerUsesHookSurface(t *testing.T) {
	const privateCommand = "fixture-private-ancestor-argument"
	const privateEnv = "fixture-private-environment-value"
	for _, fixture := range []struct {
		name, transcript, event, final string
		ms                             int
		fields                         map[string]any
		queued                         agentSurface
	}{
		{"stop", "single-turn", stop, "completed", 1000, map[string]any{"terminationReason": "NO_TOOL_CALL"}, surfaceIDE},
		{"cancellation recovery", "cancel-recovery", preInvocation, "cancelled", 1100,
			map[string]any{"initialNumSteps": 3, "lastUserInput": "Start a different task."}, surfaceDesktop},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			r := newReceiver(t)
			h := newHarness(t, r.URL, nil)
			for _, key := range []string{"__CFBundleIdentifier", "TERM_PROGRAM", "VSCODE_IPC_HOOK", "VSCODE_PID", "VSCODE_NLS_CONFIG", "VSCODE_CWD"} {
				t.Setenv(key, "")
			}
			path := useFixture(t, fixture.transcript, "antigravity")
			h.surface = ancestorFixture(fixtureHub+" --fixture="+privateCommand, fixtureIDEHelper)
			if id := h.hook(t, path, preInvocation, 100, map[string]any{"initialNumSteps": 1}); id != "" {
				t.Fatal("the original invocation unexpectedly queued recovery")
			}
			h.hook(t, path, preToolUse, 200, nil)
			if fixture.event == stop {
				h.hook(t, path, postToolUse, 300, nil)
				h.hook(t, path, postInvocation, 400, nil)
				h.surface = &surfaceProbe{getenv: func(key string) string {
					if key == "VSCODE_IPC_HOOK" {
						return privateEnv
					}
					return ""
				}}
			} else {
				// The next turn started in the desktop app.
				h.surface = ancestorFixture(fixtureAppServer)
			}
			id := h.hook(t, path, fixture.event, fixture.ms, fixture.fields)
			entry, err := h.store.job(id)
			if err != nil || entry.Event.Surface != fixture.queued {
				t.Fatalf("before worker launch, got queued surface %q and error %v", entry.Event.Surface, err)
			}
			records, err := h.store.events(fixtureSession, path)
			if err != nil || len(records) < 3 {
				t.Fatalf("could not read hook journal: %v", err)
			}
			for _, event := range records[:len(records)-1] {
				if event.Surface != surfaceIDE {
					t.Errorf("journaled %s surface is %q, want ide", event.Event, event.Surface)
				}
			}
			if last := records[len(records)-1]; last.Event != fixture.event || last.Surface != fixture.queued {
				t.Fatal("journaled surface differs from the queued surface")
			}
			queuePath, err := h.store.jobPath(id)
			if err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{h.store.journalPath(fixtureSession), queuePath} {
				data, err := os.ReadFile(file)
				if err != nil || bytes.Contains(data, []byte(privateCommand)) || bytes.Contains(data, []byte(privateEnv)) {
					t.Fatal("surface evidence was not stored as an enum only")
				}
			}
			if err := startWorker(h.config.root, id); err != nil {
				t.Fatal(err)
			}
			manager := state.Manager{Root: filepath.Join(h.config.StateDir, "uploads")}
			for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				done, err := manager.Completed(fixtureSession, "turn:0")
				if err != nil || time.Now().After(deadline) {
					t.Fatalf("detached worker did not finish: %v", err)
				}
				if done && len(h.store.pendingJobs()) == 0 {
					break
				}
			}
			wires := r.snapshot()
			if len(wires) != 2 {
				t.Fatalf("got %d uploads, want traces and metrics", len(wires))
			}
			root := spanNamed(t, traceRequest(t, wires[0]).ResourceSpans[0].ScopeSpans[0].Spans, "invoke_agent")
			if got := stringAttr(root.Attributes, "antigravity_surface"); got != "ide" ||
				stringAttr(root.Attributes, "final_status") != fixture.final {
				t.Fatalf("worker exported surface %q or incorrect final status", got)
			}
			for _, wire := range wires {
				if bytes.Contains(wire.body, []byte(privateCommand)) || bytes.Contains(wire.body, []byte(privateEnv)) {
					t.Fatal("worker exported private process or environment data")
				}
			}
		})
	}
}
