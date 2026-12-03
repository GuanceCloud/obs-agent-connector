package app

import (
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"github.com/rivo/uniseg"
)

const discoverColumnGap = "  "

func printDiscoverTable(headers []string, rows [][]string, flexibleColumn int) {
	columns := terminalColumns(os.Stdout)
	if columns <= 0 {
		printTable(headers, rows)
		return
	}
	writeDiscoverTable(os.Stdout, headers, rows, flexibleColumn, columns)
}

func writeDiscoverTable(out io.Writer, headers []string, rows [][]string, flexibleColumn, columns int) {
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

	remaining := lineWidth - len(discoverColumnGap)*(len(headers)-1)
	for i, width := range widths {
		if i != flexibleColumn {
			remaining -= width
		}
	}
	const minFlexibleWidth = 16
	if remaining < min(minFlexibleWidth, widths[flexibleColumn]) {
		writeDiscoverRecords(out, headers, cells, lineWidth)
		return
	}
	widths[flexibleColumn] = min(remaining, widths[flexibleColumn])

	separator := make([]string, len(headers))
	for i, width := range widths {
		separator[i] = strings.Repeat("-", width)
	}
	writeDiscoverRow(out, headers, widths)
	writeDiscoverRow(out, separator, widths)
	for _, row := range cells {
		if headers[flexibleColumn] == "COMMAND" {
			command := strings.ReplaceAll(row[flexibleColumn], "\n", " ")
			row[flexibleColumn] = shortenDiscoverCommand(command, widths[flexibleColumn])
		}
		writeDiscoverRow(out, row, widths)
	}
}

func writeDiscoverRow(out io.Writer, row []string, widths []int) {
	wrapped := make([][]string, len(row))
	height := 1
	for i, value := range row {
		wrapped[i] = wrapDiscoverText(value, widths[i])
		height = max(height, len(wrapped[i]))
	}
	for i := 0; i < height; i++ {
		var line strings.Builder
		for column, cells := range wrapped {
			if column > 0 {
				line.WriteString(discoverColumnGap)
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

func writeDiscoverRecords(out io.Writer, headers []string, rows [][]string, width int) {
	for i, row := range rows {
		if i > 0 {
			fmt.Fprintln(out)
		}
		for column, header := range headers {
			label := header + ": "
			indent := len(label)
			if width-indent < 2 {
				for _, line := range wrapDiscoverText(strings.TrimSpace(label), width) {
					fmt.Fprintln(out, line)
				}
				label = ""
				indent = 0
			}
			for j, line := range wrapDiscoverText(row[column], width-indent) {
				if j == 0 {
					fmt.Fprintln(out, label+line)
				} else {
					fmt.Fprintln(out, strings.Repeat(" ", indent)+line)
				}
			}
		}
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

func shortenDiscoverCommand(value string, width int) string {
	total := uniseg.StringWidth(value)
	if total <= width {
		return value
	}
	const ellipsis = "..."
	budget := width - len(ellipsis)
	// Give more space to the tail, which usually contains the executable name.
	prefixWidth := budget / 3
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

func wrapDiscoverText(value string, width int) []string {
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
