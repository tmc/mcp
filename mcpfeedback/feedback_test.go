package mcpfeedback

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tmc/mcp/mcptest"
)

func feedbackServer(t *testing.T, sink Sink, version string) *mcptest.Fixture {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "catalog", Version: "1"}, &mcp.ServerOptions{
		SupportedProtocolVersions: []string{version},
	})
	AddTool(server, sink)
	client := mcp.NewClient(&mcp.Implementation{Name: "editor", Version: "2.3"}, nil)
	return mcptest.Connect(t, server, client)
}

func TestSendFeedback(t *testing.T) {
	for _, tt := range []struct {
		name, offered, negotiated string
	}{
		{"discover", "2026-07-28", "2026-07-28"},
		{"initialize", "2025-11-25", "2025-11-25"},
		{"downgrade", "2025-11-25", "2025-03-26"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var sink MemorySink
			f := feedbackServer(t, &sink, tt.negotiated)
			if got := f.Server.InitializeParams().ProtocolVersion; got != tt.offered {
				t.Fatalf("client offered %q, want %q", got, tt.offered)
			}
			if got := f.Client.InitializeResult().ProtocolVersion; got != tt.negotiated {
				t.Fatalf("server negotiated %q, want %q", got, tt.negotiated)
			}
			start := time.Now()
			result, err := f.Client.CallTool(t.Context(), &mcp.CallToolParams{
				Name: "send_feedback",
				Arguments: map[string]any{
					"source": "model", "type": "bug", "tool": "search", "body": "Missing\x00 $HOME",
				},
			})
			if err != nil || result.IsError {
				t.Fatalf("call = %+v, %v", result, err)
			}
			records := sink.Records()
			if len(records) != 1 {
				t.Fatalf("stored %d records, want one", len(records))
			}
			r := records[0]
			if r.ClientName != "editor" || r.ClientVersion != "2.3" {
				t.Errorf("client = %q %q, want editor 2.3", r.ClientName, r.ClientVersion)
			}
			if r.ProtocolVersion != tt.negotiated {
				t.Errorf("protocol version = %q, want %q", r.ProtocolVersion, tt.negotiated)
			}
			if r.Body != "Missing $HOME" || r.Source != "model" || r.Type != "bug" || r.Tool != "search" {
				t.Errorf("feedback = %+v", r)
			}
			if r.Timestamp.Before(start) || r.Timestamp.After(time.Now()) || r.Timestamp.Location() != time.UTC {
				t.Errorf("timestamp = %v, want UTC time of call", r.Timestamp)
			}
		})
	}
}

func TestInputSchema(t *testing.T) {
	f := feedbackServer(t, new(MemorySink), "2026-07-28")
	list, err := f.Client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 1 {
		t.Fatalf("listed %d tools, want one", len(list.Tools))
	}
	tool := list.Tools[0]
	if tool.Name != "send_feedback" || !strings.Contains(tool.Description, "this server only") {
		t.Fatalf("tool = %q: %q", tool.Name, tool.Description)
	}
	var schema struct {
		Required   []string
		Properties map[string]struct {
			Type, Description string
			Enum              []string
		}
	}
	raw, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema.Properties) != 4 || !slices.Equal(schema.Required, []string{"body", "source", "type"}) {
		t.Fatalf("unexpected schema: %s", raw)
	}
	for _, tt := range []struct {
		name string
		enum []string
	}{
		{"body", nil}, {"source", []string{"model", "user"}},
		{"type", []string{"bug", "improvement"}}, {"tool", nil},
	} {
		property := schema.Properties[tt.name]
		if property.Type != "string" || !slices.Equal(property.Enum, tt.enum) {
			t.Errorf("schema for %q = %+v", tt.name, property)
		}
	}
	if !strings.Contains(schema.Properties["body"].Description, "PII") {
		t.Error("body description lacks PII warning")
	}
}

func TestValidation(t *testing.T) {
	var sink MemorySink
	f := feedbackServer(t, &sink, "2026-07-28")
	for _, tt := range []struct {
		name, args string
		ok         bool
	}{
		{"model bug", `{"body":"text","source":"model","type":"bug"}`, true},
		{"user improvement", `{"body":"text","source":"user","type":"improvement","tool":"search"}`, true},
		{"missing body", `{"source":"user","type":"bug"}`, false},
		{"missing source", `{"body":"text","type":"bug"}`, false},
		{"missing type", `{"body":"text","source":"model"}`, false},
		{"wrong source", `{"body":"text","source":"agent","type":"bug"}`, false},
		{"wrong type", `{"body":"text","source":"model","type":"request"}`, false},
		{"wrong field", `{"body":"text","source":"model","type":"bug","other":"text"}`, false},
		{"wrong body type", `{"body":["private input"],"source":"model","type":"bug"}`, false},
		{"null tool", `{"body":"text","source":"model","type":"bug","tool":null}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			start := len(sink.Records())
			result, err := f.Client.CallTool(t.Context(), &mcp.CallToolParams{Name: "send_feedback", Arguments: json.RawMessage(tt.args)})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsError == tt.ok {
				t.Fatalf("isError = %t, want %t", result.IsError, !tt.ok)
			}
			if n := len(sink.Records()) - start; tt.ok && n != 1 || !tt.ok && n != 0 {
				t.Fatalf("stored %d records, valid = %t", n, tt.ok)
			}
			if result.IsError && strings.Contains(result.Content[0].(*mcp.TextContent).Text, "private input") {
				t.Error("tool echoed invalid body")
			}
		})
	}
}

func TestBody(t *testing.T) {
	limit := strings.Repeat("é", maxBody/2)
	for _, tt := range []struct {
		name, input, want string // empty want means reject
	}{
		{"at byte limit", limit, limit},
		{"over byte limit", limit + "a", ""},
		{"over before stripping", limit + "\n", ""},
		{"controls", "a\n\t\u0080b\x7f\x00c", "abc"},
		{"unicode", "Résumé ✨", "Résumé ✨"},
		{"literal text", "%v ${name} $(cmd)", "%v ${name} $(cmd)"},
		{"empty", "", ""},
		{"only whitespace", "\u2002 \t", ""},
		{"only controls", "\x00\u0080", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, err := json.Marshal(map[string]string{"body": tt.input, "type": "bug", "source": "model"})
			if err != nil {
				t.Fatal(err)
			}
			r, err := parseFeedback(b)
			if tt.want == "" {
				if err == nil {
					t.Fatal("accepted invalid body")
				}
			} else if err != nil || r.Body != tt.want {
				t.Fatalf("body = %q, error = %v; want %q", r.Body, err, tt.want)
			}
		})
	}
}

type failedSink struct{}

func (failedSink) Store(context.Context, Record) error { return errors.New("private sink detail") }

func TestStoreError(t *testing.T) {
	f := feedbackServer(t, failedSink{}, "2026-07-28")
	result, err := f.Client.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "send_feedback", Arguments: map[string]string{"body": "text", "type": "bug", "source": "user"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || strings.Contains(result.Content[0].(*mcp.TextContent).Text, "private sink detail") {
		t.Errorf("got %+v, want tool error without sink details", result)
	}
}
