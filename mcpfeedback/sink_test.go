package mcpfeedback_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/tmc/mcp/mcpfeedback"
)

func TestFileSink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feedback.jsonl")
	sink := mcpfeedback.FileSink(path)
	// Callers may also store records directly. JSON quoting must keep each
	// object on one line, including when the body contains literal newlines.
	testConcurrentStore(t, sink, func() []mcpfeedback.Record {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasSuffix(b, []byte("\n")) {
			t.Fatal("missing final newline")
		}
		var records []mcpfeedback.Record
		for line := range strings.SplitSeq(strings.TrimSuffix(string(b), "\n"), "\n") {
			var r mcpfeedback.Record
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatal(err)
			}
			records = append(records, r)
		}
		return records
	})
}

func TestMemorySink(t *testing.T) {
	var sink mcpfeedback.MemorySink
	testConcurrentStore(t, &sink, sink.Records)
	snapshot := sink.Records()
	snapshot[0].Body = ""
	if sink.Records()[0].Body == "" {
		t.Fatal("Records returned a shared slice")
	}
}

func TestFileSinkMissingNewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feedback.jsonl")
	const last = `{"body":"last record"}`
	if err := os.WriteFile(path, []byte(last), 0600); err != nil {
		t.Fatal(err)
	}
	sink := mcpfeedback.FileSink(path)
	if err := sink.Store(t.Context(), mcpfeedback.Record{}); err == nil {
		t.Fatal("Store accepted a missing final newline")
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != last {
		t.Fatalf("file after Store = %q, %v", got, err)
	}
}

func testConcurrentStore(t *testing.T, sink mcpfeedback.Sink, read func() []mcpfeedback.Record) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := sink.Store(ctx, mcpfeedback.Record{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Store returned %v", err)
	}

	const n = 32
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			r := mcpfeedback.Record{Body: fmt.Sprintf("%02d\n\"%%s\"", i)}
			if err := sink.Store(t.Context(), r); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	records := read()
	if len(records) != n {
		t.Fatalf("got %d records, want %d", len(records), n)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Body < records[j].Body })
	for i, r := range records {
		if want := fmt.Sprintf("%02d\n\"%%s\"", i); r.Body != want {
			t.Errorf("body = %q, want %q", r.Body, want)
		}
	}
}
