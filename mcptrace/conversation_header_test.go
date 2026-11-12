package mcptrace_test

import (
	"io"
	"strings"
	"testing"

	"github.com/tmc/mcp/mcptrace"
)

func TestConversationHeaderDiagnostics(t *testing.T) {
	const (
		call = `mcp-send {"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"two words"}} # 1 `
		read = `mcp-send {"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"file:///a"}} # 1 `
		list = `mcp-send {"jsonrpc":"2.0","id":1,"method":"tools/list"} # 1 `
		note = `mcp-send {"jsonrpc":"2.0","method":"notifications/initialized"} # 1 `
	)
	for _, tt := range []struct {
		name, record string
		want         string // substring of the diagnostic, or "" for none
	}{
		{"no headers", call, ""},
		{"matching", call + "mcp-method=tools/call mcp-name=two%20words mcp-protocol-version=2026-07-28", ""},
		{"base64 name", call + "mcp-name==?base64?dHdvIHdvcmRz?=", ""},
		{"resource uri", read + "mcp-method=resources/read mcp-name=file:///a", ""},
		{"name ignored for other methods", list + "mcp-method=tools/list mcp-name=x", ""},
		{"notification", note + "mcp-method=notifications/initialized", ""},
		{"wrong method", call + "mcp-method=tools/list", `Mcp-Method header "tools/list" does not match method "tools/call"`},
		{"wrong notification method", note + "mcp-method=ping", "Mcp-Method header"},
		{"repeated method", call + "mcp-method=tools/call mcp-method=tools/call", "Mcp-Method header is repeated"},
		{"wrong name", call + "mcp-method=tools/call mcp-name=other", `Mcp-Name header "other" does not match "two words"`},
		{"wrong uri", read + "mcp-name=file:///b", "Mcp-Name header"},
		{"bad base64", call + "mcp-name==?base64?!!!?=", "invalid Base64"},
		{"empty name", call + "mcp-name=", `Mcp-Name header "" does not match`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := mcptrace.NewConversation(strings.NewReader(tt.record+"\n"), "")
			e, err := c.Next()
			if err != nil {
				t.Fatal(err)
			}
			if e.Kind != "request" && e.Kind != "notification" {
				t.Errorf("kind = %q", e.Kind)
			}
			if tt.want == "" && e.Diagnostic != "" {
				t.Errorf("unexpected diagnostic %q", e.Diagnostic)
			}
			if tt.want != "" && !strings.Contains(e.Diagnostic, tt.want) {
				t.Errorf("diagnostic = %q, want substring %q", e.Diagnostic, tt.want)
			}
			// The request stays outstanding whether or not its headers agree.
			if e.Kind == "request" {
				if e, err := c.Next(); err != nil || e.Kind != "outstanding" {
					t.Errorf("next = %v, %v; want outstanding", e, err)
				}
			}
			if _, err := c.Next(); err != io.EOF {
				t.Errorf("trailing event, err = %v", err)
			}
		})
	}
}
