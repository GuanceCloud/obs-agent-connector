package devin

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// PROCESS_HANDLE_SNAPSHOT_INFORMATION from ProcessHandleInformation.
// Request one bounded snapshot of one process, never a system handle list.
// A larger table, unknown layout or unavailable information means unknown.
type handleEntry struct {
	value                              windows.Handle
	references, pointers               uintptr
	access, kind, attributes, reserved uint32
}

type handleSnapshot struct {
	count, reserved uintptr
	entries         [4096]handleEntry
}

func (s *handleSnapshot) query(process windows.Handle) []handleEntry {
	var n uint32
	err := windows.NtQueryInformationProcess(process, windows.ProcessHandleInformation, unsafe.Pointer(s), uint32(unsafe.Sizeof(*s)), &n)
	if err != nil || s.count > uintptr(len(s.entries)) || uintptr(n) != unsafe.Offsetof(s.entries)+s.count*unsafe.Sizeof(s.entries[0]) {
		return nil
	}
	return s.entries[:s.count]
}

// Object type indices are assigned at boot. Learn the file index from an
// empty local pipe so we need not duplicate arbitrary process objects.
func (s *handleSnapshot) fileKind() (uint32, uint32) {
	var r, w windows.Handle
	if windows.CreatePipe(&r, &w, nil, 0) != nil {
		return 0, 0
	}
	defer windows.CloseHandle(r)
	defer windows.CloseHandle(w)
	// Calibrate the native inherit bit too. The NT object attribute and
	// Win32 handle flag constants are not interchangeable.
	if windows.SetHandleInformation(r, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT) != nil {
		return 0, 0
	}
	return pipeKind(s.query(windows.CurrentProcess()), r, w)
}

func pipeKind(entries []handleEntry, r, w windows.Handle) (uint32, uint32) {
	var read, write handleEntry
	for _, e := range entries {
		switch e.value {
		case r:
			read = e
		case w:
			write = e
		}
	}
	// Shared flags such as object auditing are not inheritance.
	bit := read.attributes &^ write.attributes
	if read.kind != write.kind || write.attributes&^read.attributes != 0 || bit == 0 || bit&(bit-1) != 0 {
		return 0, 0
	}
	return read.kind, bit
}

// A Windows hook runs in a short-lived process. A synchronous provider may
// hold a duplicated file object past our deadline. Keep both scans and
// workers bounded even when called repeatedly from a long-lived process.
var pipeScans = make(chan struct{}, 2)

const pipeBudget = 100 * time.Millisecond
const pipeWorkers = 4

// acpPipes takes ownership of h. Only the scanner closes it, after every
// worker has returned. Never cancel I/O on a file shared with the client.
func acpPipes(h windows.Handle, parent uint32) bool {
	select {
	case pipeScans <- struct{}{}:
	default:
		windows.CloseHandle(h)
		return false
	}
	return boundedPipes(func(ctx context.Context, hits chan<- uint32) {
		defer func() { <-pipeScans }()
		defer windows.CloseHandle(h)
		s := new(handleSnapshot)
		kind, inherit := s.fileKind()
		if kind == 0 || ctx.Err() != nil {
			return
		}
		scanPipes(ctx, hits, s.query(h), kind, inherit, func(e handleEntry) bool {
			return launcherPipe(h, e, parent)
		})
	})
}

func boundedPipes(scan func(context.Context, chan<- uint32)) bool {
	ctx, cancel := context.WithTimeout(context.Background(), pipeBudget)
	defer cancel()
	hits := make(chan uint32)
	go func() {
		defer close(hits)
		scan(ctx, hits)
	}()
	var found uint32
	for {
		select {
		case <-ctx.Done():
			return false
		case dir, ok := <-hits:
			if !ok || ctx.Err() != nil {
				return false
			}
			found |= dir
			if found == windows.FILE_READ_DATA|windows.FILE_WRITE_DATA {
				return true
			}
		}
	}
}

// A single pipe with a pending synchronous read must not block checks of
// unrelated handles. Workers pull from the same queue and stop on success
// or timeout. Require separate inherited read-only and write-only entries.
func scanPipes(ctx context.Context, hits chan<- uint32, entries []handleEntry, kind, inherit uint32, matches func(handleEntry) bool) {
	var next atomic.Uint32
	var wg sync.WaitGroup
	for range min(pipeWorkers, len(entries)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(entries) {
					return
				}
				e := entries[i]
				dir := e.access & (windows.FILE_READ_DATA | windows.FILE_WRITE_DATA)
				if e.kind != kind || e.attributes&inherit == 0 || e.value == 0 || e.value == windows.InvalidHandle {
					continue
				}
				if (dir != windows.FILE_READ_DATA && dir != windows.FILE_WRITE_DATA) || !matches(e) {
					continue
				}
				select {
				case hits <- dir:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	wg.Wait()
}

// Request at most the source handle's existing metadata bit. A write-only
// handle may lack it. Never duplicate stream data rights or query a name.
func launcherPipe(h windows.Handle, e handleEntry, parent uint32) bool {
	var p windows.Handle
	access := e.access & windows.FILE_READ_ATTRIBUTES
	if windows.DuplicateHandle(h, e.value, windows.CurrentProcess(), &p, access, false, 0) != nil {
		return false
	}
	defer windows.CloseHandle(p)
	kind, err := windows.GetFileType(p)
	if err != nil || kind != windows.FILE_TYPE_PIPE {
		return false
	}
	var server, client uint32
	return windows.GetNamedPipeServerProcessId(p, &server) == nil && server == parent ||
		windows.GetNamedPipeClientProcessId(p, &client) == nil && client == parent
}
