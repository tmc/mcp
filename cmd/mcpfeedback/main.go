// Command mcpfeedback summarizes feedback records from a JSONL file or stdin.
//
//	mcpfeedback [-format table|ndjson] [feedback.jsonl]
//
// Each row groups reports by client name and version, protocol version, feedback
// type, and tool. Reports counts every record. Unique counts distinct bodies in
// the group after lowercasing, collapsing whitespace, and trimming trailing
// sentence punctuation (. , ! ? ; :) from words. Numbers and word order matter.
package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"unicode"
	"unicode/utf8"

	"github.com/tmc/mcp/mcpfeedback"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "mcpfeedback:", err)
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out, stderr io.Writer) error {
	flags := flag.NewFlagSet("mcpfeedback", flag.ContinueOnError)
	flags.SetOutput(stderr)
	format := flags.String("format", "table", "output format (table or ndjson)")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: mcpfeedback [-format table|ndjson] [feedback.jsonl]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if *format != "table" && *format != "ndjson" {
		return fmt.Errorf("unknown format %q", *format)
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("at most one input file is allowed")
	}
	if flags.NArg() == 1 {
		f, err := os.Open(flags.Arg(0))
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	}
	rows, err := summarize(in)
	if err != nil {
		return err
	}
	if *format == "ndjson" {
		enc := json.NewEncoder(out)
		for _, r := range rows {
			if err := enc.Encode(r); err != nil {
				return err
			}
		}
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "CLIENT\tVERSION\tPROTOCOL\tTYPE\tTOOL\tREPORTS\tUNIQUE"); err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := fmt.Fprintf(w, "%q\t%q\t%q\t%q\t%q\t%d\t%d\n", r.ClientName, r.ClientVersion, r.ProtocolVersion, r.Type, r.Tool, r.Reports, r.Unique); err != nil {
			return err
		}
	}
	return w.Flush()
}

type key struct {
	ClientName      string `json:"clientName"`
	ClientVersion   string `json:"clientVersion"`
	ProtocolVersion string `json:"protocolVersion"`
	Type            string `json:"type"`
	Tool            string `json:"tool"`
}

type row struct {
	key
	Reports int `json:"reports"`
	Unique  int `json:"unique"`
}

func summarize(in io.Reader) ([]row, error) {
	type counts struct {
		reports int
		bodies  map[string]bool
	}
	groups := make(map[key]*counts)
	r := bufio.NewReader(in)
	for n := 1; ; n++ {
		line, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		if len(line) == 0 {
			break
		}
		var record mcpfeedback.Record
		if err := json.Unmarshal(line, &record); err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		body := normalize(record.Body)
		if body == "" || record.Type == "" {
			return nil, fmt.Errorf("line %d: missing body or type", n)
		}
		k := key{record.ClientName, record.ClientVersion, record.ProtocolVersion, record.Type, record.Tool}
		c := groups[k]
		if c == nil {
			c = &counts{bodies: make(map[string]bool)}
			groups[k] = c
		}
		c.reports++
		c.bodies[body] = true
	}
	var rows []row
	for k, c := range groups {
		rows = append(rows, row{k, c.reports, len(c.bodies)})
	}
	slices.SortFunc(rows, func(a, b row) int {
		return cmp.Or(strings.Compare(a.ClientName, b.ClientName),
			strings.Compare(a.ClientVersion, b.ClientVersion),
			strings.Compare(a.ProtocolVersion, b.ProtocolVersion),
			strings.Compare(a.Type, b.Type), strings.Compare(a.Tool, b.Tool))
	})
	return rows, nil
}

func normalize(body string) string {
	words := strings.Fields(strings.ToLower(body))
	for i, word := range words {
		stem := strings.TrimRight(word, ".,!?;:")
		last, _ := utf8.DecodeLastRuneInString(stem)
		if unicode.IsLetter(last) || unicode.IsNumber(last) {
			words[i] = stem
		}
	}
	return strings.Join(words, " ")
}
