package mcpmiddleware_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tmc/mcp/mcpmiddleware"
	"github.com/tmc/mcp/mcptest"
)

// TestLogRequestID checks that a server logs the JSON-RPC id of each request
// it receives and logs no id for a notification.
func TestLogRequestID(t *testing.T) {
	var mu sync.Mutex
	var output bytes.Buffer
	logger := slog.New(slog.NewTextHandler(lockedWriter{&mu, &output}, nil))

	server := mcp.NewServer(&mcp.Implementation{Name: "server", Version: "1"}, nil)
	server.AddReceivingMiddleware(mcpmiddleware.Log(logger))
	mcp.AddTool(server, &mcp.Tool{Name: "noop"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "1"}, nil)
	fixture := mcptest.Connect(t, server, client)
	if _, err := fixture.Client.CallTool(context.Background(), &mcp.CallToolParams{Name: "noop"}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	logged := output.String()
	mu.Unlock()
	var call string
	for _, line := range strings.Split(logged, "\n") {
		hasID := strings.Contains(line, " id=")
		switch {
		case strings.Contains(line, "method=tools/call"):
			call = line
			if !hasID {
				t.Errorf("request logged without id: %s", line)
			}
		case strings.Contains(line, "method=notifications/"):
			if hasID {
				t.Errorf("notification logged with id: %s", line)
			}
		}
	}
	if call == "" {
		t.Fatalf("tools/call not logged:\n%s", logged)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
}
