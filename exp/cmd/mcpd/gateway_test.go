package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	testResourceURI = "test://docs/shared?edition=1"
	testExtension   = "example.org/gateway-test"
	testMessage     = "private-tool-body-375"
	testRejected    = "private-rejected-input-376"
)

type fakeGatewayPeer struct {
	url      string
	failPing atomic.Bool
}

func newFakeGatewayPeer(t *testing.T, name string) *fakeGatewayPeer {
	t.Helper()
	peer := new(fakeGatewayPeer)
	s := mcp.NewServer(&mcp.Implementation{Name: name, Version: "1"}, &mcp.ServerOptions{PageSize: 1})
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "ping" && peer.failPing.Load() {
				return nil, errors.New("ping unavailable")
			}
			return next(ctx, method, req)
		}
	})

	// A one-entry page puts one of the identically named tools on a second page.
	for _, tool := range []string{"echo", "echo__again"} {
		s.AddTool(&mcp.Tool{Name: tool, InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args struct{ Message string }
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return nil, err
			}
			if args.Message == "list roots" {
				roots, err := req.Session.ListRoots(ctx, nil)
				if err != nil {
					return nil, err
				}
				var content []mcp.Content
				for _, root := range roots.Roots {
					content = append(content, &mcp.TextContent{Text: root.URI})
				}
				return &mcp.CallToolResult{Content: content}, nil
			}
			if args.Message == testRejected {
				return nil, errors.New("rejected value: " + args.Message)
			}
			caps := req.ClientCapabilities()
			if caps == nil || caps.Extensions[testExtension] == nil {
				return nil, errors.New("missing client extension")
			}
			text := strings.Join([]string{name, req.Params.Name, req.ProtocolVersion(), args.Message}, "/")
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
		})
	}

	s.AddPrompt(&mcp.Prompt{Name: "welcome", Arguments: []*mcp.PromptArgument{{Name: "who", Required: true}}}, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{
			{Role: "user", Content: &mcp.TextContent{Text: name + "/" + req.Params.Arguments["who"]}},
		}}, nil
	})
	s.AddResource(&mcp.Resource{Name: "manual", URI: testResourceURI}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{
			{URI: req.Params.URI, Text: name + "/" + req.Params.URI},
		}}, nil
	})
	getServer := func(*http.Request) *mcp.Server { return s }
	legacy := mcp.NewStreamableHTTPHandler(getServer, nil)
	modern := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{Stateless: true})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("MCP-Protocol-Version") == "2026-07-28" {
			modern.ServeHTTP(w, r)
			return
		}
		legacy.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	peer.url = ts.URL
	return peer
}

type gatewayFixture struct {
	*httptest.Server
	b      *fakeGatewayPeer
	log    string
	client *http.Client
}

func startGatewayTest(t *testing.T) *gatewayFixture {
	t.Helper()
	f := serveGatewayPeers(t, newFakeGatewayPeer(t, "a"), newFakeGatewayPeer(t, "b"))
	f.waitForHealth(t, "healthy")
	return f
}

func serveGatewayPeers(t *testing.T, a, b *fakeGatewayPeer) *gatewayFixture {
	t.Helper()
	logfile, err := os.Create(filepath.Join(t.TempDir(), "gateway.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logfile.Close() })
	gw, closeGateway := newGateway(t.Context(), map[string]gatewayServer{
		"a": {URL: a.url},
		"b": {URL: b.url},
	}, 25*time.Millisecond, slog.New(slog.NewJSONHandler(logfile, nil)), nil)
	server := httptest.NewServer(gw)
	t.Cleanup(func() { closeGateway(); server.Close() })
	return &gatewayFixture{Server: server, b: b, log: logfile.Name(), client: server.Client()}
}

func (f *gatewayFixture) waitForHealth(t *testing.T, bStatus string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var health struct{ Servers map[string]string }
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := f.client.Do(req)
		if err != nil {
			t.Fatalf("get health (last status %v): %v", health.Servers, err)
		}
		err = json.NewDecoder(resp.Body).Decode(&health)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("decode health (HTTP %d): %v", resp.StatusCode, err)
		}
		if maps.Equal(health.Servers, map[string]string{"a": "healthy", "b": bStatus}) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("health = %v, want a healthy and b %s", health.Servers, bStatus)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func connectGatewayTest(t *testing.T, endpoint, version string) *mcp.ClientSession {
	t.Helper()
	caps := new(mcp.ClientCapabilities)
	caps.AddExtension(testExtension, nil)
	c := mcp.NewClient(&mcp.Implementation{Name: "gateway-test-client", Version: "1"}, &mcp.ClientOptions{Capabilities: caps})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cs, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, DisableStandaloneSSE: true}, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	res := cs.InitializeResult()
	if res.ProtocolVersion != version {
		t.Fatalf("negotiated version = %q, want %q", res.ProtocolVersion, version)
	}
	if res.Capabilities == nil || res.Capabilities.Tools == nil || res.Capabilities.Prompts == nil || res.Capabilities.Resources == nil {
		t.Fatalf("missing server capabilities: %+v", res.Capabilities)
	}
	return cs
}

// checkGatewayLists checks each advertised name and returns the URI of each resource.
func checkGatewayLists(t *testing.T, cs *mcp.ClientSession, prefixes ...string) map[string]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	resources := map[string]string{}
	var tools, prompts []string
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		tools = append(tools, tool.Name)
	}
	for prompt, err := range cs.Prompts(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		prompts = append(prompts, prompt.Name)
	}
	for resource, err := range cs.Resources(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		if _, duplicate := resources[resource.Name]; duplicate {
			t.Fatalf("listed resource %q twice", resource.Name)
		}
		resources[resource.Name] = resource.URI
	}

	var wantTools, wantPrompts, wantResources []string
	for _, prefix := range prefixes {
		wantTools = append(wantTools, prefix+"echo", prefix+"echo__again")
		wantPrompts = append(wantPrompts, prefix+"welcome")
		wantResources = append(wantResources, prefix+"manual")
	}
	slices.Sort(tools)
	slices.Sort(prompts)
	if !slices.Equal(tools, wantTools) {
		t.Fatalf("tools = %v, want %v", tools, wantTools)
	}
	if !slices.Equal(prompts, wantPrompts) {
		t.Fatalf("prompts = %v, want %v", prompts, wantPrompts)
	}
	if got := slices.Sorted(maps.Keys(resources)); !slices.Equal(got, wantResources) {
		t.Fatalf("resources = %v, want %v", got, wantResources)
	}
	return resources
}

func checkGatewayCalls(t *testing.T, cs *mcp.ClientSession, peer, prefix, uri, version string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tool, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: prefix + "echo__again", Arguments: map[string]string{"message": testMessage},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{peer, "echo__again", version, testMessage}, "/")
	if len(tool.Content) != 1 {
		t.Fatalf("call tool = %+v", tool)
	}
	if text, ok := tool.Content[0].(*mcp.TextContent); !ok || tool.IsError || text.Text != want {
		t.Fatalf("call tool = %+v, want %q", tool.Content[0], want)
	}
	prompt, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: prefix + "welcome", Arguments: map[string]string{"who": "reader"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(prompt.Messages) != 1 {
		t.Fatalf("get prompt = %+v", prompt)
	}
	if text, ok := prompt.Messages[0].Content.(*mcp.TextContent); !ok || text.Text != peer+"/reader" {
		t.Fatalf("get prompt = %+v", prompt.Messages[0])
	}
	resource, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		t.Fatal(err)
	}
	if len(resource.Contents) != 1 || resource.Contents[0].Text != peer+"/"+testResourceURI || resource.Contents[0].URI != uri {
		t.Fatalf("read resource %q = %+v", uri, resource)
	}
}

func TestGatewayRoutes(t *testing.T) {
	f := startGatewayTest(t)
	for _, version := range []string{"2025-03-26", "2026-07-28"} {
		t.Run(version, func(t *testing.T) {
			cs := connectGatewayTest(t, f.URL+"/mcp", version)
			uris := checkGatewayLists(t, cs, "a__", "b__")
			if uris["a__manual"] == uris["b__manual"] {
				t.Fatalf("aggregate URI collision: %q", uris["a__manual"])
			}
			for _, peer := range []string{"a", "b"} {
				prefix := peer + "__"
				checkGatewayCalls(t, cs, peer, prefix, uris[prefix+"manual"], version)
				direct := connectGatewayTest(t, f.URL+"/mcp/"+peer, version)
				uris := checkGatewayLists(t, direct, "")
				if uris["manual"] != testResourceURI {
					t.Fatalf("direct resource URI = %q, want %q", uris["manual"], testResourceURI)
				}
				checkGatewayCalls(t, direct, peer, "", uris["manual"], version)
			}
			_, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "b__echo", Arguments: map[string]string{"message": testRejected}})
			if err == nil {
				t.Fatal("expected upstream tool error")
			}
		})
	}
	data, err := os.ReadFile(f.log)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(testMessage)) || bytes.Contains(data, []byte(testRejected)) {
		t.Fatal("method logger recorded private tool content")
	}
	var success, failure bool
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var entry map[string]any
		err := dec.Decode(&entry)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if entry["method"] == "tools/call" && entry["duration"] != nil {
			if entry["error"] == nil {
				success = true
			} else {
				failure = true
			}
		}
	}
	if !success || !failure {
		t.Errorf("tools/call log entries with duration: success %t, error %t", success, failure)
	}
}

func TestGatewayResourceURICase(t *testing.T) {
	// URI schemes and hosts are case-insensitive. A consumer normalizing them
	// must still distinguish the resources of two case-sensitive server names.
	var names []string
	for _, name := range []string{"A", "a"} {
		u, err := url.Parse(gatewayURI(name, testResourceURI))
		if err != nil {
			t.Fatal(err)
		}
		u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
		names = append(names, u.String())
	}
	if names[0] == names[1] {
		t.Fatalf("resource URIs for A and a both normalize to %q", names[0])
	}
}

func TestGatewayColdStart(t *testing.T) {
	a, b := newFakeGatewayPeer(t, "a"), newFakeGatewayPeer(t, "b")
	a.failPing.Store(true)
	b.failPing.Store(true)
	f := serveGatewayPeers(t, a, b)
	// A legacy client learns which list methods it can call only once, at initialize.
	cs := connectGatewayTest(t, f.URL+"/mcp", "2025-03-26")
	checkGatewayLists(t, cs)
	a.failPing.Store(false)
	b.failPing.Store(false)
	f.waitForHealth(t, "healthy")
	checkGatewayLists(t, cs, "a__", "b__")
}

func TestGatewayRootsCallback(t *testing.T) {
	f := startGatewayTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c := mcp.NewClient(&mcp.Implementation{Name: "client-with-roots", Version: "1"}, nil)
	const uri = "file:///shared/project"
	c.AddRoots(&mcp.Root{URI: uri})
	cs, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: f.URL + "/mcp", DisableStandaloneSSE: true}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-03-26"})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "b__echo", Arguments: map[string]string{"message": "list roots"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || len(res.Content) != 1 {
		t.Fatalf("list roots through backend = %+v", res)
	}
	if text, ok := res.Content[0].(*mcp.TextContent); !ok || text.Text != uri {
		t.Fatalf("backend received %v, want root %q", res.Content, uri)
	}
}

func TestGatewayHealthRecovery(t *testing.T) {
	f := startGatewayTest(t)
	cs := connectGatewayTest(t, f.URL+"/mcp", "2025-03-26")
	direct := connectGatewayTest(t, f.b.url, "2025-03-26")
	checkGatewayLists(t, cs, "a__", "b__")

	// Fail only the probe. An implementation leaking b will continue to list its tools.
	f.b.failPing.Store(true)
	f.waitForHealth(t, "unhealthy")
	checkGatewayLists(t, direct, "")
	checkGatewayLists(t, cs, "a__")

	f.b.failPing.Store(false)
	f.waitForHealth(t, "healthy")
	uris := checkGatewayLists(t, cs, "a__", "b__")
	checkGatewayCalls(t, cs, "b", "b__", uris["b__manual"], "2025-03-26")
}

func TestGatewayAuth(t *testing.T) {
	t.Setenv("MCPD_TOKEN", "") // Restore the invoking environment after the test.
	if err := os.Unsetenv("MCPD_TOKEN"); err != nil {
		t.Fatal(err)
	}
	const addr = "192.0.2.9:8000"
	const secret = "gateway-test-secret"
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, external := range []string{addr, ":8000", "[::]:8000"} {
		if _, _, err := gatewayAuth(next, external, "", "", false); err == nil {
			t.Errorf("external listener %q accepted without a token source", external)
		}
	}
	t.Setenv("MCPD_GATEWAY_TEST_MISSING", "")
	if _, _, err := gatewayAuth(next, "127.0.0.1:8000", "", "MCPD_GATEWAY_TEST_MISSING", false); err == nil {
		t.Error("empty named token source accepted on loopback")
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(secret+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MCPD_GATEWAY_TEST_TOKEN", secret)
	for _, tt := range []struct {
		name, addr, file, env string
		noAuth, protected     bool
	}{
		{"external-env", addr, "", "MCPD_GATEWAY_TEST_TOKEN", false, true},
		{"default-env", addr, "", "", false, true},
		{"loopback-file", "127.0.0.1:8000", tokenFile, "", false, true},
		{"loopback", "[::1]:8000", "", "", false, false},
		{"explicit-opt-out", addr, "", "", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wantEnv := tt.env
			if tt.name == "default-env" {
				wantEnv = "MCPD_TOKEN"
				t.Setenv(wantEnv, secret)
			}
			h, activeEnv, err := gatewayAuth(next, tt.addr, tt.file, tt.env, tt.noAuth)
			if err != nil {
				t.Fatal(err)
			}
			if activeEnv != wantEnv {
				t.Errorf("active credential variable = %q, want %q", activeEnv, wantEnv)
			}
			for _, path := range []string{"/mcp", "/mcp/a", "/healthz"} {
				for _, header := range []string{"", "Bearer incorrect", "Basic " + secret, "Bearer " + secret} {
					req := httptest.NewRequest(http.MethodGet, path, nil)
					if header != "" {
						req.Header.Set("Authorization", header)
					}
					resp := httptest.NewRecorder()
					h.ServeHTTP(resp, req)
					want := http.StatusNoContent
					if tt.protected && header != "Bearer "+secret {
						want = http.StatusUnauthorized
					}
					if resp.Code != want {
						t.Errorf("%s with %q: HTTP %d, want %d", path, header, resp.Code, want)
					}
				}
			}
		})
	}
}
