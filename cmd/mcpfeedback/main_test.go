package main

import (
	"errors"
	"io"
	"strings"
	"testing"
)

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestWriteError(t *testing.T) {
	for _, format := range []string{"table", "ndjson"} {
		t.Run(format, func(t *testing.T) {
			input := strings.NewReader(`{"body":"example","type":"bug","source":"model"}`)
			err := run([]string{"-format", format}, input, brokenWriter{}, io.Discard)
			if !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("got %v, want closed pipe", err)
			}
		})
	}
}
