package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestGatewayBackendRestart(t *testing.T) {
	start := func(addr, generation string) *httptest.Server {
		t.Helper()
		s := mcp.NewServer(&mcp.Implementation{Name: "restart", Version: generation}, nil)
		s.AddTool(&mcp.Tool{Name: "generation", InputSchema: map[string]string{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: generation}}}, nil
		})
		h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil)
		ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A standalone stream is optional. This server first learns of
			// an expired session when the client next uses it in a POST.
			if r.Method == http.MethodGet {
				http.Error(w, "use POST", http.StatusMethodNotAllowed)
				return
			}
			h.ServeHTTP(w, r)
		}))
		if addr != "" {
			ts.Listener.Close()
			var err error
			ts.Listener, err = net.Listen("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
		}
		ts.Start()
		t.Cleanup(ts.Close)
		return ts
	}

	old := start("", "1")
	addr := old.Listener.Addr().String()
	a := newFakeGatewayPeer(t, "a")
	h, closeGateway := newGateway(t.Context(), map[string]gatewayServer{
		"a": {URL: a.url}, "b": {URL: old.URL},
	}, 25*time.Millisecond, nil, nil)
	server := httptest.NewServer(h)
	t.Cleanup(func() { closeGateway(); server.Close() })
	f := &gatewayFixture{Server: server, client: server.Client()}
	f.waitForHealth(t, "healthy")
	listClient := connectGatewayTest(t, f.URL+"/mcp", "2025-11-25")
	callClient := connectGatewayTest(t, f.URL+"/mcp", "2025-11-25")

	for _, c := range []*mcp.ClientSession{listClient, callClient} {
		if _, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: "b__generation"}); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()
	f.waitForHealth(t, "unhealthy")
	checkGatewayLists(t, listClient, "a__")
	start(addr, "2") // Same URL, empty session table.
	f.waitForHealth(t, "healthy")

	// Both clients already have sessions. Their first request after recovery
	// must reach the new instance, even when that request is a tool call.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var found bool
	for tool, err := range listClient.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		found = found || tool.Name == "b__generation"
	}
	if !found {
		t.Error("first list after recovery omitted b__generation")
	}
	res, err := callClient.CallTool(ctx, &mcp.CallToolParams{Name: "b__generation"})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || len(res.Content) != 1 || res.Content[0].(*mcp.TextContent).Text != "2" {
		t.Errorf("first call after recovery = %+v, want generation 2", res)
	}
}
