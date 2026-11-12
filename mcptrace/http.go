package mcptrace

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// RoundTripper records JSON messages sent and received by an HTTP client.
// It preserves request and response streaming and recognizes JSON bodies and
// server-sent-event data lines. Each record carries the Mcp-* headers of the
// HTTP message that held it; see [Record.Header].
type RoundTripper struct {
	Transport http.RoundTripper
	Trace     *Writer
}

// RoundTrip implements http.RoundTripper.
func (t *RoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	transport := t.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if t.Trace == nil {
		return nil, fmt.Errorf("nil trace writer")
	}
	copyReq := req.Clone(req.Context())
	if req.Body != nil {
		copyReq.Body = newCaptureBody(req.Body, t.Trace, "send", headerMetadata(req.Header))
	}
	resp, err := transport.RoundTrip(copyReq)
	if err != nil {
		return resp, err
	}
	if resp.Body != nil {
		resp.Body = newCaptureBody(resp.Body, t.Trace, "recv", headerMetadata(resp.Header))
	}
	return resp, nil
}

// Handler records JSON messages received and sent by an HTTP server handler.
// Each record carries the Mcp-* headers of the HTTP message that held it; see
// [Record.Header].
func Handler(next http.Handler, trace *Writer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if trace == nil {
			http.Error(w, "trace writer unavailable", http.StatusInternalServerError)
			return
		}
		if req.Body != nil {
			req.Body = newCaptureBody(req.Body, trace, "recv", headerMetadata(req.Header))
		}
		capture := &captureResponseWriter{ResponseWriter: w, trace: trace}
		next.ServeHTTP(capture, req)
		if err := capture.flush(); err != nil {
			// The handler has already returned; HTTP has no way to report this error.
			// The underlying response has still been delivered to the caller.
			return
		}
	})
}

type captureBody struct {
	io.ReadCloser
	trace     *Writer
	direction string
	metadata  []string
	mu        sync.Mutex
	buf       []byte
	err       error
	closed    bool
}

func newCaptureBody(src io.ReadCloser, trace *Writer, direction string, metadata []string) *captureBody {
	return &captureBody{ReadCloser: src, trace: trace, direction: direction, metadata: metadata}
}

func (b *captureBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > 0 {
		b.buf = append(b.buf, p[:n]...)
		if len(b.buf) > 16<<20 {
			b.err = fmt.Errorf("HTTP trace message exceeds 16 MiB")
		}
		if recErr := b.lines(false); recErr != nil && b.err == nil {
			b.err = recErr
		}
	}
	if err == io.EOF {
		if recErr := b.lines(true); recErr != nil && b.err == nil {
			b.err = recErr
		}
	}
	if b.err != nil {
		return n, fmt.Errorf("record HTTP body: %w", b.err)
	}
	return n, err
}

func (b *captureBody) lines(final bool) error {
	for {
		i := bytes.IndexByte(b.buf, '\n')
		if i < 0 {
			if final && len(bytes.TrimSpace(b.buf)) > 0 {
				if err := recordLine(b.trace, b.direction, b.buf, b.metadata); err != nil {
					return err
				}
				b.buf = nil
			}
			return nil
		}
		line := append([]byte(nil), b.buf[:i]...)
		b.buf = b.buf[i+1:]
		if err := recordLine(b.trace, b.direction, line, b.metadata); err != nil {
			return err
		}
	}
}

func (b *captureBody) Close() error {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		if err := b.lines(true); err != nil && b.err == nil {
			b.err = err
		}
	}
	err := b.err
	b.mu.Unlock()
	closeErr := b.ReadCloser.Close()
	if err != nil {
		return fmt.Errorf("record HTTP body: %w", err)
	}
	return closeErr
}

type captureResponseWriter struct {
	http.ResponseWriter
	trace *Writer
	mu    sync.Mutex
	buf   []byte
	err   error

	// metadata holds the response headers as of the first Write,
	// when net/http sends them.
	metadata    []string
	wroteHeader bool
}

func (w *captureResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *captureResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.mu.Lock()
		if !w.wroteHeader {
			w.wroteHeader = true
			w.metadata = headerMetadata(w.Header())
		}
		w.buf = append(w.buf, p[:n]...)
		if len(w.buf) > 16<<20 {
			w.err = fmt.Errorf("HTTP trace message exceeds 16 MiB")
		} else if recErr := w.lines(false); recErr != nil && w.err == nil {
			w.err = recErr
		}
		w.mu.Unlock()
	}
	return n, err
}

func (w *captureResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *captureResponseWriter) lines(final bool) error {
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			if final && len(bytes.TrimSpace(w.buf)) > 0 {
				if err := recordLine(w.trace, "send", w.buf, w.metadata); err != nil {
					return err
				}
				w.buf = nil
			}
			return nil
		}
		line := append([]byte(nil), w.buf[:i]...)
		w.buf = w.buf[i+1:]
		if err := recordLine(w.trace, "send", line, w.metadata); err != nil {
			return err
		}
	}
}

func (w *captureResponseWriter) flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.lines(true); err != nil && w.err == nil {
		w.err = err
	}
	if w.err != nil {
		return fmt.Errorf("record HTTP response: %w", w.err)
	}
	return nil
}

// sessionIDHeader is left out of traces: it is a credential for the session,
// and it differs on every run, which would defeat comparing traces.
const sessionIDHeader = "Mcp-Session-Id"

// headerMetadata returns the Mcp-* headers of h as metadata fields of the
// form name=value, with lower-case names in sorted order. A repeated header
// contributes one field per value.
func headerMetadata(h http.Header) []string {
	var metadata []string
	for name, values := range h {
		name = http.CanonicalHeaderKey(name)
		if !strings.HasPrefix(name, "Mcp-") || name == sessionIDHeader {
			continue
		}
		for _, value := range values {
			metadata = append(metadata, strings.ToLower(name)+"="+escapeMetadata(value))
		}
	}
	sort.Strings(metadata)
	return metadata
}

// Header returns the HTTP headers recorded with r, or nil if there are none.
// The HTTP recorders keep the headers whose names begin with Mcp-, such as
// Mcp-Method and Mcp-Protocol-Version, except Mcp-Session-Id. They are stored
// as metadata fields of the form mcp-name=value, in which a percent sign,
// space, or control character in the value is written as %XX.
func (r Record) Header() http.Header {
	var h http.Header
	for _, field := range r.Metadata {
		name, value, ok := strings.Cut(field, "=")
		if !ok || !strings.HasPrefix(name, "mcp-") {
			continue
		}
		if h == nil {
			h = make(http.Header)
		}
		h.Add(name, unescapeMetadata(value))
	}
	return h
}

func escapeMetadata(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= ' ' || c == '%' || c == 0x7f {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func unescapeMetadata(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, lo := unhex(s[i+1]), unhex(s[i+2])
			if hi >= 0 && lo >= 0 {
				b.WriteByte(byte(hi<<4 | lo))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unhex(c byte) int {
	switch {
	case '0' <= c && c <= '9':
		return int(c - '0')
	case 'A' <= c && c <= 'F':
		return int(c-'A') + 10
	case 'a' <= c && c <= 'f':
		return int(c-'a') + 10
	}
	return -1
}
