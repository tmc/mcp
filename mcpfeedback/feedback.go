package mcpfeedback

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A Record is one feedback submission. Timestamp is the server's UTC time.
// ClientName and ClientVersion are empty when the SDK has no client identity.
// ProtocolVersion is the version used for the call.
type Record struct {
	Timestamp       time.Time `json:"timestamp"`
	Body            string    `json:"body"`
	Source          string    `json:"source"`
	Type            string    `json:"type"`
	Tool            string    `json:"tool,omitempty"`
	ClientName      string    `json:"clientName"`
	ClientVersion   string    `json:"clientVersion"`
	ProtocolVersion string    `json:"protocolVersion"`
}

// A Sink stores feedback records. Store may be called concurrently.
type Sink interface {
	Store(context.Context, Record) error
}

const maxBody = 4096

// AddTool registers send_feedback on server. Call it with a non-nil sink
// before accepting connections so it can observe protocol negotiation.
func AddTool(server *mcp.Server, sink Sink) {
	var versions legacyVersions
	server.AddReceivingMiddleware(versions.observe)
	server.AddTool(&mcp.Tool{
		Name:        "send_feedback",
		Description: "Report a bug or suggest an improvement for this server only.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"body":{"type":"string","description":"Describe the issue in at most 4096 UTF-8 bytes. Omit personally identifiable information (PII) and secrets.","minLength":1,"maxLength":4096},
				"source":{"type":"string","enum":["model","user"],"description":"Who originated the feedback."},
				"type":{"type":"string","enum":["bug","improvement"]},
				"tool":{"type":"string","description":"Name of the tool the feedback concerns, if any."}
			},
			"required":["body","source","type"],
			"additionalProperties":false
		}`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var result mcp.CallToolResult
		r, err := parseFeedback(req.Params.Arguments)
		if err != nil {
			result.SetError(err)
			return &result, nil
		}
		r.Timestamp = time.Now().UTC()
		info, version := versions.client(req)
		r.ProtocolVersion = version
		if info != nil {
			r.ClientName = info.Name
			r.ClientVersion = info.Version
		}
		if err := sink.Store(ctx, r); err != nil {
			result.SetError(errors.New("could not store feedback"))
			return &result, nil
		}
		result.Content = []mcp.Content{&mcp.TextContent{Text: "Feedback recorded."}}
		return &result, nil
	})
}

// Validate without quoting supplied values in an error back to the client.
func parseFeedback(raw json.RawMessage) (Record, error) {
	var r Record
	var args map[string]*string
	if err := json.Unmarshal(raw, &args); err != nil {
		return r, errors.New("feedback arguments must be an object of strings")
	}
	for key, value := range args {
		if value == nil {
			return r, errors.New("feedback arguments must be strings")
		}
		switch key {
		case "body":
			r.Body = *value
		case "source":
			r.Source = *value
		case "type":
			r.Type = *value
		case "tool":
			r.Tool = *value
		default:
			return r, errors.New("unknown feedback argument")
		}
	}
	if len(r.Body) > maxBody {
		return r, errors.New("body exceeds 4096 bytes")
	}
	r.Body = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return -1
		}
		return c
	}, r.Body)
	if strings.TrimSpace(r.Body) == "" {
		return r, errors.New("body must contain text")
	}
	if r.Source != "model" && r.Source != "user" {
		return r, errors.New("source must be model or user")
	}
	if r.Type != "bug" && r.Type != "improvement" {
		return r, errors.New("type must be bug or improvement")
	}
	return r, nil
}

// In go-sdk v1.9.0, ProtocolVersion falls back to the version the client
// offered in initialize. Remember the reply when the server chose another.
type legacyVersions struct {
	downgrades sync.Map // *mcp.ServerSession -> negotiated version
}

func (v *legacyVersions) observe(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		if method == "initialize" && err == nil {
			init, ok := result.(*mcp.InitializeResult)
			session := req.GetSession().(*mcp.ServerSession)
			offered := session.InitializeParams()
			if ok && init != nil && offered != nil && init.ProtocolVersion != offered.ProtocolVersion {
				v.downgrades.Store(session, init.ProtocolVersion)
				go func() {
					session.Wait()
					v.downgrades.Delete(session)
				}()
			}
		}
		return result, err
	}
}

func (v *legacyVersions) client(req *mcp.CallToolRequest) (*mcp.Implementation, string) {
	// From 2026-07-28 on, each request carries its own client information.
	if version, _ := req.Params.Meta[mcp.MetaKeyProtocolVersion].(string); version >= "2026-07-28" {
		return req.ClientInfo(), version
	}
	if p := req.Session.InitializeParams(); p != nil {
		if version, ok := v.downgrades.Load(req.Session); ok {
			return p.ClientInfo, version.(string)
		}
		return p.ClientInfo, p.ProtocolVersion
	}
	return nil, ""
}
