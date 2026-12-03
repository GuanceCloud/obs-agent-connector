package app

import (
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func TestDiscoverPlanFitsTerminal(t *testing.T) {
	headers := []string{"AGENT", "COMMAND", "PLUGIN", "VERSION", "ACTION"}
	command := `C:\Users\tester\AppData\Roaming\npm\node_modules\@openai\codex\node_modules\@openai\codex-win32-x64\vendor\x86_64-pc-windows-msvc\bin\codex.exe`
	unicodeCommand := "/opt/" + strings.Repeat("\u8def\u5f84/\U0001f4c1/", 14) + "cursor"
	rows := [][]string{
		{"claude-desktop", "Claude (MSIX)", "missing", "-", "install"},
		{"codex", command, "missing", "-", "install"},
		{"cursor", unicodeCommand, "installed", "v0.1.32", "skip"},
	}
	for _, tc := range []struct {
		name      string
		columns   int
		shortened bool
	}{
		{"narrow", 80, true},
		{"standard", 120, true},
		{"wide", 240, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			writeTerminalTable(&out, headers, rows, tc.columns, flexibleColumn{index: 1, abbreviate: true})
			lines := assertTerminalLineWidths(t, out.String(), tc.columns)
			if len(lines) != 2+len(rows) {
				t.Fatalf("want one line per agent, got %q", out.String())
			}
			actionAt := strings.Index(lines[0], "ACTION")
			pluginAt := strings.Index(lines[0], "PLUGIN")
			versionAt := strings.Index(lines[0], "VERSION")
			for i, row := range rows {
				line := lines[i+2]
				assertDiscoverColumn(t, line, row[2], pluginAt)
				assertDiscoverColumn(t, line, row[3], versionAt)
				assertDiscoverColumn(t, line, row[4], actionAt)
			}
			if tc.shortened {
				if !strings.Contains(lines[3], "...") || !strings.Contains(lines[3], "codex.exe") ||
					!strings.Contains(lines[4], "...") || !strings.Contains(lines[4], "cursor") {
					t.Fatalf("want shortened paths with executable names, got %q", out.String())
				}
			} else if !strings.Contains(lines[3], command) || !strings.Contains(lines[4], unicodeCommand) {
				t.Fatalf("wide terminal lost full command paths: %q", out.String())
			}
		})
	}
}

func TestDiscoverSummaryWrapsDetail(t *testing.T) {
	const columns = 66
	detail := "A failure with a diagnostic on the same line.\n" +
		`C:\Program Files\Some Application\` + strings.Repeat("LongFolder", 9) + "\nSee the very last detail."
	var out strings.Builder
	writeTerminalTable(&out, []string{"AGENT", "RESULT", "DETAIL"}, [][]string{
		{"claude-desktop", "failed", detail},
		{"codex", "installed", "version=v0.1.32"},
	}, columns, flexibleColumn{index: 2})
	lines := assertTerminalLineWidths(t, out.String(), columns)
	if len(lines) < 6 || !strings.HasPrefix(lines[2], "claude-desktop") ||
		!strings.HasPrefix(lines[len(lines)-1], "codex") {
		t.Fatalf("unexpected summary layout: %q", out.String())
	}
	detailAt := strings.Index(lines[0], "DETAIL")
	if !strings.HasPrefix(lines[2][detailAt:], "A failure") {
		t.Fatalf("detail column misaligned: %q", out.String())
	}
	var joined strings.Builder
	for i, line := range lines[2 : len(lines)-1] {
		if len(line) <= detailAt || (i > 0 && strings.TrimSpace(line[:detailAt]) != "") {
			t.Fatalf("continuation starts outside DETAIL: %q", line)
		}
		joined.WriteString(strings.Join(strings.Fields(line[detailAt:]), ""))
	}
	if joined.String() != strings.Join(strings.Fields(detail), "") {
		t.Fatalf("wrap lost detail: %q", out.String())
	}
}

func TestDiscoverNarrowTerminalUsesLabeledRecords(t *testing.T) {
	const columns = 34
	headers := []string{"AGENT", "COMMAND", "PLUGIN", "VERSION", "ACTION"}
	rows := [][]string{
		{"claude-desktop", `C:\long\` + strings.Repeat("folder", 12) + `\Claude.exe`, "installed", "v0.1.32-claude-desktop-rc2", "skip"},
		{"codex", "codex.exe", "missing", "-", "install"},
	}
	var out strings.Builder
	writeTerminalTable(&out, headers, rows, columns, flexibleColumn{index: 1, abbreviate: true})
	assertTerminalLineWidths(t, out.String(), columns)
	for _, label := range headers {
		if strings.Count(out.String(), label+": ") != len(rows) {
			t.Fatalf("want %s per agent: %q", label, out.String())
		}
	}
	if !strings.Contains(out.String(), "\n\nAGENT: codex") || strings.Contains(out.String(), "...") {
		t.Fatalf("want distinct records with the full path: %q", out.String())
	}
	section := strings.Split(strings.Split(out.String(), "COMMAND: ")[1], "PLUGIN: ")[0]
	if path := strings.Join(strings.Fields(section), ""); path != rows[0][1] {
		t.Fatalf("path lost characters: %q", path)
	}
}

func TestDiscoverSummaryHandlesOversizedGrapheme(t *testing.T) {
	ordinary := "\u0915\u093e"
	oversized := "\u0915" + strings.Repeat("\u093e", 60)
	detail := "Before " + ordinary + "\n" + oversized + " after"
	rows := [][]string{{"claude-desktop", "failed", detail}}
	for _, columns := range []int{28, 80} {
		var out strings.Builder
		writeTerminalTable(&out, []string{"AGENT", "RESULT", "DETAIL"}, rows, columns, flexibleColumn{index: 2})
		output := out.String()
		assertTerminalLineWidths(t, output, columns)
		if strings.Contains(output, oversized) || strings.Count(output, "?") != 1 ||
			!strings.Contains(output, "Before "+ordinary) || !strings.Contains(output, "after") {
			t.Fatalf("want one replacement with surrounding detail preserved: %q", output)
		}
	}
}

func TestDiscoverRedirectedOutputKeepsFullTable(t *testing.T) {
	headers := []string{"AGENT", "COMMAND", "PLUGIN", "VERSION", "ACTION"}
	path := `C:\Users\tester\` + strings.Repeat(`npm\node_modules\`, 14) + "codex.exe"
	rows := [][]string{{"codex", path, "installed", "v0.1.32", "skip"}}
	want := captureStdout(t, func() { printTable(headers, rows) })
	got := captureStdout(t, func() { printTable(headers, rows, flexibleColumn{index: 1, abbreviate: true}) })
	if got != want || !strings.Contains(got, path) {
		t.Fatalf("redirected plan differs from the full table: %q", got)
	}
}

func assertTerminalLineWidths(t *testing.T, output string, columns int) []string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	for _, line := range lines {
		if width := uniseg.StringWidth(line); width >= columns {
			t.Fatalf("line occupies %d cells in a %d-column terminal: %q", width, columns, line)
		}
	}
	return lines
}

func assertDiscoverColumn(t *testing.T, line, value string, column int) {
	t.Helper()
	if i := strings.LastIndex(line, value); i < 0 || uniseg.StringWidth(line[:i]) != column {
		t.Fatalf("want %q at terminal column %d: %q", value, column, line)
	}
}
