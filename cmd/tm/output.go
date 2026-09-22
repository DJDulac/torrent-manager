package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
)

// render writes a result in the format selected by --output. Data always
// goes to stdout; diagnostics go to stderr.
func (a *app) render(headers []string, rows [][]string, raw any) error {
	switch a.cmd.String("output") {
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(raw)
	case "csv":
		w := csv.NewWriter(os.Stdout)
		if err := w.Write(headers); err != nil {
			return err
		}
		for _, row := range rows {
			if err := w.Write(row); err != nil {
				return err
			}
		}
		w.Flush()
		return w.Error()
	default:
		return renderTable(headers, rows)
	}
}

func renderTable(headers []string, rows [][]string) error {
	if len(rows) == 0 {
		fmt.Fprintln(os.Stdout, "(no rows)")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, strings.Join(headers, "\t"))
	for _, row := range rows {
		fmt.Fprintln(w, strings.Join(row, "\t"))
	}
	return w.Flush()
}

// truncate shortens a value so a table stays readable in a terminal.
func truncate(s string, max int) string {
	if max <= 1 || len([]rune(s)) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

// shortHash renders the first eight characters of an infohash, which is
// enough to recognise and short enough to scan.
func shortHash(h string) string {
	if len(h) > 8 {
		return h[:8]
	}
	return h
}

// stderr is where human-facing progress goes, keeping stdout clean for
// machine-readable output.
func stderr() *os.File { return os.Stderr }
