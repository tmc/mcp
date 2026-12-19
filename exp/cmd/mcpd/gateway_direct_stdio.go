package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The direct route does not act as an MCP client. It moves JSON-RPC messages
// between HTTP and the command, leaving negotiation and method dispatch to the
// command. A legacy session owns a process; a sessionless POST owns its own.
type stdioRoute struct {
	ctx context.Context
	cfg gatewayServer

	mu       sync.Mutex
	sessions map[string]*stdioSession
	wg       sync.WaitGroup
}

type stdioSession struct {
	ctx       context.Context
	cancel    context.CancelFunc // abort the subprocess
	finish    context.CancelFunc // end forwarding and close stdin gracefully
	conn      mcp.Connection
	turn      chan struct{}
	mu        sync.Mutex
	active    *stdioStream
	listener  *stdioStream
	calls     map[jsonrpc.ID]bool
	callbacks map[jsonrpc.ID]bool
	timer     *time.Timer
	version   string // selected by the backend in its initialize result
}

type stdioStream struct {
	ctx      context.Context
	ids      map[jsonrpc.ID]bool // outstanding responses assigned to this POST
	messages chan jsonrpc.Message
}

func directStdio(ctx context.Context, cfg gatewayServer) (http.Handler, func()) {
	ctx, cancel := context.WithCancel(ctx)
	h := &stdioRoute{ctx: ctx, cfg: cfg, sessions: make(map[string]*stdioSession)}
	return h, func() {
		cancel()
		h.mu.Lock()
		// Prevent new registrations and finish any open already starting a command.
		h.sessions = nil
		h.mu.Unlock()
		h.wg.Wait()
	}
}

func (h *stdioRoute) open(id string) (*stdioSession, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(h.ctx)
	c, err := h.cfg.stdioTransport(ctx).Connect(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	readCtx, finish := context.WithCancel(ctx)
	s := &stdioSession{
		ctx: readCtx, finish: finish, cancel: cancel, conn: c,
		turn:  make(chan struct{}, 1),
		calls: make(map[jsonrpc.ID]bool), callbacks: make(map[jsonrpc.ID]bool),
	}
	s.turn <- struct{}{}
	if id != "" {
		h.sessions[id] = s
	}
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		s.read()
		// CommandTransport closes stdin, waits for the child to consume the
		// final message, and terminates it if it ignores EOF.
		c.Close()
		cancel()
		finish()
		s.mu.Lock()
		if s.timer != nil {
			s.timer.Stop()
		}
		s.mu.Unlock()
		if id != "" {
			h.mu.Lock()
			delete(h.sessions, id)
			h.mu.Unlock()
		}
	}()
	return s, nil
}

// The stdio wire does not identify the parent call of a server request. Keep
// one HTTP call running at a time per session so a callback always reaches
// the right POST, even on clients that never open a standalone GET stream.
// Notifications and callback replies bypass the queue.
func (s *stdioSession) read() {
	for {
		msg, err := s.conn.Read(s.ctx)
		if err != nil {
			return
		}
		s.mu.Lock()
		to := s.active
		switch m := msg.(type) {
		case *jsonrpc.Response:
			if to == nil || !to.ids[m.ID] {
				to = nil
			} else {
				// Subsequent notifications belong on the standalone stream.
				delete(to.ids, m.ID)
				if len(to.ids) == 0 {
					s.active = nil
				}
			}
		case *jsonrpc.Request:
			if to == nil {
				to = s.listener
			}
			if m.IsCall() && to != nil {
				s.callbacks[m.ID] = true
			}
		}
		s.mu.Unlock()
		if to != nil {
			select {
			case to.messages <- msg:
				continue
			case <-to.ctx.Done():
			case <-s.ctx.Done():
				return
			}
		}
		if r, ok := msg.(*jsonrpc.Request); ok && r.IsCall() {
			s.mu.Lock()
			delete(s.callbacks, r.ID)
			s.mu.Unlock()
			err := s.conn.Write(s.ctx, &jsonrpc.Response{ID: r.ID, Error: &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "client stream unavailable"}})
			if err != nil {
				return
			}
		}
	}
}

func (h *stdioRoute) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get("Mcp-Session-Id")
	pv := r.Header.Get("Mcp-Protocol-Version")
	modern := pv >= "2026-07-28"
	if len(r.Header.Values("Mcp-Session-Id")) > 1 || len(r.Header.Values("Mcp-Protocol-Version")) > 1 || modern && id != "" {
		http.Error(w, "invalid session or protocol header", http.StatusBadRequest)
		return
	}
	if pv != "" && !slices.Contains(mcp.SupportedProtocolVersions(), pv) {
		http.Error(w, "unsupported protocol version", http.StatusBadRequest)
		return
	}
	var s *stdioSession
	if id != "" {
		h.mu.Lock()
		s = h.sessions[id]
		h.mu.Unlock()
		if s == nil || s.ctx.Err() != nil {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
	}
	switch r.Method {
	case http.MethodGet, http.MethodDelete:
		if modern {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if s == nil {
			http.Error(w, "session required", http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodDelete {
			s.cancel()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !stdioAccepts(r.Header, "text/event-stream") {
			http.Error(w, "event stream required", http.StatusNotAcceptable)
			return
		}
		s.serveStream(w, r, nil)
	case http.MethodPost:
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if media != "application/json" {
			http.Error(w, "JSON content type required", http.StatusUnsupportedMediaType)
			return
		}
		if !stdioAccepts(r.Header, "application/json") || !stdioAccepts(r.Header, "text/event-stream") {
			http.Error(w, "JSON and event stream required", http.StatusNotAcceptable)
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcp.DefaultMaxRequestBodyBytes))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "read request failed", http.StatusBadRequest)
			}
			return
		}
		post := parseStdioPost(w, r, data)
		if post == nil {
			return
		}
		if post.batch {
			if s == nil || pv >= "2025-06-18" || !s.supportsBatches() {
				http.Error(w, "batch requires a legacy session", http.StatusBadRequest)
				return
			}
		}
		if s == nil {
			if !modern && !post.initial {
				http.Error(w, "session required", http.StatusBadRequest)
				return
			}
			if !modern {
				id = rand.Text()
			}
			s, openErr := h.open(id)
			if openErr != nil {
				http.Error(w, "stdio backend unavailable", http.StatusBadGateway)
				return
			}
			if modern {
				defer s.finish()
			} else {
				w.Header().Set("Mcp-Session-Id", id)
			}
			s.post(w, r, post)
			return
		}
		if post.initial {
			http.Error(w, "session already initialized", http.StatusBadRequest)
			return
		}
		s.post(w, r, post)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// A batch is unordered. Dispatch callback replies and notifications before
// queuing calls, since an earlier POST may be waiting for one of those replies.
type stdioPost struct {
	calls   []*jsonrpc.Request
	ids     map[jsonrpc.ID]bool
	replies map[jsonrpc.ID]bool
	oneWay  []jsonrpc.Message
	initial bool
	batch   bool
}

func parseStdioPost(w http.ResponseWriter, r *http.Request, data []byte) *stdioPost {
	data = bytes.TrimSpace(data)
	p := &stdioPost{batch: len(data) > 0 && data[0] == '[', ids: make(map[jsonrpc.ID]bool), replies: make(map[jsonrpc.ID]bool)}
	frames := []json.RawMessage{data}
	if p.batch {
		if err := json.Unmarshal(data, &frames); err != nil || len(frames) == 0 {
			http.Error(w, "invalid JSON-RPC batch", 400)
			return nil
		}
	}
	pv := r.Header.Get("Mcp-Protocol-Version")
	for _, frame := range frames {
		msg, err := jsonrpc.DecodeMessage(frame)
		if err != nil {
			http.Error(w, "invalid JSON-RPC message", 400)
			return nil
		}
		switch m := msg.(type) {
		case *jsonrpc.Request:
			if !stdioHeaders(r.Header, pv, m) {
				stdioJSONError(w, m.ID, mcp.CodeHeaderMismatch, "MCP headers do not match request")
				return nil
			}
			if m.IsCall() {
				if p.ids[m.ID] {
					stdioJSONError(w, m.ID, jsonrpc.CodeInvalidRequest, "duplicate pending call ID")
					return nil
				}
				p.ids[m.ID] = true
				p.calls = append(p.calls, m)
				p.initial = p.initial || m.Method == "initialize"
				continue
			}
		case *jsonrpc.Response:
			if p.replies[m.ID] {
				http.Error(w, "duplicate response ID", 400)
				return nil
			}
			p.replies[m.ID] = true
		}
		p.oneWay = append(p.oneWay, msg)
	}
	return p
}

func (s *stdioSession) supportsBatches() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version != "" && s.version < "2025-06-18"
}

func (s *stdioSession) post(w http.ResponseWriter, r *http.Request, p *stdioPost) {
	// Validate the entire group before writing anything to the subprocess.
	s.mu.Lock()
	for id := range p.ids {
		if s.calls[id] {
			s.mu.Unlock()
			stdioJSONError(w, id, jsonrpc.CodeInvalidRequest, "duplicate pending call ID")
			return
		}
	}
	for id := range p.replies {
		if !s.callbacks[id] {
			s.mu.Unlock()
			http.Error(w, "unknown response ID", 400)
			return
		}
	}
	for id := range p.replies {
		delete(s.callbacks, id)
	}
	maps.Copy(s.calls, p.ids)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		for id := range p.ids {
			delete(s.calls, id)
		}
		s.mu.Unlock()
	}()
	for _, msg := range p.oneWay {
		if err := s.conn.Write(r.Context(), msg); err != nil {
			s.cancel()
			http.Error(w, "stdio write failed", http.StatusBadGateway)
			return
		}
	}
	if len(p.calls) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	s.serveStream(w, r, p)
}

func stdioAccepts(h http.Header, want string) bool {
	family, _, _ := strings.Cut(want, "/")
	for _, line := range h.Values("Accept") {
		for media := range strings.SplitSeq(line, ",") {
			t, params, _ := mime.ParseMediaType(strings.TrimSpace(media))
			if params["q"] != "0" && (t == want || t == "*/*" || t == family+"/*") {
				return true
			}
		}
	}
	return false
}

func stdioHeaders(h http.Header, pv string, r *jsonrpc.Request) bool {
	var p struct {
		Name string
		URI  string
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	// Custom methods may use positional params. Only read the standard fields
	// needed to validate the transport envelope.
	_ = json.Unmarshal(r.Params, &p)
	var version string
	_ = json.Unmarshal(p.Meta[mcp.MetaKeyProtocolVersion], &version)
	if version != "" && version != pv {
		return false
	}
	if pv < "2026-07-28" {
		return true
	}
	if !r.IsCall() && h.Get("Mcp-Method") == "" {
		return true
	}
	if len(h.Values("Mcp-Method")) != 1 || h.Get("Mcp-Method") != r.Method || r.IsCall() && version != pv {
		return false
	}
	var name string
	switch r.Method {
	case "tools/call", "prompts/get":
		name = p.Name
	case "resources/read":
		name = p.URI
	default:
		return true
	}
	if len(h.Values("Mcp-Name")) != 1 {
		return false
	}
	v := h.Get("Mcp-Name")
	if rest, ok := strings.CutPrefix(v, "=?base64?"); ok {
		if encoded, wrapped := strings.CutSuffix(rest, "?="); wrapped {
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				return false
			}
			v = string(decoded)
		}
	}
	return v == name
}

func stdioJSONError(w http.ResponseWriter, id jsonrpc.ID, code int64, text string) {
	b, _ := jsonrpc.EncodeMessage(&jsonrpc.Response{ID: id, Error: &jsonrpc.Error{Code: code, Message: text}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	w.Write(b)
}

func (s *stdioSession) serveStream(w http.ResponseWriter, r *http.Request, p *stdioPost) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out := &stdioStream{ctx: ctx, messages: make(chan jsonrpc.Message)}
	var remaining int
	if p != nil {
		out.ids = maps.Clone(p.ids)
		remaining = len(out.ids)
		select {
		case <-s.turn:
		case <-ctx.Done():
			return
		case <-s.ctx.Done():
			http.Error(w, "session ended", http.StatusNotFound)
			return
		}
		defer func() { s.turn <- struct{}{} }()
		stop := context.AfterFunc(ctx, s.cancel)
		defer stop()
	}
	s.mu.Lock()
	if p == nil && s.listener != nil {
		s.mu.Unlock()
		http.Error(w, "event stream already open", http.StatusConflict)
		return
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	if p != nil {
		s.active = out
	} else {
		s.listener = out
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if p != nil {
			s.active = nil
		} else {
			s.listener = nil
		}
		if s.active == nil && s.listener == nil && s.ctx.Err() == nil {
			if s.timer == nil {
				s.timer = time.AfterFunc(30*time.Minute, s.cancel)
			} else {
				s.timer.Reset(30 * time.Minute)
			}
		}
		s.mu.Unlock()
	}()
	streaming := false
	startSSE := func() error {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		streaming = true
		return http.NewResponseController(w).Flush()
	}
	if p == nil || p.batch {
		if startSSE() != nil {
			return
		}
	}
	if p != nil {
		// Read replies while feeding a batch; either stdio pipe may fill.
		go func() {
			for _, call := range p.calls {
				if err := s.conn.Write(ctx, call); err != nil {
					s.cancel()
					return
				}
			}
		}()
	}
	for {
		select {
		case <-ctx.Done():
			// The command may still be waiting for this caller.
			if p != nil {
				s.cancel()
			}
			return
		case <-s.ctx.Done():
			if !streaming {
				http.Error(w, "stdio session ended", http.StatusBadGateway)
			}
			return
		case msg := <-out.messages:
			data, err := jsonrpc.EncodeMessage(msg)
			if err != nil {
				s.cancel()
				return
			}
			resp, final := msg.(*jsonrpc.Response)
			if final {
				remaining--
				if p != nil && p.initial {
					if resp.Error != nil {
						w.Header().Del("Mcp-Session-Id")
						defer s.cancel()
					} else {
						var init struct{ ProtocolVersion string }
						_ = json.Unmarshal(resp.Result, &init)
						s.mu.Lock()
						s.version = init.ProtocolVersion
						s.mu.Unlock()
					}
				}
			}
			if final && !streaming {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(stdioResponseStatus(r.Header.Get("Mcp-Protocol-Version"), resp))
				w.Write(data)
				return
			}
			if !streaming && startSSE() != nil {
				s.cancel()
				return
			}
			if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", data); err != nil || http.NewResponseController(w).Flush() != nil {
				if p != nil {
					s.cancel()
				}
				return
			}
			if final && remaining == 0 {
				return
			}
		}
	}
}

func stdioResponseStatus(version string, r *jsonrpc.Response) int {
	var rpcErr *jsonrpc.Error
	if errors.As(r.Error, &rpcErr) {
		if rpcErr.Code == mcp.CodeUnsupportedProtocolVersion {
			return http.StatusBadRequest
		}
		if version >= "2026-07-28" {
			switch rpcErr.Code {
			case jsonrpc.CodeMethodNotFound:
				return http.StatusNotFound
			case jsonrpc.CodeInvalidParams, mcp.CodeMissingRequiredClientCapabilities:
				return http.StatusBadRequest
			}
		}
	}
	return http.StatusOK
}
