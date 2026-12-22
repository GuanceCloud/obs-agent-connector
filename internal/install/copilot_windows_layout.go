package install

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var windowsCopilotPayloadPath = regexp.MustCompile(`(?i)"%~dp0([^"\r\n]*[\\/]resources[\\/]app[\\/]out[\\/]cli\.js)"`)

// The already version-checked official command identifies its active payload.
// Read its literal path only; never execute batch text or guess from old folders.
func windowsCopilotCommandAppBase(command string) (string, bool) {
	name := filepath.Base(command)
	if !strings.EqualFold(name, "code.cmd") && !strings.EqualFold(name, "code-insiders.cmd") {
		return "", false
	}
	f, err := os.Open(command)
	if err != nil {
		return "", true
	}
	defer f.Close()
	const maxCommandBytes = 64 << 10
	body, err := io.ReadAll(io.LimitReader(f, maxCommandBytes+1))
	if err != nil || len(body) > maxCommandBytes {
		return "", true
	}
	matches := windowsCopilotPayloadPath.FindAllSubmatch(body, -1)
	if len(matches) != 1 {
		return "", true
	}
	relative := string(matches[0][1])
	if strings.ContainsAny(relative, ":%!\x00") {
		return "", true
	}
	command, err = filepath.Abs(command)
	if err != nil {
		return "", true
	}
	bin := filepath.Dir(command)
	if !strings.EqualFold(filepath.Base(bin), "bin") {
		return "", true
	}
	cli := filepath.Clean(filepath.Join(bin, filepath.FromSlash(strings.ReplaceAll(relative, `\`, "/"))))
	within, err := filepath.Rel(filepath.Dir(bin), cli)
	if err != nil || within == ".." || strings.HasPrefix(within, ".."+string(filepath.Separator)) {
		return "", true
	}
	if info, err := os.Stat(cli); err != nil || !info.Mode().IsRegular() {
		return "", true
	}
	return filepath.Dir(filepath.Dir(cli)), true
}
