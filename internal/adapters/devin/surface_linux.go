package devin

import (
	"os"
	"strconv"
	"strings"
	"time"
)

func processInfo(pid int) process {
	base := "/proc/" + strconv.Itoa(pid)
	image, err := os.Readlink(base + "/exe")
	if err != nil {
		return process{}
	}
	stat, err := os.ReadFile(base + "/stat")
	if err != nil {
		return process{}
	}
	// comm is enclosed in parentheses and can itself contain parentheses.
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	if len(fields) < 2 {
		return process{}
	}
	parent, _ := strconv.Atoi(fields[1])
	return process{image, parent}
}

// Require the two distinct stdio pipes to have peers in the launcher.
// Only inspect the descriptors' file identities, never their contents.
func acpPipes(child, parent int) bool {
	dir := "/proc/" + strconv.Itoa(child) + "/fd/"
	in, err := os.Stat(dir + "0")
	if err != nil || in.Mode()&os.ModeNamedPipe == 0 {
		return false
	}
	out, err := os.Stat(dir + "1")
	if err != nil || out.Mode()&os.ModeNamedPipe == 0 || os.SameFile(in, out) {
		return false
	}
	peers := "/proc/" + strconv.Itoa(parent) + "/fd/"
	f, err := os.Open(peers)
	if err != nil {
		return false
	}
	defer f.Close()
	// Peers can appear late in a busy launcher. Bound synchronous work by
	// elapsed time and stream descriptor names without retaining the list.
	deadline := time.Now().Add(75 * time.Millisecond)
	var reader, writer bool
	for time.Now().Before(deadline) {
		names, err := f.Readdirnames(128)
		if err != nil || len(names) == 0 {
			return false
		}
		for _, name := range names {
			if info, err := os.Stat(peers + name); err == nil {
				reader = reader || os.SameFile(out, info)
				writer = writer || os.SameFile(in, info)
				if reader && writer {
					return true
				}
			}
		}
	}
	return false
}
