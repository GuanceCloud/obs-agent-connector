package devin

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsSurface(t *testing.T) {
	const (
		cli    = "C:/Apps/CLI/devin.exe"
		host   = "C:/Program Files/Devin/Devin.exe"
		bundle = "c:/Program Files/DEVIN/resources/app/extensions/windsurf/devin/bin/devin.exe"
	)
	for _, tc := range []struct {
		name, harness, launcher, ide, hint, want string
		pipes, conflict                          bool
	}{
		{"cmd-pwsh", cli, strings.ToUpper(cli), "", "", "cli", true, false},
		{"daemon", cli, cli, "", "", "", false, false},
		{"third-party", cli, "C:/IDE/acp.exe", "", "", "", true, false},
		{"same-name", cli, host, "", "", "", true, false},
		{"missing-process", cli, "", "", "", "", true, false},
		{"missing-host-valid-signature", bundle, "", "4", "", "", false, false},
		{"missing-harness-valid-signature", "", "", "4", "", "", false, false},
		{"missing-host-wrong-pid", bundle, "", "5", "", "", false, true},
		{"missing-host-partial", bundle, "", "partial", "", "", false, true},
		{"host-no-env", bundle, host, "", "", "desktop", false, false},
		{"extension", bundle, host, "4", "", "desktop", false, false},
		{"wrong-parent", bundle, host, "5", "", "", false, true},
		{"partial", bundle, host, "partial", "", "", false, true},
		{"cli-conflict", bundle, host, "4", "cli", "", false, true},
		{"desktop-conflict", cli, cli, "", "desktop", "", true, true},
		{"different-root", bundle, "D:/Program Files/Devin/Devin.exe", "4", "", "", true, true},
		{"nested-terminal", bundle, "C:/shell/cmd.exe", "4", "", "", true, true},
		{"inherited", cli, cli, "4", "", "", true, true},
		{"isolated-host", bundle, host, "4", "desktop", "desktop", false, false},
		{"portable", "D:/portable/resources/app/extensions/windsurf/devin/bin/devin.exe", "D:/portable/Devin.exe", "", "", "desktop", false, false},
		{"moved-extension", "D:/portable/plugin/devin.exe", "D:/portable/Devin.exe", "4", "", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEVIN_SESSIONS_DIR", "D:/fixtures")
			t.Setenv("OBS_DEVIN_SURFACE", tc.hint)
			t.Setenv("ACP_BACKEND", "")
			t.Setenv("WINDSURF_IDE_TYPE", "")
			t.Setenv("WINDSURF_EXT_HOST_PID", "")
			if tc.ide != "" {
				t.Setenv("ACP_BACKEND", "windsurf")
				if tc.ide != "partial" {
					t.Setenv("WINDSURF_IDE_TYPE", "windsurf")
					t.Setenv("WINDSURF_EXT_HOST_PID", tc.ide)
				}
			}
			procs := map[int]process{3: {localImage(tc.harness), 4}, 4: {localImage(tc.launcher), 5}}
			for _, shells := range [][2]string{
				{}, {"cmd.exe"}, {"Pwsh.exe"}, {"Pwsh.exe", "CMD.EXE"}, {"CMD.EXE", "Pwsh.exe"},
				{"bash.exe", "bash.exe"}, {"Bash.EXE", "sh.exe"},
				{"DASH.exe", "Zsh.exe"}, {"bash.exe", "powershell.exe"},
			} {
				start := 3
				for _, shell := range shells {
					if shell != "" {
						procs[start-1] = process{filepath.Join("C:/Program Files/Git/bin", shell), start}
						start--
					}
				}
				got, conflict := detectSurface(start, func(i int) process {
					if i == 5 {
						t.Fatal("went beyond the immediate launcher")
					}
					return procs[i]
				}, func(child, parent int) bool {
					if child != 3 || parent != 4 || tc.harness != cli || !strings.EqualFold(tc.harness, tc.launcher) {
						t.Fatal("unexpected handle query")
					}
					return tc.pipes
				})
				if got != tc.want || conflict != tc.conflict {
					t.Errorf("shells %q got (%q,%v)", shells, got, conflict)
				}
			}
		})
	}
}

func TestWindowsShellBoundary(t *testing.T) {
	for _, key := range []string{"WINDSURF_EXT_HOST_PID", "WINDSURF_IDE_TYPE", "ACP_BACKEND", "OBS_DEVIN_SURFACE"} {
		t.Setenv(key, "")
	}
	const cli = "C:/Apps/CLI/devin.exe"
	for _, shell := range []string{"bash.exe", "git-bash.exe", "bash.exe.exe", "bash.cmd", "other.exe"} {
		chain := map[int]process{
			1: {"C:/Git/sh.exe", 2},
			2: {"C:/Git/bash.exe", 3},
			3: {"C:/Git/" + shell, 4},
			4: {cli, 5},
			5: {cli, 6},
		}
		first := 2
		if shell == "bash.exe" {
			first = 1 // Three known shells must still stop the search.
		}
		got, conflict := detectSurface(first, func(id int) process { return chain[id] }, func(int, int) bool {
			t.Fatalf("looked past shell boundary %q", shell)
			return true
		})
		if got != "" || conflict {
			t.Errorf("shell %q returned (%q,%v)", shell, got, conflict)
		}
	}
}

func TestWindowsLineage(t *testing.T) {
	if windows.ProcessSequenceNumber != 92 || windows.ProcessHandleInformation != 51 {
		t.Fatal("unexpected Windows information classes")
	}
	for _, tt := range []struct {
		parent, child, first, second uint64
		want                         bool
	}{
		{1, 2, 0, 0, true}, {0, 2, 1, 2, false}, {2, 0, 1, 2, false}, {3, 2, 1, 2, false},
		{2, 2, 100, 101, true}, {2, 2, 101, 100, false}, {2, 2, 100, 100, false}, {2, 2, 0, 100, false}, {2, 2, 7, 0, false},
	} {
		if olderParent(tt.parent, tt.child, func() (uint64, uint64) { return tt.first, tt.second }) != tt.want {
			t.Fatal("wrong creation order", tt)
		}
	}
	if localImage(`\\?\D:\Portable\devin.exe`) != `D:\Portable\devin.exe` {
		t.Fatal("extended path")
	}
	for _, p := range []string{`..\devin.exe`, `C:devin.exe`, `\\host\share\devin.exe`, `\\.\pipe\devin.exe`, `\\?\UNC\host\devin.exe`} {
		if localImage(p) != "" {
			t.Fatal("accepted ambiguous path")
		}
	}
	c := newWindowsChain()
	if c.lookup(os.Getpid()).image != "" || c.lookup(0).image != "" || c.connected(0, 0) {
		t.Fatal("invalid process accepted")
	}
}

func TestWindowsPipeEvidence(t *testing.T) {
	const kind, inherit = 17, 2
	mk := func(v windows.Handle, access uint32) handleEntry {
		return handleEntry{value: v, access: access, kind: kind, attributes: inherit}
	}
	rd, wr := mk(1, windows.FILE_GENERIC_READ), mk(2, windows.FILE_GENERIC_WRITE)
	foreign := mk(3, windows.FILE_GENERIC_WRITE)
	wrongType, local := wr, wr
	wrongType.kind++
	local.attributes = 0
	match := func(entries []handleEntry) bool {
		return boundedPipes(func(ctx context.Context, hits chan<- uint32) {
			scanPipes(ctx, hits, entries, kind, inherit, func(e handleEntry) bool { return e.value == 1 || e.value == 2 })
		})
	}
	for _, e := range [][]handleEntry{nil, {rd}, {wr}, {rd, rd}, {rd, foreign}, {rd, local}, {rd, wrongType}, {rd, mk(2, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_WRITE)}} {
		if match(e) {
			t.Fatal("incomplete evidence")
		}
	}
	if !match([]handleEntry{foreign, wr, rd}) {
		t.Fatal("missing directions")
	}
}

func TestWindowsNativePipes(t *testing.T) {
	var rd, wr windows.Handle
	if err := windows.CreatePipe(&rd, &wr, nil, 0); err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(rd)
	defer windows.CloseHandle(wr)
	pid := uint32(os.Getpid())
	for _, p := range []windows.Handle{rd, wr} {
		e := handleEntry{value: p}
		if p == rd {
			e.access = windows.FILE_GENERIC_READ
		} else {
			e.access = windows.FILE_GENERIC_WRITE
		}
		if !launcherPipe(windows.CurrentProcess(), e, pid) || launcherPipe(windows.CurrentProcess(), e, pid+1) {
			t.Fatal("pipe peer")
		}
	}
}

func TestWindowsProcessSnapshot(t *testing.T) {
	pid := uint32(os.Getpid())
	if len(new(handleSnapshot).query(windows.CurrentProcess())) == 0 {
		t.Skip("ProcessHandleInformation unavailable")
	}
	for _, bothDirections := range []bool{false, true} {
		// Leave the synthetic child suspended so no pipe data is needed.
		cmd := exec.Command(os.Args[0], "-test.run=^$")
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
		input, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if bothDirections {
			if _, err = cmd.StdoutPipe(); err != nil {
				t.Fatal(err)
			}
		}
		if err = cmd.Start(); err != nil {
			t.Fatal(err)
		}
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_DUP_HANDLE, false, uint32(cmd.Process.Pid))
		if err == nil {
			got := acpPipes(h, pid)
			if got != bothDirections {
				t.Error("inherited pipe evidence", got)
			}
		} else {
			t.Error(err)
		}
		input.Close()
		if err = cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()
	}
}

// Retain a real exited process handle, as can happen while a client is
// shutting down. Losing this hook's metadata must not poison the turn.
func TestWindowsExitAcrossHooks(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	id := cmd.Process.Pid
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(id))
	if err != nil {
		cmd.Wait()
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := cmd.Wait(); err != nil || running(h) {
		t.Fatal("test child still active", err)
	}
	c := newWindowsChain()
	c.next, c.child = id, ^uint64(0)
	defer c.close()
	if c.lookup(id).image != "" || len(c.open) != 0 {
		t.Fatal("exited parent retained")
	}
	// Also cover an exit after a successful lookup.
	late := windowsChain{open: []windows.Handle{h}}
	for _, prior := range []string{"cli", "desktop"} {
		for _, conflict := range []bool{false, true} {
			got, bad := late.finish(prior, conflict)
			if got != "" || bad != conflict {
				t.Fatal("exit changed conflict")
			}
			j := sample()
			j.Events[0].Surface = prior
			j.Events[1].Surface = got
			j.Events = append(j.Events, event{Name: end, Surface: got, Conflict: bad})
			turn, err := normalize(j, nil, true)
			want := prior
			if conflict {
				want = ""
			}
			if err != nil || text(turn.ExtraAttributes["devin_surface"]) != want {
				t.Fatal("turn surface", err)
			}
		}
	}
	j := sample()
	j.Events[1].Surface = "desktop"
	j.Events = append(j.Events, event{Name: end})
	if _, _, got := j.bounds(); got != "" {
		t.Fatal("mixed proven origins")
	}
}

func TestWindowsRejectFalseParents(t *testing.T) {
	c := newWindowsChain()
	defer c.close()
	self := os.Getpid()
	if c.lookup(c.next+1).image != "" || c.lookup(self).image != "" {
		t.Fatal("walk accepted a different process")
	}
	h := windows.CurrentProcess()
	c.child = ^uint64(0)
	if c.validLink(self+1, 0, 1, h) || c.validLink(self, self, 1, h) {
		t.Fatal("wrong identity or self-parent")
	}
	c.seen[self+1] = true
	if c.validLink(self, self+1, 1, h) {
		t.Fatal("cycle accepted")
	}
}

func TestWindowsPipeCalibration(t *testing.T) {
	read := handleEntry{value: 1, kind: 17, attributes: 0x82}
	write := handleEntry{value: 2, kind: 17, attributes: 0x80}
	if k, mask := pipeKind([]handleEntry{write, read}, 1, 2); k != 17 || mask != 2 {
		t.Fatal("shared flags interpreted as inheritance")
	}
	for _, entries := range [][]handleEntry{{read}, {write}, {read, {value: 2, kind: 3, attributes: 0x80}}, {read, {value: 2, kind: 17, attributes: 0x82}}, {read, {value: 2, kind: 17}}} {
		if k, _ := pipeKind(entries, 1, 2); k != 0 {
			t.Fatal("ambiguous calibration")
		}
	}
}

func TestWindowsPipeBlocking(t *testing.T) {
	// An unrelated synchronous operation is held until after the caller
	// returns. Other candidates still have to prove both directions.
	for _, allBlocked := range []bool{false, true} {
		release := make(chan struct{})
		started := make(chan struct{})
		drained := make(chan struct{})
		var once sync.Once
		var active, peak atomic.Int32
		entries := make([]handleEntry, 64)
		for i := range entries {
			entries[i] = handleEntry{value: windows.Handle(i + 1), access: 1 + uint32(i%2), kind: 17, attributes: 2}
		}
		start := time.Now()
		got := boundedPipes(func(ctx context.Context, hits chan<- uint32) {
			defer close(drained)
			scanPipes(ctx, hits, entries, 17, 2, func(e handleEntry) bool {
				n := active.Add(1)
				defer active.Add(-1)
				for prev := peak.Load(); prev < n; prev = peak.Load() {
					if peak.CompareAndSwap(prev, n) {
						break
					}
				}
				if e.value == 1 || allBlocked {
					once.Do(func() { close(started) })
					<-release
					return false
				}
				<-started
				return e.value > 32
			})
		})
		elapsed := time.Since(start)
		close(release)
		select {
		case <-drained:
		case <-time.After(time.Second):
			t.Fatal("stranded scan")
		}
		if got == allBlocked || peak.Load() > pipeWorkers || active.Load() != 0 || elapsed > 5*pipeBudget {
			t.Fatalf("blocked=%t found=%t peak=%d elapsed=%s", allBlocked, got, peak.Load(), elapsed)
		}
		t.Logf("blocked_all=%t result=%t peak=%d elapsed=%v drained", allBlocked, got, peak.Load(), elapsed)
	}
}

// A live synthetic child waits on an empty, private stdin pipe. The test
// never supplies any bytes. An unavailable snapshot or a blocked endpoint
// may leave this case unknown, but must not delay the hook indefinitely.
func TestWindowsLivePipeBudget(t *testing.T) {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(dir, "cmd.exe"), "/d", "/q", "/c", "set /p OBS_EMPTY=")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cmd.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_DUP_HANDLE, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	if state, err := windows.WaitForSingleObject(h, 50); err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		windows.CloseHandle(h)
		t.Fatal("live fixture exited before probe")
	}
	start := time.Now()
	got := acpPipes(h, uint32(os.Getpid()))
	elapsed := time.Since(start)
	if elapsed > 5*pipeBudget {
		t.Fatal("unbounded metadata probe", elapsed)
	}
	t.Logf("live child on empty stdin, pair=%t elapsed=%s", got, elapsed)
}
