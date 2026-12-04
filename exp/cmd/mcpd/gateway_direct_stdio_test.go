package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The child speaks one JSON-RPC message per line. Echoing the original params
// lets the caller check fields unknown to the gateway or its SDK.
func runDirectStdioTestBackend() error {
	in := json.NewDecoder(os.Stdin)
	var pending json.RawMessage
	var calls, notifications int
	var notify struct{ Marker string }
	for {
		var msg struct {
			ID     json.RawMessage
			Method string
			Params json.RawMessage
			Result json.RawMessage
		}
		if err := in.Decode(&msg); err != nil {
			if err == io.EOF {
				if notify.Marker != "" {
					return os.WriteFile(notify.Marker, []byte("received"), 0600)
				}
				return nil
			}
			return err
		}
		switch msg.Method {
		case "initialize":
			var init struct{ ProtocolVersion string }
			if err := json.Unmarshal(msg.Params, &init); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":%q,"serverInfo":{"name":"native","version":"1"},"capabilities":{"experimental":{"test/native":{}},"resources":{"subscribe":true}},"received":%s}}`+"\n", msg.ID, init.ProtocolVersion, msg.Params)
		case "notifications/bump":
			notifications++
		case "test/bump":
			calls++
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", msg.ID)
		case "test/counts":
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"calls":%d,"notifications":%d}}`+"\n", msg.ID, calls, notifications)
		case "notifications/test-marker":
			if err := json.Unmarshal(msg.Params, &notify); err != nil {
				return err
			}
		case "notifications/initialized":
		case "test/roots":
			pending = msg.ID
			fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":"from-backend","method":"roots/list"}`)
		case "":
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", pending, msg.Result)
		case "test/finish":
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", msg.ID)
			fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"test://changed"}}`)
		case "test/echo":
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", msg.ID, msg.Params)
		default:
			return fmt.Errorf("unexpected method %q", msg.Method)
		}
	}
}

func TestGatewayDirectStdio(t *testing.T) {
	if os.Args[len(os.Args)-1] == "direct-stdio-child" {
		if err := runDirectStdioTestBackend(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0) // keep the test runner's status line off the MCP stream
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h, stop := directStdio(ctx, gatewayServer{Command: exe, Args: []string{"-test.run=^TestGatewayDirectStdio$", "--", "direct-stdio-child"}})
	srv := httptest.NewServer(h)
	defer srv.Close()
	defer stop()

	post := func(body, version, method, session string, status int) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "POST", srv.URL, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if version != "" {
			req.Header.Set("MCP-Protocol-Version", version)
		}
		if method != "" {
			req.Header.Set("Mcp-Method", method)
		}
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		if resp.StatusCode != status {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s: HTTP %s: %s", method, resp.Status, b)
		}
		return resp
	}

	const legacy = "2025-11-25"
	const initParams = `{"protocolVersion":"2025-11-25","clientInfo":{"name":"client","version":"1"},"capabilities":{"roots":{},"experimental":{"native/client":{"level":3}}}}`
	init := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":`+initParams+`}`, "", "initialize", "", 200)
	session := init.Header.Get("Mcp-Session-Id")
	if session == "" {
		t.Fatal("missing legacy session ID")
	}
	wantInit := `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","serverInfo":{"name":"native","version":"1"},"capabilities":{"experimental":{"test/native":{}},"resources":{"subscribe":true}},"received":` + initParams + `}}`
	checkDirectStdioMessage(t, bufio.NewScanner(init.Body), wantInit)
	init.Body.Close()
	initialized := post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, legacy, "notifications/initialized", session, 202)
	initialized.Body.Close()
	checkDirectStdioBatch(t, post, session)

	// No standalone GET. A server-to-client request and the final result must
	// both arrive over the POST that invoked the extension.
	call := post(`{"jsonrpc":"2.0","id":"outer","method":"test/roots","params":{}}`, legacy, "test/roots", session, 200)
	stream := bufio.NewScanner(call.Body)
	checkDirectStdioMessage(t, stream, `{"jsonrpc":"2.0","id":"from-backend","method":"roots/list"}`)
	duplicate := post(`{"jsonrpc":"2.0","id":"outer","method":"test/echo","params":{}}`, legacy, "test/echo", session, 400)
	var failed struct{ Error struct{ Code int } }
	if err := json.NewDecoder(duplicate.Body).Decode(&failed); err != nil || failed.Error.Code != -32600 {
		t.Fatalf("duplicate call error code = %d, decode error %v", failed.Error.Code, err)
	}
	duplicate.Body.Close()
	const roots = `{"roots":[{"uri":"file:///client/work"}]}`
	answer := post(`{"jsonrpc":"2.0","id":"from-backend","result":`+roots+`}`, legacy, "", session, 202)
	answer.Body.Close()
	checkDirectStdioMessage(t, stream, `{"jsonrpc":"2.0","id":"outer","result":`+roots+`}`)
	call.Body.Close()

	// A notification after a final response belongs to the standalone stream.
	get, err := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	get.Header.Set("Accept", "text/event-stream")
	get.Header.Set("Mcp-Session-Id", session)
	get.Header.Set("Mcp-Protocol-Version", legacy)
	events, err := srv.Client().Do(get)
	if err != nil {
		t.Fatal(err)
	}
	defer events.Body.Close()
	if events.StatusCode != http.StatusOK {
		t.Fatalf("GET event stream: %s", events.Status)
	}
	done := post(`{"jsonrpc":"2.0","id":3,"method":"test/finish","params":{}}`, legacy, "test/finish", session, 200)
	checkDirectStdioMessage(t, bufio.NewScanner(done.Body), `{"jsonrpc":"2.0","id":3,"result":{}}`)
	done.Body.Close()
	checkDirectStdioMessage(t, bufio.NewScanner(events.Body), `{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"test://changed"}}`)

	// The current protocol sends client capabilities with each request.
	const modern = "2026-07-28"
	const params = `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{"experimental":{"native/client":{}}}},"value":"original"}`
	res := post(`{"jsonrpc":"2.0","id":2,"method":"test/echo","params":`+params+`}`, modern, "test/echo", "", 200)
	if id := res.Header.Get("Mcp-Session-Id"); id != "" {
		t.Fatalf("modern request returned session ID %q", id)
	}
	checkDirectStdioMessage(t, bufio.NewScanner(res.Body), `{"jsonrpc":"2.0","id":2,"result":`+params+`}`)
	res.Body.Close()

	// A sessionless notification has no reply. The command must receive EOF
	// and finish processing the notification even after the HTTP 202.
	marker := filepath.Join(t.TempDir(), "notification")
	path, err := json.Marshal(marker)
	if err != nil {
		t.Fatal(err)
	}
	notified := post(`{"jsonrpc":"2.0","method":"notifications/test-marker","params":{"marker":`+string(path)+`}}`, modern, "notifications/test-marker", "", 202)
	notified.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		b, err := os.ReadFile(marker)
		if err == nil && string(b) == "received" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway accepted the notification but its stdio child did not finish: marker %q, error %v", b, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Batching was removed after 2025-03-26. An omitted or stale header must
// not enable it on a session that negotiated a later version.
func checkDirectStdioBatch(t *testing.T, post func(string, string, string, string, int) *http.Response, newer string) {
	t.Helper()
	const call1 = `{"jsonrpc":"2.0","id":1,"method":"test/bump","params":{}}`
	const call2 = `{"jsonrpc":"2.0","id":2,"method":"test/bump","params":{}}`
	const notice = `{"jsonrpc":"2.0","method":"notifications/bump"}`
	const batch = "[" + notice + "," + call1 + "," + call2 + "]"
	for _, header := range []string{"", "2025-03-26", "2025-11-25"} {
		post(batch, header, "", newer, 400).Body.Close()
	}
	init := post(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"batch","version":"1"},"capabilities":{}}}`, "", "", "", 200)
	session := init.Header.Get("Mcp-Session-Id")
	init.Body.Close()
	post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, "", "", session, 202).Body.Close()

	post("["+notice+","+call1+","+call1+"]", "", "", session, 400).Body.Close()
	res := post(batch, "", "", session, 200)
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("mixed batch content type = %q, want event stream", ct)
	}
	ids := map[int]int{}
	stream := bufio.NewScanner(res.Body)
	for stream.Scan() {
		if data, ok := strings.CutPrefix(stream.Text(), "data:"); ok && strings.TrimSpace(data) != "" {
			var msg struct {
				ID     int
				Result json.RawMessage
			}
			if err := json.Unmarshal([]byte(data), &msg); err != nil || string(msg.Result) != "{}" {
				t.Fatalf("invalid batch reply %s: %v", data, err)
			}
			ids[msg.ID]++
		}
	}
	res.Body.Close()
	if stream.Err() != nil || !reflect.DeepEqual(ids, map[int]int{1: 1, 2: 1}) {
		t.Fatalf("batch reply counts = %v, read error %v", ids, stream.Err())
	}
	post("["+notice+","+notice+"]", "", "", session, 202).Body.Close()
	counts := post(`{"jsonrpc":"2.0","id":3,"method":"test/counts","params":{}}`, "", "", session, 200)
	checkDirectStdioMessage(t, bufio.NewScanner(counts.Body), `{"jsonrpc":"2.0","id":3,"result":{"calls":2,"notifications":3}}`)
	counts.Body.Close()
}

// A Streamable HTTP response can be single-line JSON or SSE data frames.
func checkDirectStdioMessage(t *testing.T, stream *bufio.Scanner, want string) {
	t.Helper()
	for stream.Scan() {
		line := strings.TrimSpace(stream.Text())
		line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var got, expected any
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(want), &expected); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, expected) {
			t.Fatalf("message = %s\nwant %s", line, want)
		}
		return
	}
	t.Fatalf("response ended before %s: %v", want, stream.Err())
}
