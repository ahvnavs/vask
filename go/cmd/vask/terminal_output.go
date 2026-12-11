package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

func terminalColumns(output *os.File) int {
	if columns, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && columns > 0 {
		return columns
	}
	columns, _, _ := term.GetSize(int(output.Fd()))
	return columns
}

type terminalTable interface {
	io.Writer
	Flush() error
}

func newTerminalTable(output *os.File) terminalTable {
	if width := terminalColumns(output); width > 0 {
		return &adaptiveTable{output: output, width: width}
	}
	return tabwriter.NewWriter(output, 0, 2, 2, ' ', 0)
}

type adaptiveTable struct {
	bytes.Buffer
	output io.Writer
	width  int
}

func (t *adaptiveTable) Flush() error {
	lines := strings.Split(strings.TrimSuffix(t.String(), "\n"), "\n")
	t.Reset()
	headings := strings.Split(lines[0], "\t")
	widths := make([]int, len(headings))
	rows := make([][]string, 0, len(lines))
	for _, line := range lines {
		cells := strings.SplitN(line, "\t", len(headings))
		for i, value := range cells {
			cells[i] = strings.ReplaceAll(value, "\t", " ")
			widths[i] = max(widths[i], ansi.StringWidth(cells[i]))
		}
		rows = append(rows, cells)
	}

	total := 2 * (len(widths) - 1)
	for _, width := range widths {
		total += width
	}
	if len(rows) > 1 && (t.width < 80 || total > t.width) {
		out := terminalWrapWriter{output: t.output, width: t.width}
		for n, row := range rows[1:] {
			if n > 0 {
				if _, err := fmt.Fprintln(out); err != nil {
					return err
				}
			}
			for i, value := range row {
				if _, err := fmt.Fprintf(out, "%s: %s\n", ansi.Strip(headings[i]), value); err != nil {
					return err
				}
			}
		}
		return nil
	}
	out := terminalWrapWriter{output: t.output, width: t.width}
	for _, cells := range rows {
		var row strings.Builder
		for i, value := range cells {
			row.WriteString(value)
			if i < len(cells)-1 {
				row.WriteString(strings.Repeat(" ", 2+widths[i]-ansi.StringWidth(value)))
			}
		}
		if _, err := fmt.Fprintln(out, row.String()); err != nil {
			return err
		}
	}
	return nil
}

type terminalWrapWriter struct {
	output io.Writer
	width  int
}

func (w terminalWrapWriter) Write(p []byte) (int, error) {
	body := string(p)
	if w.width > 0 {
		body = ansi.Wrap(body, w.width, "")
	}
	if _, err := io.WriteString(w.output, body); err != nil {
		return 0, err
	}
	return len(p), nil
}
