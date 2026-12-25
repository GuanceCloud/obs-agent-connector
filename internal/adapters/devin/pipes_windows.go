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
func (s *handleSnapshot) fileKind() uint32 {
	var r, w windows.Handle
	if windows.CreatePipe(&r, &w, nil, 0) != nil {
		return 0
	}
	defer windows.CloseHandle(r)
	defer windows.CloseHandle(w)
	for _, e := range s.query(windows.CurrentProcess()) {
		if e.value == r {
			return e.kind
		}
	}
	return 0
}

// A Windows hook runs in a short-lived process. A synchronous provider may
// hold a duplicated file object past our deadline. Keep both scans and
// workers bounded even when called repeatedly from a long-lived process.
var pipeScans = make(chan struct{}, 2)

const pipeBudget = 100 * time.Millisecond
const pipeWorkers = 4

// acpPipes takes ownership of h. Only the scanner closes it, after every
// worker has returned. Never cancel I/O on a file shared with the client.
func acpPipes(h windows.Handle, parent uint32, console bool) bool {
	select {
	case pipeScans <- struct{}{}:
	default:
		windows.CloseHandle(h)
		return false
	}
	return boundedPipes(func(ctx context.Context, report func(pipeHit)) {
		defer func() { <-pipeScans }()
		defer windows.CloseHandle(h)
		s := new(handleSnapshot)
		kind := s.fileKind()
		if kind == 0 || ctx.Err() != nil {
			return
		}
		scanPipes(ctx, s.query(h), kind, func(e handleEntry) {
			launcherPipe(h, e, parent, console, report)
		})
	})
}

type pipeHit struct {
	direction uint32 // Verified launcher endpoint, or zero for a pipe type alone.
	writer    windows.Handle
	readPipe  bool
}

func boundedPipes(scan func(context.Context, func(pipeHit))) bool {
	ctx, cancel := context.WithTimeout(context.Background(), pipeBudget)
	defer cancel()
	hits := make(chan pipeHit)
	go func() {
		defer close(hits)
		scan(ctx, func(hit pipeHit) {
			select {
			case hits <- hit:
			case <-ctx.Done():
			}
		})
	}()
	var directions uint32
	var writer windows.Handle
	var twoOutputs, readPipe bool
	for {
		select {
		case <-ctx.Done():
			return false
		case hit, ok := <-hits:
			if !ok || ctx.Err() != nil {
				return false
			}
			directions |= hit.direction
			if hit.writer != 0 {
				twoOutputs = twoOutputs || writer != 0 && writer != hit.writer
				writer = hit.writer
			}
			readPipe = readPipe || hit.readPipe
			if directions == windows.FILE_READ_DATA|windows.FILE_WRITE_DATA || (twoOutputs && readPipe) {
				return true
			}
		}
	}
}

// The inherit flag controls propagation to the next child. A running ACP
// harness can clear it on its own stdio. Check the live pipe objects instead.
func scanPipes(ctx context.Context, entries []handleEntry, kind uint32, probe func(handleEntry)) {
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
				if e.kind != kind || e.value == 0 || e.value == windows.InvalidHandle {
					continue
				}
				if dir == windows.FILE_READ_DATA || dir == windows.FILE_WRITE_DATA {
					probe(e)
				}
			}
		}()
	}
	wg.Wait()
}

// Request only existing metadata and synchronization rights. Never
// duplicate stream data rights, query a name or change the pipe mode.
func launcherPipe(h windows.Handle, e handleEntry, parent uint32, console bool, report func(pipeHit)) {
	var p windows.Handle
	dir := e.access & (windows.FILE_READ_DATA | windows.FILE_WRITE_DATA)
	access := e.access & windows.FILE_READ_ATTRIBUTES
	if console && dir == windows.FILE_READ_DATA && access != 0 {
		access |= e.access & windows.SYNCHRONIZE
	}
	if windows.DuplicateHandle(h, e.value, windows.CurrentProcess(), &p, access, false, 0) != nil {
		return
	}
	defer windows.CloseHandle(p)
	kind, err := windows.GetFileType(p)
	if err != nil || kind != windows.FILE_TYPE_PIPE {
		return
	}
	// The CLI keeps a synchronous read pending. A PID query on that file
	// object can wait behind it, even through a metadata-only duplicate.
	// In a shared console, allow the observed three-pipe layout instead:
	// a non-signaled read pipe plus two independent launcher-created outputs.
	// The zero-time wait is not by itself evidence of a connected peer.
	if access&windows.SYNCHRONIZE != 0 {
		if state, err := windows.WaitForSingleObject(p, 0); err == nil && state == uint32(windows.WAIT_TIMEOUT) {
			report(pipeHit{readPipe: true})
			return
		}
	}
	var server, client uint32
	fromServer := windows.GetNamedPipeServerProcessId(p, &server) == nil && server == parent
	fromClient := windows.GetNamedPipeClientProcessId(p, &client) == nil && client == parent
	if !fromServer && !fromClient {
		return
	}
	hit := pipeHit{direction: dir}
	// Two handles to the same output are not independent. Require a single
	// handle per object in the snapshot and both endpoint PIDs on each.
	if console && dir == windows.FILE_WRITE_DATA && e.references == 1 && fromServer && fromClient {
		hit.writer = e.value
	}
	report(hit)
}
