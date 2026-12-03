package mcpfeedback

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"
)

// A FileSink is the path of a local JSON Lines file. Each Store opens the
// file for append, creating it with mode 0600 if needed, and closes it again.
// An existing nonempty file must end in a newline.
type FileSink string

// Store appends r as one JSON object followed by a newline.
// Concurrent calls may append to the same local file.
func (path FileSink) Store(ctx context.Context, r Record) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.OpenFile(string(path), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if size := st.Size(); size > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], size-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			return fmt.Errorf("append %s: missing final newline", path)
		}
	}
	return json.NewEncoder(f).Encode(r)
}

// A MemorySink keeps records in memory. Its zero value is ready for use.
// It is safe for concurrent use.
type MemorySink struct {
	mu      sync.Mutex
	records []Record
}

// Store appends r to the sink.
func (s *MemorySink) Store(ctx context.Context, r Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.records = append(s.records, r)
	return nil
}

// Records returns a copy of the records in the order they were stored.
func (s *MemorySink) Records() []Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.records)
}
