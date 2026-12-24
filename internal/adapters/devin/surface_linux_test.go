package devin

import (
	"os"
	"os/exec"
	"testing"
)

func TestACPPipePeers(t *testing.T) { checkACPPipePeers(t) }
func checkACPPipePeers(t *testing.T) {
	t.Helper()
	for _, duplex := range []bool{false, true} {
		cmd := exec.Command("/bin/cat")
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if duplex {
			if _, err := cmd.StdoutPipe(); err != nil {
				t.Fatal(err)
			}
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		got := acpPipes(pid, os.Getpid())
		foreign := acpPipes(pid, os.Getppid())
		proc := processInfo(pid)
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if got != duplex || foreign || proc.parent != os.Getpid() {
			t.Fatal("pipe or parent mismatch", got, foreign)
		}
	}
}

func TestACPPipesHighFD(t *testing.T) {
	for range 300 {
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
	}
	checkACPPipePeers(t)
}
