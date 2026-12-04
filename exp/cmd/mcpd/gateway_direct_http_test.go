package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDirectHTTP(t *testing.T) {
	// This backend advertises an extension the gateway's SDK does not know.
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{}}}`
	const capabilities = `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","serverInfo":{"name":"native","version":"1"},"capabilities":{"tools":{"listChanged":true},"resources":{"subscribe":true},"extensions":{"example.org/feature":{"revision":2}}}}}`
	const custom = `{"jsonrpc":"2.0","id":2,"method":"example.org/feature","params":{"_meta":{"client":"app"},"param":5}}`
	const reply = "event: message\ndata: " + `{"jsonrpc":"2.0","id":2,"result":{"native":5}}` + "\n\n"

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/fixed%2Fpath?configured=1" {
			t.Errorf("upstream request URI = %q", r.URL.RequestURI())
		}
		for _, key := range []string{"Authorization", "Cookie", "X-Api-Key", "X-Private-Hop"} {
			if r.Header.Get(key) != "" {
				t.Errorf("upstream received %s", key)
			}
		}
		if r.Header.Get("Accept") != "application/json, text/event-stream" {
			t.Error("missing upstream Accept")
		}
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		switch string(payload) {
		case initialize:
			w.Header().Set("Mcp-Session-Id", "session")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Set-Cookie", "upstream=private")
			fmt.Fprint(w, capabilities)
		case custom:
			if r.Header.Get("Mcp-Session-Id") != "session" || r.Header.Get("Mcp-Protocol-Version") != "2025-11-25" {
				t.Error("upstream received incorrect MCP headers")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, reply)
		default:
			http.Error(w, "session not found", http.StatusNotFound)
		}
	}))
	defer up.Close()
	route := httptest.NewServer(directHTTP(up.URL + "/fixed%2Fpath?configured=1"))
	defer route.Close()
	for _, tt := range []struct {
		body, want string
		status     int
	}{
		{initialize, capabilities, http.StatusOK},
		{custom, reply, http.StatusOK},
		{"{}", "session not found\n", http.StatusNotFound},
	} {
		req, err := http.NewRequestWithContext(t.Context(), "POST", route.URL+"/mcp/remote?untrusted=1", strings.NewReader(tt.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer test-gateway-token")
		req.Header.Set("Cookie", "gateway=test")
		req.Header.Set("X-Api-Key", "test")
		req.Header.Set("Connection", "X-Private-Hop")
		req.Header.Set("X-Private-Hop", "test")
		if tt.body == custom {
			req.Header.Set("Mcp-Session-Id", "session")
			req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
		}
		resp, err := route.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got := string(b); got != tt.want || resp.StatusCode != tt.status {
			t.Errorf("got HTTP %d %q, want %d %q", resp.StatusCode, got, tt.status, tt.want)
		}
		if resp.Header.Get("Set-Cookie") != "" {
			t.Error("received backend cookie")
		}
		if tt.body == initialize && resp.Header.Get("Mcp-Session-Id") != "session" {
			t.Error("missing downstream MCP session ID")
		}
	}
}
