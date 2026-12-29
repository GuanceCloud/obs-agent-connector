package devin

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func processInfo(pid int) process {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	// comm is the executable path on macOS. Do not use args or command.
	cmd := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "ppid=,comm=")
	cmd.Env = []string{"LC_ALL=C"}
	out, err := cmd.Output()
	if err != nil {
		return process{}
	}
	first, path, ok := strings.Cut(strings.TrimSpace(string(out)), " ")
	if !ok {
		return process{}
	}
	parent, _ := strconv.Atoi(first)
	return process{strings.TrimSpace(path), parent}
}

// Select only descriptor numbers and types, never file names or argv.
func acpPipes(child, _ int) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", "-p", strconv.Itoa(child), "-d", "0,1", "-Fft")
	cmd.Env = []string{"LC_ALL=C"}
	out, err := cmd.Output()
	return err == nil && strings.Count(string(out), "\ntPIPE\n") == 2
}
