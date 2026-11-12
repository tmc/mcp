package mcptrace

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newEchoServer(version string) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1"}, &mcp.ServerOptions{
		SupportedProtocolVersions: []string{version},
	})
	mcp.AddTool(server, &mcp.Tool{Name: "noop"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	return server
}

// checkPairedCall checks that the trace pairs every response with a request
// and contains a completed tools/call.
func checkPairedCall(t *testing.T, trace *bytes.Buffer) {
	t.Helper()
	conversation := NewConversation(bytes.NewReader(trace.Bytes()), "")
	called := false
	for {
		event, err := conversation.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("%v\n%s", err, trace.String())
		}
		if event.Diagnostic != "" {
			t.Errorf("unexpected diagnostic: %v", event)
		}
		if event.Kind == "response" && event.Method == "tools/call" && event.Direction == "recv" {
			called = true
		}
	}
	if !called {
		t.Errorf("no completed tools/call in trace:\n%s", trace.String())
	}
}

func TestTransportRecordsInMemorySession(t *testing.T) {
	for _, version := range []string{"2026-07-28", "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var trace bytes.Buffer
			serverTransport, clientTransport := mcp.NewInMemoryTransports()
			serverSession, err := newEchoServer(version).Connect(ctx, serverTransport, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer serverSession.Close()
			client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
			session, err := client.Connect(ctx, Transport(clientTransport, NewWriter(&trace)), &mcp.ClientSessionOptions{ProtocolVersion: version})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "noop"}); err != nil {
				t.Fatal(err)
			}
			if err := session.Close(); err != nil {
				t.Fatal(err)
			}
			checkPairedCall(t, &trace)
		})
	}
}

// TestTransportKeepsStreamableSessionState checks that wrapping a streamable
// client transport does not hide the negotiated protocol version from it:
// a session older than 2026-07-28 must send Mcp-Protocol-Version on every
// request after initialize.
func TestTransportKeepsStreamableSessionState(t *testing.T) {
	const version = "2025-11-25"
	server := newEchoServer(version)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	var missing []string
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		if req.Method == http.MethodPost && !bytes.Contains(body, []byte(`"initialize"`)) && req.Header.Get("Mcp-Protocol-Version") != version {
			missing = append(missing, string(body))
		}
		handler.ServeHTTP(w, req)
	}))
	defer httpServer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var trace bytes.Buffer
	transport := &mcp.StreamableClientTransport{Endpoint: httpServer.URL, DisableStandaloneSSE: true}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, Transport(transport, NewWriter(&trace)), &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "noop"}); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	httpServer.Close()
	if len(missing) > 0 {
		t.Errorf("requests without Mcp-Protocol-Version %s: %q", version, missing)
	}
	checkPairedCall(t, &trace)
}

func TestLogWriterOrder(t *testing.T) {
	const (
		request  = `{"jsonrpc":"2.0","id":2,"method":"tools/call"}`
		response = `{"jsonrpc":"2.0","id":2,"result":{}}`
		notify   = `{"jsonrpc":"2.0","method":"notifications/progress"}`
		orphan   = `{"jsonrpc":"2.0","id":"x","result":{}}`
	)
	for _, tt := range []struct {
		name string
		log  []string
		want []string
	}{
		{
			name: "in order",
			log:  []string{"write: " + request, "read: " + response},
			want: []string{"send " + request, "recv " + response},
		},
		{
			name: "response logged first",
			log:  []string{"read: " + response, "read: " + notify, "write: " + request},
			want: []string{"recv " + notify, "send " + request, "recv " + response},
		},
		{
			name: "errors and partial lines",
			log:  []string{"read error: EOF", "write: " + request[:10], request[10:] + "\nwrite error: closed"},
			want: []string{"send " + request},
		},
		{
			name: "response to no request",
			log:  []string{"read: " + orphan, "write: " + request},
			want: []string{"send " + request, "recv " + orphan},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var trace syncBuffer
			w := &logWriter{trace: NewWriter(&trace), wait: time.Millisecond}
			for _, line := range tt.log {
				if !strings.Contains(line, "\n") && !strings.HasSuffix(line, request[:10]) {
					line += "\n"
				}
				if _, err := io.WriteString(w, line); err != nil {
					t.Fatal(err)
				}
			}
			var got []string
			deadline := time.Now().Add(5 * time.Second)
			for {
				got = got[:0]
				reader := NewReader(strings.NewReader(trace.String()))
				for {
					rec, err := reader.Read()
					if err != nil {
						break
					}
					got = append(got, rec.Direction+" "+string(rec.Message))
				}
				if len(got) >= len(tt.want) || time.Now().After(deadline) {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if strings.Join(got, "\n") != strings.Join(tt.want, "\n") {
				t.Errorf("trace:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestTransportRejectsNil(t *testing.T) {
	_, clientTransport := mcp.NewInMemoryTransports()
	for _, transport := range []mcp.Transport{
		Transport(nil, NewWriter(io.Discard)),
		Transport(clientTransport, nil),
	} {
		if _, err := transport.Connect(context.Background()); err == nil {
			t.Error("Connect succeeded with a nil argument")
		}
	}
}
