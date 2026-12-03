package app

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"

	"github.com/rivo/uniseg"
)

const (
	outputColumnGap  = "  "
	minFlexibleWidth = 16
)

type flexibleColumn struct {
	index      int
	abbreviate bool
}

func writeTerminalTable(out io.Writer, headers []string, rows [][]string, columns int, flexible ...flexibleColumn) {
	// Leave the last terminal cell free to avoid wrapping at the right margin.
	lineWidth := max(1, columns-1)
	widths := make([]int, len(headers))
	for i, header := range headers {
		widths[i] = uniseg.StringWidth(header)
	}
	cells := make([][]string, len(rows))
	for i, row := range rows {
		cells[i] = make([]string, len(headers))
		for column := range headers {
			if column >= len(row) {
				continue
			}
			value := terminalCell(row[column])
			cells[i][column] = value
			for _, line := range strings.Split(value, "\n") {
				widths[column] = max(widths[column], uniseg.StringWidth(line))
			}
		}
	}

	if !fitTerminalColumns(widths, flexible, lineWidth) {
		writeTerminalRecords(out, headers, cells, lineWidth)
		return
	}

	separator := make([]string, len(headers))
	for i, width := range widths {
		separator[i] = strings.Repeat("-", width)
	}
	writeTerminalRow(out, headers, widths)
	writeTerminalRow(out, separator, widths)
	for _, row := range cells {
		for _, column := range flexible {
			if column.abbreviate {
				value := strings.ReplaceAll(row[column.index], "\n", " ")
				row[column.index] = shortenTerminalPath(value, widths[column.index])
			}
		}
		writeTerminalRow(out, row, widths)
	}
}

func fitTerminalColumns(widths []int, flexible []flexibleColumn, lineWidth int) bool {
	remaining := lineWidth - len(outputColumnGap)*(len(widths)-1)
	for _, width := range widths {
		remaining -= width
	}
	if remaining >= 0 {
		return true
	}

	minimum := 0
	for _, column := range flexible {
		width := widths[column.index]
		remaining += width
		minimum += min(minFlexibleWidth, width)
	}
	if remaining < minimum {
		return false
	}

	// Give short columns their full width before sharing space among longer ones.
	ordered := slices.Clone(flexible)
	slices.SortFunc(ordered, func(a, b flexibleColumn) int {
		return widths[a.index] - widths[b.index]
	})
	for i, column := range ordered {
		width := min(widths[column.index], remaining/(len(ordered)-i))
		widths[column.index] = width
		remaining -= width
	}
	return true
}

func writeTerminalRow(out io.Writer, row []string, widths []int) {
	wrapped := make([][]string, len(row))
	height := 1
	for i, value := range row {
		wrapped[i] = wrapTerminalText(value, widths[i])
		height = max(height, len(wrapped[i]))
	}
	for i := 0; i < height; i++ {
		var line strings.Builder
		for column, cells := range wrapped {
			if column > 0 {
				line.WriteString(outputColumnGap)
			}
			cell := ""
			if i < len(cells) {
				cell = cells[i]
			}
			line.WriteString(cell)
			line.WriteString(strings.Repeat(" ", widths[column]-uniseg.StringWidth(cell)))
		}
		fmt.Fprintln(out, strings.TrimRight(line.String(), " "))
	}
}

func writeTerminalRecords(out io.Writer, headers []string, rows [][]string, width int) {
	for i, row := range rows {
		if i > 0 {
			fmt.Fprintln(out)
		}
		for column, header := range headers {
			writeTerminalValue(out, header, row[column], width)
		}
	}
}

func writeTerminalDetails(out io.Writer, rows [][2]string, columns int, unwrappedKeys ...string) {
	lineWidth := max(1, columns-1)
	labelWidth := 0
	labels := make([]string, len(rows))
	for i, row := range rows {
		labels[i] = strings.ReplaceAll(terminalCell(row[0]), "\n", " ")
		labelWidth = max(labelWidth, uniseg.StringWidth(labels[i]))
	}
	align := lineWidth-labelWidth-2 >= minFlexibleWidth
	for i, row := range rows {
		label := labels[i]
		if align {
			label += strings.Repeat(" ", labelWidth-uniseg.StringWidth(label))
		}
		if slices.Contains(unwrappedKeys, row[0]) {
			fmt.Fprintf(out, "%s: %s\n", label, row[1])
			continue
		}
		writeTerminalValue(out, label, terminalCell(row[1]), lineWidth)
	}
}

func writeTerminalValue(out io.Writer, label, value string, width int) {
	prefix := label + ": "
	indent := uniseg.StringWidth(prefix)
	minimum := min(minFlexibleWidth, max(2, uniseg.StringWidth(value)))
	if width-indent < minimum {
		for _, line := range wrapTerminalText(label+":", width) {
			fmt.Fprintln(out, line)
		}
		prefix = ""
		indent = 0
	}
	padding := strings.Repeat(" ", indent)
	for _, line := range wrapTerminalText(value, width-indent) {
		fmt.Fprintln(out, prefix+line)
		prefix = padding
	}
}

func terminalCell(value string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t' || r == '\r':
			return ' '
		case unicode.IsControl(r):
			return '?'
		default:
			return r
		}
	}, strings.ReplaceAll(value, "\r\n", "\n"))
}

func shortenTerminalPath(value string, width int) string {
	total := uniseg.StringWidth(value)
	if total <= width {
		return value
	}
	const ellipsis = "..."
	budget := width - len(ellipsis)
	// Give more space to the tail, keeping the filename whole where it fits.
	prefixWidth := budget / 3
	if separator := strings.LastIndexAny(value, `/\`); separator >= 0 {
		filenameWidth := uniseg.StringWidth(value[separator+1:])
		prefixWidth = min(prefixWidth, max(0, budget-filenameWidth))
	}
	prefixEnd := 0
	used := 0
	clusters := uniseg.NewGraphemes(value)
	for clusters.Next() {
		_, end := clusters.Positions()
		used += clusters.Width()
		if used <= prefixWidth {
			prefixEnd = end
		}
		if total-used <= budget-prefixWidth {
			return value[:prefixEnd] + ellipsis + value[end:]
		}
	}
	return ellipsis
}

func wrapTerminalText(value string, width int) []string {
	var wrapped []string
	for _, line := range strings.Split(value, "\n") {
		for {
			clusters := uniseg.NewGraphemes(line)
			end, used, breakAt := 0, 0, 0
			for clusters.Next() {
				if used+clusters.Width() > width && end > 0 {
					break
				}
				used += clusters.Width()
				_, end = clusters.Positions()
				if clusters.LineBreak() == uniseg.LineCanBreak {
					breakAt = end
				}
			}
			if used > width {
				// A single grapheme may occupy more cells than the column.
				wrapped = append(wrapped, "?")
			} else if end == len(line) {
				wrapped = append(wrapped, line)
			} else {
				if breakAt > 0 {
					end = breakAt
				}
				wrapped = append(wrapped, strings.TrimRight(line[:end], " "))
			}
			if end == len(line) {
				break
			}
			line = line[end:]
		}
	}
	return wrapped
}
