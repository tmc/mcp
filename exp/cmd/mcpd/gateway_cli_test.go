package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tmc/mcp/mcptrace"
)

const (
	gatewayTestTokenEnv = "MCPD_TEST_FRONTEND_TOKEN"
	gatewayTestChildEnv = "MCPD_TEST_CHILD_SETTING"
)

// TestMain allows the test binary to run as either mcpd or its stdio child.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "test-mcpd":
			os.Args = append(os.Args[:1], os.Args[2:]...)
			main()
			return
		case "test-stdio":
			server := mcp.NewServer(&mcp.Implementation{Name: "stdio", Version: "1"}, nil)
			type input struct {
				Text string `json:"text"`
			}
			mcp.AddTool(server, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, in input) (*mcp.CallToolResult, any, error) {
				if _, ok := os.LookupEnv(gatewayTestTokenEnv); ok {
					return nil, nil, fmt.Errorf("stdio child inherited the gateway token")
				}
				if os.Getenv(gatewayTestChildEnv) != "preserved" {
					return nil, nil, fmt.Errorf("stdio child lost its own setting")
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo: " + in.Text}}}, nil, nil
			})
			if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		}
	}
	os.Exit(m.Run())
}

type gatewayTestBearer string

func (token gatewayTestBearer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+string(token))
	return http.DefaultTransport.RoundTrip(req)
}

func TestGatewayCLIStdioTrace(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	config := filepath.Join(dir, "gateway.json")
	traceFile := filepath.Join(dir, "traffic.mcp")
	const token = "test-private-bearer-env-credential"
	t.Setenv(gatewayTestTokenEnv, token)
	t.Setenv(gatewayTestChildEnv, "preserved")
	exeJSON, err := json.Marshal(exe)
	if err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{"servers":{"local":{"command":%s,"args":["test-stdio"]}}}`, exeJSON)
	if err := os.WriteFile(config, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	cmd := exec.CommandContext(ctx, exe, "test-mcpd", "-gateway", config, "-http", "127.0.0.1:0",
		"-health-interval", "50ms", "-log-file", traceFile, "-token-env", gatewayTestTokenEnv)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	addr := make(chan string, 1)
	exited := make(chan struct{})
	var logs strings.Builder
	var waitErr error
	go func() {
		defer close(exited)
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			line := scanner.Text()
			logs.WriteString(line + "\n")
			for _, field := range strings.Fields(line) {
				if a, ok := strings.CutPrefix(field, "addr="); ok {
					select {
					case addr <- a:
					default:
					}
				}
			}
		}
		waitErr = cmd.Wait()
	}()
	defer func() {
		cancel()
		<-exited
	}()

	var base string
	select {
	case a := <-addr:
		base = "http://" + a
	case <-exited:
		t.Fatalf("mcpd exited before serving: %v\n%s", waitErr, &logs)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	for _, path := range []string{"/mcp", "/mcp/local", "/healthz"} {
		for _, auth := range []string{"", "Bearer wrong"} {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if auth != "" {
				req.Header.Set("Authorization", auth)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("GET %s with auth %q: %s, want 401", path, auth, resp.Status)
			}
		}
	}

	httpClient := &http.Client{Transport: gatewayTestBearer(token)}
	// The HTTP listener can accept requests while the first stdio probe runs.
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var health struct{ Servers map[string]string }
		err = json.NewDecoder(resp.Body).Decode(&health)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if health.Servers["local"] == "healthy" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("stdio health %v: %v", health.Servers, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: base + "/mcp", HTTPClient: httpClient}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	const marker = "private-stdio-message"
	result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "local__echo", Arguments: map[string]string{"text": marker}})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || len(result.Content) != 1 {
		t.Fatalf("echo result: %+v", result)
	}
	if content, ok := result.Content[0].(*mcp.TextContent); !ok || content.Text != "echo: "+marker {
		t.Fatalf("echo content: %+v", result.Content[0])
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	<-exited
	if waitErr != nil {
		t.Fatalf("mcpd shutdown: %v\n%s", waitErr, &logs)
	}
	if got := logs.String(); !strings.Contains(got, "method=tools/call") || !strings.Contains(got, "duration=") || strings.Contains(got, marker) || strings.Contains(got, token) {
		t.Fatalf("unexpected method log:\n%s", got)
	}

	trace, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(trace, []byte(token)) {
		t.Fatal("trace contains bearer token")
	}
	var call, reply bool
	reader := mcptrace.NewReader(bytes.NewReader(trace))
	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch record.Direction {
		case "recv":
			if bytes.Contains(record.Message, []byte("local__echo")) && bytes.Contains(record.Message, []byte(marker)) {
				call = true
			}
		case "send":
			if bytes.Contains(record.Message, []byte("echo: "+marker)) {
				reply = true
			}
		}
	}
	if !call || !reply {
		t.Errorf("trace contains echo call=%t reply=%t", call, reply)
	}
}

func TestGatewayCLIInvalidConfig(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, cfg string }{
		{"empty", `{"servers":{}}`},
		{"no transport", `{"servers":{"a":{}}}`},
		{"two transports", `{"servers":{"a":{"command":"unused","url":"http://localhost/mcp"}}}`},
		{"ambiguous name", `{"servers":{"a__b":{"command":"unused"}}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "gateway.json")
			if err := os.WriteFile(config, []byte(tt.cfg), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "test-mcpd", "-gateway", config, "-http", "127.0.0.1:0", "-no-auth")
			out, err := cmd.CombinedOutput()
			if ctx.Err() != nil || err == nil {
				t.Fatalf("invalid config: context %v, exit %v\n%s", ctx.Err(), err, out)
			}
		})
	}
}
