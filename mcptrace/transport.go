package mcptrace

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Transport returns a transport that connects through t and records every
// JSON-RPC message its connections exchange. A message the connection writes
// is recorded as send and a message it reads as recv, so the trace takes the
// point of view of the side that connects with the returned transport.
//
// Transport works with any SDK transport, including the in-memory ones, since
// it records decoded messages rather than bytes. The recorded JSON is the
// SDK's encoding of each message, not necessarily the bytes on the wire, and
// HTTP headers are not seen; use RoundTripper or Handler to record those.
//
// A message is recorded once the connection has finished reading or writing
// it. A response is never recorded before the request it answers, but other
// messages a peer sends in reaction to a write may be recorded just before
// that write. A failure to write the trace does not interrupt the session.
func Transport(t mcp.Transport, trace *Writer) mcp.Transport {
	return &transport{t: t, trace: trace}
}

type transport struct {
	t     mcp.Transport
	trace *Writer
}

func (t *transport) Connect(ctx context.Context) (mcp.Connection, error) {
	if t.t == nil {
		return nil, fmt.Errorf("nil transport")
	}
	if t.trace == nil {
		return nil, fmt.Errorf("nil trace writer")
	}
	// LoggingTransport forwards the session state hooks that SDK sessions
	// look up on a connection, which a Connection defined here could not.
	logging := &mcp.LoggingTransport{Transport: t.t, Writer: &logWriter{trace: t.trace}}
	return logging.Connect(ctx)
}

// logWriter converts the line-oriented log of an mcp.LoggingTransport into
// trace records.
//
// LoggingTransport logs a message it wrote only after the write completes,
// by which time the peer may have answered and the answer may have been
// logged. A trace must not show a response before its request, so logWriter
// holds a response that arrives early until the request it answers is logged.
type logWriter struct {
	trace *Writer
	mu    sync.Mutex
	buf   []byte
	sent  map[string]bool   // IDs of requests recorded and not yet answered
	early map[string][]byte // responses read before their request was logged
	wait  time.Duration     // if nonzero, replaces earlyResponseWait
}

// earlyResponseWait bounds how long a response is held. The log line for a
// completed write follows within microseconds, so a response still held after
// this long answers no request of ours and is recorded as it is.
const earlyResponseWait = time.Second

func (w *logWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := bytes.Clone(w.buf[:i])
		w.buf = w.buf[i+1:]
		var err error
		// Lines that report read or write errors match neither prefix.
		if message, ok := bytes.CutPrefix(line, []byte("write: ")); ok {
			err = w.wrote(message)
		} else if message, ok := bytes.CutPrefix(line, []byte("read: ")); ok {
			err = w.read(message)
		}
		if err != nil {
			return len(p), err
		}
	}
}

// wrote records a message the connection wrote, followed by the response to
// it if that was read first.
func (w *logWriter) wrote(message []byte) error {
	if err := w.record("send", message); err != nil {
		return err
	}
	id, isRequest := messageID(message)
	if id == "" || !isRequest {
		return nil
	}
	if response, ok := w.early[id]; ok {
		delete(w.early, id)
		return w.record("recv", response)
	}
	if w.sent == nil {
		w.sent = make(map[string]bool)
	}
	w.sent[id] = true
	return nil
}

// read records a message the connection read, unless it is a response whose
// request has not been logged yet.
func (w *logWriter) read(message []byte) error {
	id, isRequest := messageID(message)
	if id == "" || isRequest {
		return w.record("recv", message)
	}
	if w.sent[id] {
		delete(w.sent, id)
		return w.record("recv", message)
	}
	if _, held := w.early[id]; held {
		return w.record("recv", message)
	}
	if w.early == nil {
		w.early = make(map[string][]byte)
	}
	w.early[id] = message
	wait := earlyResponseWait
	if w.wait != 0 {
		wait = w.wait
	}
	time.AfterFunc(wait, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		// Compare addresses: by now the ID may belong to a later response.
		if response, ok := w.early[id]; ok && &response[0] == &message[0] {
			delete(w.early, id)
			_ = w.record("recv", response)
		}
	})
	return nil
}

func (w *logWriter) record(direction string, message []byte) error {
	return w.trace.Write(Record{Direction: direction, Message: message, Time: time.Now()})
}

// messageID returns the identity of the ID of a JSON-RPC message, or "" if it
// has none, and reports whether the message is a request.
func messageID(message []byte) (id string, isRequest bool) {
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method *string         `json:"method"`
	}
	if json.Unmarshal(message, &m) != nil || len(m.ID) == 0 {
		return "", false
	}
	id, _ = idIdentity(m.ID)
	return id, m.Method != nil
}
