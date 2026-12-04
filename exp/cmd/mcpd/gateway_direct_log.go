package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tmc/mcp/mcpmiddleware"
)

// logDirect observes JSON-RPC at the transport boundary of a transparent route.
// A response may contain arbitrary extension fields; only its ID and error code
// are needed to log the outcome of a call.
func logDirect(next http.Handler, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Body == nil {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcp.DefaultMaxRequestBodyBytes))
		if err != nil {
			var max *http.MaxBytesError
			if errors.As(err, &max) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "cannot read request", http.StatusBadRequest)
			}
			return
		}
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))

		calls := directMessages(body)
		if len(calls) == 0 && r.Header.Get("Mcp-Method") != "" {
			calls = []directMessage{{Method: r.Header.Get("Mcp-Method")}}
		}
		resp := &directResponse{ResponseWriter: w, outcomes: make(map[jsonrpc.ID]directOutcome)}
		for _, call := range calls {
			if id, err := jsonrpc.MakeID(call.ID); err == nil && id.IsValid() {
				resp.outcomes[id] = directOutcome{}
			}
		}
		next.ServeHTTP(resp, r)
		resp.finishMessage()
		for _, call := range calls {
			if call.Method == "" { // A client's response to an upstream callback.
				continue
			}
			id, _ := jsonrpc.MakeID(call.ID)
			outcome := resp.outcomes[id]
			err := outcome.err
			log := logger
			if resp.status >= 400 {
				err = fmt.Errorf("HTTP %d", resp.status)
			} else if id.IsValid() && !outcome.seen {
				log = logger.With("outcome", "unknown")
			}
			mcpmiddleware.LogMethod(r.Context(), log, call.Method, id, time.Since(start), err)
		}
	})
}

type directMessage struct {
	ID     any    `json:"id"`
	Method string `json:"method"`
	Error  *struct {
		Code int64 `json:"code"`
	} `json:"error"`
}

func directMessages(data []byte) []directMessage {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if data[0] == '[' {
		var batch []directMessage
		if dec.Decode(&batch) == nil {
			return batch
		}
	} else {
		var msg directMessage
		if dec.Decode(&msg) == nil {
			return []directMessage{msg}
		}
	}
	return nil
}

type directResponse struct {
	http.ResponseWriter
	status   int
	sse      bool
	buf      []byte
	large    bool
	lineText bool
	outcomes map[jsonrpc.ID]directOutcome
}

type directOutcome struct {
	seen bool
	err  error
}

func (w *directResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *directResponse) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
		typ, _, _ := strings.Cut(w.Header().Get("Content-Type"), ";")
		w.sse = strings.EqualFold(strings.TrimSpace(typ), "text/event-stream")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *directResponse) FlushError() error {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *directResponse) Flush() { _ = w.FlushError() }

func (w *directResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	if w.status < 400 {
		w.observe(p[:n])
	}
	return n, err
}

func (w *directResponse) observe(p []byte) {
	if !w.sse {
		w.append(p)
		return
	}
	for len(p) > 0 {
		line, rest, ended := bytes.Cut(p, []byte{'\n'})
		w.append(line)
		if len(bytes.Trim(line, "\r")) > 0 {
			w.lineText = true
		}
		if !ended {
			return
		}
		if w.lineText {
			w.append([]byte{'\n'})
		} else {
			w.finishMessage() // blank line ends the SSE event
		}
		w.lineText = false
		p = rest
	}
}

func (w *directResponse) append(p []byte) {
	// Forward every byte. Retain at most this prefix of one JSON response or
	// SSE event for inspecting errors; a large event cannot hide later events.
	const limit = 64 << 10
	if room := limit - len(w.buf); len(p) > room {
		w.large = true
		p = p[:room]
	}
	w.buf = append(w.buf, p...)
}

func (w *directResponse) finishMessage() {
	data := w.buf
	if w.sse {
		var fields [][]byte
		for line := range bytes.Lines(data) {
			if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				fields = append(fields, bytes.TrimSpace(value))
			}
		}
		data = bytes.Join(fields, []byte{'\n'})
	}
	if w.large {
		id, outcome := directPrefix(data)
		if _, tracked := w.outcomes[id]; tracked && outcome.seen {
			w.outcomes[id] = outcome
		}
	} else {
		for _, res := range directMessages(data) {
			id, _ := jsonrpc.MakeID(res.ID)
			if _, tracked := w.outcomes[id]; !tracked || res.Method != "" {
				continue
			}
			outcome := directOutcome{seen: true}
			if res.Error != nil {
				outcome.err = fmt.Errorf("JSON-RPC error %d", res.Error.Code)
			}
			w.outcomes[id] = outcome
		}
	}
	w.large = false
	w.buf = w.buf[:0]
}

// directPrefix recognizes a reply whose payload outgrew the observation
// buffer. Keys are unordered, so the prefix may end before we learn its ID.
func directPrefix(data []byte) (id jsonrpc.ID, outcome directOutcome) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if tok, _ := d.Token(); tok != json.Delim('{') {
		return
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			break
		}
		switch key {
		case "id":
			var value any
			if d.Decode(&value) != nil {
				return
			}
			id, _ = jsonrpc.MakeID(value)
			continue
		case "error":
			if id.IsValid() {
				outcome = directOutcome{true, errors.New("JSON-RPC error")}
				// A conventional error starts with its code. The message
				// and data can be arbitrarily large.
				if tok, _ := d.Token(); tok == json.Delim('{') {
					key, _ := d.Token()
					var code int64
					if key == "code" && d.Decode(&code) == nil {
						outcome.err = fmt.Errorf("JSON-RPC error %d", code)
					}
				}
				return
			}
		case "result":
			if id.IsValid() {
				return id, directOutcome{seen: true}
			}
		}
		var skip json.RawMessage
		if d.Decode(&skip) != nil {
			break
		}
	}
	return
}
