package app

import (
	"strings"
	"testing"
)

func TestListTableFitsTerminal(t *testing.T) {
	const version = "v0.1.34-codex-work-rc6"
	base := `C:\Users\tester\AppData\Local\Programs\` + strings.Repeat(`connector\`, 5)
	config := base + "gtrace.json"
	path := base + "settings.json"
	headers := []string{"AGENT", "VERSION", "CONFIG", "PATH"}
	rows := [][]string{{"claude-desktop", version, config, path}}
	flexible := []flexibleColumn{{index: 2, abbreviate: true}, {index: 3, abbreviate: true}}

	var out strings.Builder
	writeTerminalTable(&out, headers, rows, 78, flexible...)
	lines := assertTerminalLineWidths(t, out.String(), 78)
	if len(lines) != 3 || !strings.Contains(lines[2], version) ||
		strings.Count(lines[2], "...") != 2 ||
		!strings.Contains(lines[2], "gtrace.json") || !strings.Contains(lines[2], "settings.json") {
		t.Fatalf("want agent, version, and two compact paths on one row: %q", out.String())
	}

	out.Reset()
	writeTerminalTable(&out, headers, rows, 52, flexible...)
	assertTerminalLineWidths(t, out.String(), 52)
	want := "AGENT: claude-desktopVERSION: " + version + "CONFIG: " + config + "PATH: " + path
	if strings.Join(strings.Fields(out.String()), "") != strings.Join(strings.Fields(want), "") {
		t.Fatalf("want labeled records with complete paths: %q", out.String())
	}

	redirected := captureStdout(t, func() { printTable(headers, rows, flexible...) })
	original := captureStdout(t, func() { printTable(headers, rows) })
	if redirected != original || !strings.Contains(redirected, config) || !strings.Contains(redirected, path) {
		t.Fatalf("redirected list table lost path content or spacing: %q", redirected)
	}
}

func TestTerminalDetailsWrapValues(t *testing.T) {
	path := `C:\Program Files\` + strings.Repeat(`ClaudeCode\`, 6) + "settings.json"
	rows := [][2]string{{"Agent", "claude-desktop"}, {"System Hook policy", path}}

	const columns = 50
	var out strings.Builder
	writeTerminalDetails(&out, rows, columns)
	lines := assertTerminalLineWidths(t, out.String(), columns)
	prefix := "System Hook policy: "
	if len(lines) < 3 || !strings.HasPrefix(lines[1], prefix) {
		t.Fatalf("want aligned detail output: %q", out.String())
	}
	for _, line := range lines[2:] {
		if !strings.HasPrefix(line, strings.Repeat(" ", len(prefix))) {
			t.Fatalf("want detail continuation below its value: %q", line)
		}
	}

	out.Reset()
	writeTerminalDetails(&out, rows, 15)
	assertTerminalLineWidths(t, out.String(), 15)
	want := "Agent: claude-desktopSystem Hook policy:" + path
	if strings.Join(strings.Fields(out.String()), "") != strings.Join(strings.Fields(want), "") {
		t.Fatalf("narrow details lost the label or value: %q", out.String())
	}
}

func TestRedirectedDetailsKeepExistingOutput(t *testing.T) {
	rows := [][2]string{{"Agent", "codex"}, {"Config", "a long config path\r\nsecond line"}}
	got := captureStdout(t, func() { printDetails(rows) })
	want := "Agent : codex\nConfig: a long config path\r\nsecond line\n"
	if got != want {
		t.Fatalf("redirected details changed: %q", got)
	}
}

func TestTerminalDetailsKeepCopyableCommand(t *testing.T) {
	command := "sh -c 'printf " + strings.Repeat("argument ", 7) + "'"
	rows := [][2]string{{"Update Command", command}, {"Release Page", strings.Repeat("abc", 17)}}
	var out strings.Builder

	const columns = 38
	writeTerminalDetails(&out, rows, columns, "Update Command")
	commandLine, details, _ := strings.Cut(out.String(), "\n")
	if commandLine != "Update Command: "+command {
		t.Fatalf("copyable command was changed: %q", commandLine)
	}
	assertTerminalLineWidths(t, details, columns)
}
