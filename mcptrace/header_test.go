package mcptrace

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestHeaderMetadataRoundTrip(t *testing.T) {
	h := http.Header{}
	h.Set("Mcp-Method", "tools/call")
	h.Set("Mcp-Name", "two words\t100%")
	h.Set("Mcp-Param-Empty", "")
	h.Add("Mcp-Param-Region", "a")
	h.Add("Mcp-Param-Region", "b")
	h.Set("Mcp-Session-Id", "secret")
	h.Set("Authorization", "Bearer secret")
	h.Set("Content-Type", "application/json")

	var trace bytes.Buffer
	rec := Record{Direction: "send", Message: []byte(`{}`), Time: time.Unix(1, 0), Metadata: headerMetadata(h)}
	if err := NewWriter(&trace).Write(rec); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(trace.String(), "secret") {
		t.Errorf("trace records a credential: %s", trace.String())
	}
	got, err := NewReader(&trace).Read()
	if err != nil {
		t.Fatal(err)
	}
	header := got.Header()
	for _, tt := range []struct {
		name string
		want []string
	}{
		{"Mcp-Method", []string{"tools/call"}},
		{"Mcp-Name", []string{"two words\t100%"}},
		{"Mcp-Param-Empty", []string{""}},
		{"Mcp-Param-Region", []string{"a", "b"}},
		{"Mcp-Session-Id", nil},
		{"Authorization", nil},
		{"Content-Type", nil},
	} {
		if got := header.Values(tt.name); strings.Join(got, "\x00") != strings.Join(tt.want, "\x00") || len(got) != len(tt.want) {
			t.Errorf("%s = %q, want %q", tt.name, got, tt.want)
		}
	}
	if h := (Record{Metadata: []string{"session=a"}}).Header(); h != nil {
		t.Errorf("Header of record without headers = %v, want nil", h)
	}
}

func TestUnescapeMetadata(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"plain", "plain"},
		{"a%20b", "a b"},
		{"100%25", "100%"},
		{"%", "%"},
		{"%2", "%2"},
		{"%zz", "%zz"},
		{"%2f", "/"},
	} {
		if got := unescapeMetadata(tt.in); got != tt.want {
			t.Errorf("unescapeMetadata(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// TestStreamableHTTPRecordsHeaders checks that both HTTP recorders keep the
// headers a 2026-07-28 session sends with each request.
func TestStreamableHTTPRecordsHeaders(t *testing.T) {
	const version = "2026-07-28"
	var clientTrace, serverTrace bytes.Buffer
	server := newEchoServer(version)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
	httpServer := httptest.NewServer(Handler(handler, NewWriter(&serverTrace)))
	defer httpServer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             httpServer.URL,
		HTTPClient:           &http.Client{Transport: &RoundTripper{Trace: NewWriter(&clientTrace)}},
		DisableStandaloneSSE: true,
	}, &mcp.ClientSessionOptions{ProtocolVersion: version})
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

	for _, tt := range []struct {
		name      string
		trace     *bytes.Buffer
		direction string
	}{
		{"client", &clientTrace, "send"},
		{"server", &serverTrace, "recv"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := NewReader(bytes.NewReader(tt.trace.Bytes()))
			found := false
			for {
				rec, err := reader.Read()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if rec.Direction != tt.direction || !bytes.Contains(rec.Message, []byte(`"tools/call"`)) {
					continue
				}
				found = true
				header := rec.Header()
				for name, want := range map[string]string{
					"Mcp-Method":           "tools/call",
					"Mcp-Name":             "noop",
					"Mcp-Protocol-Version": version,
				} {
					if got := header.Get(name); got != want {
						t.Errorf("%s = %q, want %q", name, got, want)
					}
				}
			}
			if !found {
				t.Errorf("no tools/call request in trace:\n%s", tt.trace.String())
			}
		})
	}
}
