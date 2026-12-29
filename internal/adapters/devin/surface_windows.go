package devin

import (
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func currentSurface() (string, bool) {
	chain := newWindowsChain()
	defer chain.close()
	return chain.finish(detectSurface(chain.next, chain.lookup, chain.connected))
}

// Pin only validated ancestors. A later hook can run during shutdown,
// when the parent ID still exists but its process is no longer running.
type windowsChain struct {
	next  int
	child uint64
	seen  map[int]bool
	open  []windows.Handle
}

func newWindowsChain() *windowsChain {
	pid, birth := parentOf(windows.CurrentProcess())
	return &windowsChain{next: pid, child: birth, seen: map[int]bool{os.Getpid(): true}}
}

func (c *windowsChain) finish(surface string, conflict bool) (string, bool) {
	for _, h := range c.open {
		if !running(h) {
			// Lost evidence invalidates this observation only. Never
			// manufacture or suppress a real conflict for the whole turn.
			return "", conflict
		}
	}
	return surface, conflict
}

func (c *windowsChain) close() {
	for _, h := range c.open {
		windows.CloseHandle(h)
	}
}

func parentOf(h windows.Handle) (int, uint64) {
	var info windows.PROCESS_BASIC_INFORMATION
	var start, exit, kernel, user windows.Filetime
	if windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), nil) != nil ||
		windows.GetProcessTimes(h, &start, &exit, &kernel, &user) != nil {
		return 0, 0
	}
	return int(info.InheritedFromUniqueProcessId), uint64(start.HighDateTime)<<32 | uint64(start.LowDateTime)
}

func running(h windows.Handle) bool {
	state, err := windows.WaitForSingleObject(h, 0)
	return err == nil && state == uint32(windows.WAIT_TIMEOUT)
}

// Creation times can coincide on a coarse clock. Use the kernel's per-boot
// process sequence to order a tie, never numeric PIDs or time alone.
func processSequence(h windows.Handle) uint64 {
	var seq uint64
	if windows.NtQueryInformationProcess(h, windows.ProcessSequenceNumber, unsafe.Pointer(&seq), uint32(unsafe.Sizeof(seq)), nil) != nil {
		return 0
	}
	return seq
}

func olderParent(parent, child uint64, sequence func() (uint64, uint64)) bool {
	if parent == 0 || child == 0 || parent > child {
		return false
	}
	if parent < child {
		return true
	}
	p, c := sequence()
	return p != 0 && p < c
}

func (c *windowsChain) lookup(pid int) process {
	if pid <= 0 || pid != c.next || c.seen[pid] || c.child == 0 {
		return process{}
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return process{}
	}
	parent, start := parentOf(h)
	if !c.validLink(pid, parent, start, h) {
		windows.CloseHandle(h)
		return process{}
	}
	buffer := make([]uint16, 32768)
	length := uint32(len(buffer))
	if windows.QueryFullProcessImageName(h, 0, &buffer[0], &length) != nil {
		windows.CloseHandle(h)
		return process{}
	}
	image := localImage(windows.UTF16ToString(buffer[:length]))
	if image == "" {
		windows.CloseHandle(h)
		return process{}
	}
	c.open = append(c.open, h)
	c.next, c.child = parent, start
	c.seen[pid] = true
	return process{image, parent}
}

func (c *windowsChain) validLink(pid, parent int, start uint64, h windows.Handle) bool {
	id, err := windows.GetProcessId(h)
	if err != nil || int(id) != pid || pid == parent || c.seen[parent] || !running(h) {
		return false
	}
	return olderParent(start, c.child, func() (uint64, uint64) {
		child := windows.CurrentProcess()
		if n := len(c.open); n > 0 {
			child = c.open[n-1]
		}
		return processSequence(h), processSequence(child)
	})
}

func localImage(image string) string {
	image = strings.TrimPrefix(image, `\\?\`)
	if !filepath.IsAbs(image) || len(filepath.VolumeName(image)) != 2 {
		return ""
	}
	return filepath.Clean(image)
}

// Compare opaque console host values on the two pinned processes. The
// low bits can carry flags. Neither flags alone nor two failures match.
func consoleHost(h windows.Handle) uintptr {
	var host uintptr
	if windows.NtQueryInformationProcess(h, windows.ProcessConsoleHostProcess, unsafe.Pointer(&host), uint32(unsafe.Sizeof(host)), nil) != nil {
		return 0
	}
	return host &^ 3
}

func (c *windowsChain) connected(child, parent int) bool {
	// Only called after establishing the same-image pair.
	n := len(c.open)
	if n < 2 {
		return false
	}
	if id, err := windows.GetProcessId(c.open[n-2]); err != nil || int(id) != child {
		return false
	}
	if id, err := windows.GetProcessId(c.open[n-1]); err != nil || int(id) != parent {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_DUP_HANDLE, false, uint32(child))
	if err != nil {
		return false
	}
	// Check the original, still pinned harness again after reopening it.
	if !running(c.open[n-2]) || !running(c.open[n-1]) {
		windows.CloseHandle(h)
		return false
	}
	host := consoleHost(c.open[n-1])
	return acpPipes(h, uint32(parent), host != 0 && host == consoleHost(c.open[n-2]))
}
