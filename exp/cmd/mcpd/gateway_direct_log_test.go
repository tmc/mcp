package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGatewayDirectLog(t *testing.T) {
	const body = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"key":"private argument"}}`
	const failure = `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"private error"}}`
	// The large event crosses the observation bound. An error in the next
	// event must still be recorded when it spans multiple data lines/writes.
	sse := ": " + strings.Repeat("x", 80<<10) + "\r\n\r\n" +
		"data: {\"id\":1,\r\ndata: \"error\":{\"code\":-32602,\"message\":\"private error\"}}\r\n\r\n"
	large := strings.Repeat("private data", 8<<10)
	bigError := `{"id":1,"error":{"code":-32603,"data":"` + large + `"}}`
	for _, tt := range []struct {
		name, typ, result    string
		status               int
		wantErr, wantOutcome string
	}{
		{"success", "application/json", `{"id":1,"result":{"key":"private reply"}}`, 200, "", ""},
		{"json-error", "application/json", failure, 200, "JSON-RPC error -32602", ""},
		{"sse-error", "text/event-stream", sse, 200, "JSON-RPC error -32602", ""},
		{"http-error", "text/plain", "private error", 502, "HTTP 502", ""},
		{"large-json-error", "application/json", bigError, 200, "JSON-RPC error -32603", ""},
		{"large-sse-error", "text/event-stream", "data: " + bigError + "\n\n", 200, "JSON-RPC error -32603", ""},
		{"large-message-first", "application/json", `{"id":1,"error":{"message":"` + large + `","code":-32603}}`, 200, "JSON-RPC error", ""},
		{"large-error-before-id", "application/json", `{"error":{"message":"` + large + `"},"id":1}`, 200, "", "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			h := logDirect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil || string(data) != body {
					t.Fatalf("forwarded request %q, %v", data, err)
				}
				w.Header().Set("Content-Type", tt.typ)
				w.WriteHeader(tt.status)
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < len(tt.result); i += 11 {
					io.WriteString(w, tt.result[i:min(i+11, len(tt.result))])
				}
			}), slog.New(slog.NewJSONHandler(&logs, nil)))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/mcp/a", strings.NewReader(body)))
			if !w.Flushed || w.Code != tt.status || w.Body.String() != tt.result {
				t.Fatal("proxy changed flush, status, or response body")
			}
			if strings.Contains(logs.String(), "private") {
				t.Fatalf("private content in log %q", logs.String())
			}
			var log struct {
				Method, Error, Outcome string
				ID, Duration           int64
			}
			if err := json.Unmarshal(logs.Bytes(), &log); err != nil {
				t.Fatal(err)
			}
			if log.Method != "initialize" || log.ID != 1 || log.Duration <= 0 || log.Error != tt.wantErr || log.Outcome != tt.wantOutcome {
				t.Fatalf("log = %+v, want initialize with error %q", log, tt.wantErr)
			}
		})
	}
}
