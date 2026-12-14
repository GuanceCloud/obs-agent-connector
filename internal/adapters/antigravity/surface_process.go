package antigravity

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"unicode"
)

const maxProcessBytes = 128 << 10

var errAncestor = errors.New("Antigravity ancestor is unavailable")

func readAncestor(ctx context.Context, pid int) (ancestorProcess, error) {
	switch runtime.GOOS {
	case "windows":
		return ancestorProcess{}, errAncestor
	case "linux":
		return readProcAncestor(pid)
	case "darwin":
		return readPSAncestor(ctx, pid)
	default:
		if process, err := readProcAncestor(pid); err == nil {
			return process, nil
		}
		return readPSAncestor(ctx, pid)
	}
}

func readProcAncestor(pid int) (ancestorProcess, error) {
	base := "/proc/" + strconv.Itoa(pid)
	stat, err := readRegularFile(base+"/stat", maxProcessBytes)
	if err != nil {
		return ancestorProcess{}, err
	}
	parent, err := parseProcParent(string(stat))
	if err != nil {
		return ancestorProcess{}, err
	}
	command, err := readRegularFile(base+"/cmdline", maxProcessBytes)
	if err != nil {
		return ancestorProcess{}, err
	}
	return ancestorProcess{parentPID: parent, command: strings.ReplaceAll(string(command), "\x00", " ")}, nil
}

func parseProcParent(stat string) (int, error) {
	// The name can include spaces and parentheses. The state and parent PID
	// follow its final closing parenthesis.
	end := strings.LastIndexByte(stat, ')')
	if end < 0 || !strings.Contains(stat[:end], "(") {
		return 0, errAncestor
	}
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 2 || len(fields[0]) != 1 {
		return 0, errAncestor
	}
	return parseParentPID(fields[1])
}

func readPSAncestor(ctx context.Context, pid int) (ancestorProcess, error) {
	command := exec.CommandContext(ctx, "/bin/ps", "-ww", "-o", "ppid=,args=", "-p", strconv.Itoa(pid))
	command.Env = []string{"LC_ALL=C"}
	output, err := command.Output()
	if err != nil || len(output) > maxProcessBytes {
		return ancestorProcess{}, errAncestor
	}
	return parsePSAncestor(string(output))
}

func parsePSAncestor(output string) (ancestorProcess, error) {
	line := strings.TrimSpace(output)
	end := strings.IndexFunc(line, unicode.IsSpace)
	if end < 0 {
		return ancestorProcess{}, errAncestor
	}
	parent, err := parseParentPID(line[:end])
	if err != nil {
		return ancestorProcess{}, err
	}
	return ancestorProcess{parentPID: parent, command: strings.TrimSpace(line[end:])}, nil
}

func parseParentPID(value string) (int, error) {
	pid, err := strconv.Atoi(value)
	if err != nil || pid < 0 {
		return 0, errAncestor
	}
	return pid, nil
}
