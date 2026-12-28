//go:build !windows

package activation

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestExecutableFIFOIsRejectedWithoutOpeningIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "copilot")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := CaptureTarget(path); err == nil {
		t.Fatal("FIFO accepted as executable")
	}
	f, err := openTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatal("nonblocking check did not return the FIFO immediately")
	}
}
