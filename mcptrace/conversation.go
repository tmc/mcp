package mcptrace

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Event describes one observed message or an unresolved request at end of input.
// It describes JSON-RPC exchanges, not MCP protocol lifecycle validity.
type Event struct {
	Kind          string          `json:"kind"`
	Session       string          `json:"session,omitempty"`
	Direction     string          `json:"direction,omitempty"`
	ID            json.RawMessage `json:"id,omitempty"`
	Method        string          `json:"method,omitempty"`
	Record        int             `json:"record"`
	RequestRecord int             `json:"requestRecord,omitempty"`
	// InputRequired reports that a response is an input_required result: the
	// call is not finished, and the requester is expected to retry it.
	InputRequired bool `json:"inputRequired,omitempty"`
	// Continues is set on a request that retries a call after an
	// input_required result, and on the response to it. It is the record
	// number of the request that began the call.
	Continues  int            `json:"continues,omitempty"`
	Duration   *time.Duration `json:"duration,omitempty"`
	Diagnostic string         `json:"diagnostic,omitempty"`
}

type callKey struct{ session, direction, id string }
type observedCall struct {
	event     Event
	time      time.Time
	ambiguous bool
}

// An inputRequired is a call suspended by an input_required result, waiting
// for the requester to retry it.
type inputRequired struct {
	request Event  // the request that the result answered
	first   int    // record of the request that began the call
	state   string // requestState of the result, if any
	inputs  string // sorted keys of the result's inputRequests
}

// Conversation reads messages incrementally and pairs responses with requests.
// Construct it with NewConversation. It retains outstanding requests in memory.
// Session metadata of the form session=NAME overrides the default session.
// Without session metadata, input must contain exactly one session; the analyzer
// cannot discover session boundaries from request IDs or initialization messages.
// String IDs compare by decoded value; numeric IDs compare by their JSON
// spelling, without conversion to floating point.
// Only send/recv (and matching send-SUFFIX/recv-SUFFIX) directions are paired.
//
// Protocol versions from 2026-07-28 let a server answer tools/call,
// prompts/get, or resources/read with an input_required result, after which
// the client retries the request under a new ID with the requested input.
// Conversation links the rounds of such a call through [Event.Continues]. A
// retry is matched to the latest suspended call of the same method whose
// requestState it echoes or, if the result had none, whose input requests it
// answers.
//
// When a record carries HTTP headers (see [Record.Header]), a request whose
// Mcp-Method or Mcp-Name header disagrees with its body gets a diagnostic.
// Missing headers are not reported: only protocol versions from 2026-07-28
// require them, and only over HTTP.
type Conversation struct {
	reader  *Reader
	session string
	record  int
	pending map[callKey]observedCall
	waiting []inputRequired
	tail    []Event
	done    bool
}

// NewConversation analyzes records from r within the explicitly supplied session
// scope. An empty session names a single anonymous session, not all sessions.
func NewConversation(r io.Reader, session string) *Conversation {
	return &Conversation{reader: NewReader(r), session: session, pending: make(map[callKey]observedCall)}
}

// Next returns the next observation, or io.EOF after reporting outstanding calls.
// Invalid trace input returns an error; callers must then treat input as truncated.
// Invalid JSON-RPC messages produce diagnostic events and do not alter pairing.
func (c *Conversation) Next() (Event, error) {
	if len(c.tail) > 0 {
		e := c.tail[0]
		c.tail = c.tail[1:]
		return e, nil
	}
	if c.done {
		return Event{}, io.EOF
	}
	r, err := c.reader.Read()
	if err != nil {
		c.done = true
		if err != io.EOF {
			return Event{}, err
		}
		for _, p := range c.pending {
			e := p.event
			e.Kind = "outstanding"
			e.Diagnostic = "no response observed before end of input"
			if p.ambiguous {
				e.Diagnostic = "duplicate outstanding request ID; pairing is ambiguous"
			}
			c.tail = append(c.tail, e)
		}
		for _, w := range c.waiting {
			e := w.request
			e.Kind = "outstanding"
			e.Diagnostic = "input required; no retry observed before end of input"
			c.tail = append(c.tail, e)
		}
		sort.Slice(c.tail, func(i, j int) bool { return c.tail[i].Record < c.tail[j].Record })
		if len(c.tail) > 0 {
			e := c.tail[0]
			c.tail = c.tail[1:]
			return e, nil
		}
		return Event{}, io.EOF
	}
	c.record++
	e := Event{Session: c.session, Direction: r.Direction, Record: c.record}
	sessionSeen := false
	sessionConflict := false
	for _, metadata := range r.Metadata {
		if strings.HasPrefix(metadata, "session=") {
			session := strings.TrimPrefix(metadata, "session=")
			if session == "" || (sessionSeen && session != e.Session) {
				sessionConflict = true
			}
			e.Session = session
			sessionSeen = true
		}
	}
	var m map[string]json.RawMessage
	diagnostic := func(s string) (Event, error) { e.Kind = "diagnostic"; e.Diagnostic = s; return e, nil }
	if sessionConflict {
		return diagnostic("empty or conflicting session metadata; pairing skipped")
	}
	if err := json.Unmarshal(r.Message, &m); err != nil || m == nil {
		return diagnostic("expected a JSON-RPC object; batches are not analyzed")
	}
	var version string
	if json.Unmarshal(m["jsonrpc"], &version) != nil || version != "2.0" {
		return diagnostic("expected jsonrpc version 2.0")
	}
	id, hasID := m["id"]
	identity := ""
	if hasID {
		var valid bool
		identity, valid = idIdentity(id)
		if !valid {
			return diagnostic("request ID must be a string or number")
		}
		e.ID = append(json.RawMessage(nil), id...)
	}
	if params, exists := m["params"]; exists {
		params = bytes.TrimSpace(params)
		if len(params) == 0 || (params[0] != '{' && params[0] != '[') {
			return diagnostic("params must be an object or array")
		}
	}
	opposite, ok := oppositeDirection(r.Direction)
	if !ok {
		return diagnostic("direction has no known opposite")
	}
	_, hasResult := m["result"]
	_, hasError := m["error"]
	method, hasMethod := m["method"]
	if hasMethod {
		if json.Unmarshal(method, &e.Method) != nil || e.Method == "" || hasResult || hasError {
			return diagnostic("invalid request or notification shape")
		}
		// Set first, so that a pairing diagnostic below takes precedence.
		e.Diagnostic = headerDiagnostic(r.Header(), e.Method, m["params"])
		if hasID {
			e.Kind = "request"
			if diagnostic := c.continueCall(&e, m["params"]); diagnostic != "" {
				e.Diagnostic = diagnostic
			}
			k := callKey{e.Session, r.Direction, identity}
			if p, exists := c.pending[k]; exists {
				p.ambiguous = true
				c.pending[k] = p
				e.Diagnostic = "duplicate outstanding request ID; pairing is ambiguous"
			} else {
				c.pending[k] = observedCall{event: e, time: r.Time}
			}
		} else {
			e.Kind = "notification"
			if e.Method == "notifications/cancelled" {
				var params struct {
					RequestID json.RawMessage `json:"requestId"`
				}
				if json.Unmarshal(m["params"], &params) != nil || len(params.RequestID) == 0 {
					return diagnostic("cancellation has no requestId")
				}
				target, valid := idIdentity(params.RequestID)
				if !valid {
					return diagnostic("cancellation requestId must be a string or number")
				}
				e.Kind = "cancellation"
				e.ID = params.RequestID
				if p, exists := c.pending[callKey{e.Session, r.Direction, target}]; exists && !p.ambiguous {
					e.RequestRecord = p.event.Record
				} else {
					e.Diagnostic = "cancellation target is absent or ambiguous"
				}
			}
		}
		return e, nil
	}
	if !hasID || hasResult == hasError {
		return diagnostic("invalid response shape")
	}
	if hasError {
		var responseError struct {
			Code    *int    `json:"code"`
			Message *string `json:"message"`
		}
		if json.Unmarshal(m["error"], &responseError) != nil || responseError.Code == nil || responseError.Message == nil {
			return diagnostic("invalid response error")
		}
	}
	e.Kind = "response"
	k := callKey{e.Session, opposite, identity}
	p, exists := c.pending[k]
	if !exists {
		e.Diagnostic = "no matching request observed"
		return e, nil
	}
	if p.ambiguous {
		e.Diagnostic = "duplicate outstanding request ID; pairing is ambiguous"
		return e, nil
	}
	delete(c.pending, k)
	e.Method = p.event.Method
	e.RequestRecord = p.event.Record
	e.Continues = p.event.Continues
	if hasResult {
		var result struct {
			ResultType    string                     `json:"resultType"`
			InputRequests map[string]json.RawMessage `json:"inputRequests"`
			RequestState  string                     `json:"requestState"`
		}
		if json.Unmarshal(m["result"], &result) == nil && result.ResultType == "input_required" {
			e.InputRequired = true
			first := p.event.Continues
			if first == 0 {
				first = p.event.Record
			}
			c.waiting = append(c.waiting, inputRequired{
				request: p.event,
				first:   first,
				state:   result.RequestState,
				inputs:  sortedKeys(result.InputRequests),
			})
		}
	}
	if !p.time.IsZero() && !r.Time.IsZero() {
		d := r.Time.Sub(p.time)
		if d < 0 {
			e.Diagnostic = "response timestamp precedes request"
		} else {
			e.Duration = &d
		}
	}
	return e, nil
}

// continueCall links the request e to the suspended call it retries, if its
// params carry inputResponses or requestState. It returns a diagnostic if
// they do but no suspended call matches.
func (c *Conversation) continueCall(e *Event, raw json.RawMessage) string {
	var params struct {
		InputResponses map[string]json.RawMessage `json:"inputResponses"`
		RequestState   string                     `json:"requestState"`
	}
	if json.Unmarshal(raw, &params) != nil || (params.InputResponses == nil && params.RequestState == "") {
		return ""
	}
	inputs := sortedKeys(params.InputResponses)
	for i := len(c.waiting) - 1; i >= 0; i-- {
		w := c.waiting[i]
		if w.request.Session != e.Session || w.request.Direction != e.Direction || w.request.Method != e.Method {
			continue
		}
		// A requestState identifies the call by itself. Without one, the
		// retry must answer exactly the inputs that were requested.
		if w.state != params.RequestState || (w.state == "" && w.inputs != inputs) {
			continue
		}
		c.waiting = append(c.waiting[:i], c.waiting[i+1:]...)
		e.Continues = w.first
		return ""
	}
	return "retry matches no input_required result"
}

func sortedKeys(m map[string]json.RawMessage) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	data, _ := json.Marshal(keys)
	return string(data)
}

// headerDiagnostic reports a disagreement between the Mcp-Method and Mcp-Name
// headers recorded with a request or notification and its body, or "" if the
// headers that are present agree.
func headerDiagnostic(h http.Header, method string, params json.RawMessage) string {
	if values, ok := h["Mcp-Method"]; ok {
		if len(values) != 1 {
			return "Mcp-Method header is repeated"
		}
		if values[0] != method {
			return fmt.Sprintf("Mcp-Method header %q does not match method %q", values[0], method)
		}
	}
	values, ok := h["Mcp-Name"]
	if !ok {
		return ""
	}
	var body struct {
		Name string `json:"name"`
		URI  string `json:"uri"`
	}
	_ = json.Unmarshal(params, &body)
	var want string
	switch method {
	case "tools/call", "prompts/get":
		want = body.Name
	case "resources/read":
		want = body.URI
	default:
		return ""
	}
	if len(values) != 1 {
		return "Mcp-Name header is repeated"
	}
	name := values[0]
	// A name that is not safe in a header is sent as =?base64?...?=.
	if encoded, ok := strings.CutPrefix(name, "=?base64?"); ok {
		if encoded, ok := strings.CutSuffix(encoded, "?="); ok {
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				return "Mcp-Name header has invalid Base64 encoding"
			}
			name = string(decoded)
		}
	}
	if name != want {
		return fmt.Sprintf("Mcp-Name header %q does not match %q in params", name, want)
	}
	return ""
}

func oppositeDirection(direction string) (string, bool) {
	for _, pair := range [][2]string{{"send", "recv"}, {"recv", "send"}} {
		if direction == pair[0] {
			return pair[1], true
		}
		if strings.HasPrefix(direction, pair[0]+"-") {
			return pair[1] + strings.TrimPrefix(direction, pair[0]), true
		}
	}
	return "", false
}

// String formats an event as one human-readable line.
func (e Event) String() string {
	s := fmt.Sprintf("%d %s %s", e.Record, e.Direction, e.Kind)
	if e.Session != "" {
		s += " session=" + e.Session
	}
	if len(e.ID) > 0 {
		s += " id=" + string(e.ID)
	}
	if e.Method != "" {
		s += " " + e.Method
	}
	if e.RequestRecord > 0 {
		s += fmt.Sprintf(" request=%d", e.RequestRecord)
	}
	if e.Continues > 0 {
		s += fmt.Sprintf(" continues=%d", e.Continues)
	}
	if e.InputRequired {
		s += " input-required"
	}
	if e.Duration != nil {
		s += " duration=" + e.Duration.String()
	}
	if e.Diagnostic != "" {
		s += " (" + e.Diagnostic + ")"
	}
	return s
}

func idIdentity(raw json.RawMessage) (string, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return "", false
	}
	switch v := value.(type) {
	case string:
		return "s:" + v, true
	case json.Number:
		return "n:" + v.String(), true
	}
	return "", false
}
