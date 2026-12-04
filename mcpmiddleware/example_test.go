package mcpmiddleware_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/tmc/mcp/mcpmiddleware"
)

func ExampleLog() {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	middleware := mcpmiddleware.Log(logger)
	fmt.Println(middleware != nil)
	// Output: true
}

func ExampleLogMethod() {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	mcpmiddleware.LogMethod(context.Background(), logger, "ping", jsonrpc.ID{}, time.Millisecond, nil)
	var entry struct{ Method string }
	json.Unmarshal(buf.Bytes(), &entry)
	fmt.Println(entry.Method)
	// Output: ping
}
