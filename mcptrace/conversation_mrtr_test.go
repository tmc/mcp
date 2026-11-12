package mcptrace

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func events(t *testing.T, trace string) []string {
	t.Helper()
	var got []string
	c := NewConversation(strings.NewReader(trace), "")
	for {
		e, err := c.Next()
		if err == io.EOF {
			return got
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, e.String())
	}
}

func TestConversationMultiRoundTrip(t *testing.T) {
	const (
		call        = `{"jsonrpc":"2.0","id":%s,"method":"tools/call","params":{"name":"a"%s}}`
		needInput   = `{"jsonrpc":"2.0","id":%s,"result":{"resultType":"input_required","inputRequests":{"confirm":{"method":"elicitation/create","params":{}}}%s}}`
		needState   = `{"jsonrpc":"2.0","id":%s,"result":{"resultType":"input_required","requestState":"s1"}}`
		complete    = `{"jsonrpc":"2.0","id":%s,"result":{"resultType":"complete","content":[]}}`
		answer      = `,"inputResponses":{"confirm":{"method":"elicitation/create","result":{"action":"accept"}}}`
		otherAnswer = `,"inputResponses":{"other":{"method":"elicitation/create","result":{"action":"accept"}}}`
	)
	line := func(direction, format string, args ...string) string {
		for _, arg := range args {
			format = strings.Replace(format, "%s", arg, 1)
		}
		return "mcp-" + direction + " " + format + "\n"
	}
	for _, tt := range []struct {
		name  string
		trace string
		want  []string
	}{
		{
			name: "one retry",
			trace: line("send", call, "1", "") +
				line("recv", needInput, "1", "") +
				line("send", call, "2", answer) +
				line("recv", complete, "2"),
			want: []string{
				"1 send request id=1 tools/call",
				"2 recv response id=1 tools/call request=1 input-required",
				"3 send request id=2 tools/call continues=1",
				"4 recv response id=2 tools/call request=3 continues=1",
			},
		},
		{
			name: "two retries keep the first request",
			trace: line("send", call, "1", "") +
				line("recv", needState, "1") +
				line("send", call, "2", `,"requestState":"s1"`) +
				line("recv", needInput, "2", `,"requestState":"s2"`) +
				line("send", call, "3", answer+`,"requestState":"s2"`) +
				line("recv", complete, "3"),
			want: []string{
				"1 send request id=1 tools/call",
				"2 recv response id=1 tools/call request=1 input-required",
				"3 send request id=2 tools/call continues=1",
				"4 recv response id=2 tools/call request=3 continues=1 input-required",
				"5 send request id=3 tools/call continues=1",
				"6 recv response id=3 tools/call request=5 continues=1",
			},
		},
		{
			name: "state tells concurrent calls apart",
			trace: line("send", call, "1", "") +
				line("send", call, "2", "") +
				line("recv", needInput, "1", `,"requestState":"one"`) +
				line("recv", needInput, "2", `,"requestState":"two"`) +
				line("send", call, "3", answer+`,"requestState":"one"`),
			want: []string{
				"1 send request id=1 tools/call",
				"2 send request id=2 tools/call",
				"3 recv response id=1 tools/call request=1 input-required",
				"4 recv response id=2 tools/call request=2 input-required",
				"5 send request id=3 tools/call continues=1",
				"2 send outstanding id=2 tools/call (input required; no retry observed before end of input)",
				"5 send outstanding id=3 tools/call continues=1 (no response observed before end of input)",
			},
		},
		{
			name: "retry answering other inputs",
			trace: line("send", call, "1", "") +
				line("recv", needInput, "1", "") +
				line("send", call, "2", otherAnswer),
			want: []string{
				"1 send request id=1 tools/call",
				"2 recv response id=1 tools/call request=1 input-required",
				"3 send request id=2 tools/call (retry matches no input_required result)",
				"1 send outstanding id=1 tools/call (input required; no retry observed before end of input)",
				"3 send outstanding id=2 tools/call (no response observed before end of input)",
			},
		},
		{
			name: "retry of another method",
			trace: line("send", call, "1", "") +
				line("recv", needState, "1") +
				line("send", `{"jsonrpc":"2.0","id":2,"method":"prompts/get","params":{"name":"a","requestState":"s1"}}`) +
				line("recv", complete, "2"),
			want: []string{
				"1 send request id=1 tools/call",
				"2 recv response id=1 tools/call request=1 input-required",
				"3 send request id=2 prompts/get (retry matches no input_required result)",
				"4 recv response id=2 prompts/get request=3",
				"1 send outstanding id=1 tools/call (input required; no retry observed before end of input)",
			},
		},
		{
			name: "complete results are not suspended",
			trace: line("send", call, "1", "") +
				line("recv", complete, "1"),
			want: []string{
				"1 send request id=1 tools/call",
				"2 recv response id=1 tools/call request=1",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := events(t, tt.trace)
			if strings.Join(got, "\n") != strings.Join(tt.want, "\n") {
				t.Errorf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

// TestConversationLinksSDKMultiRoundTrip records a tool call that the SDK
// completes in two rounds and checks that Conversation links them.
func TestConversationLinksSDKMultiRoundTrip(t *testing.T) {
	const version = "2026-07-28"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1"}, &mcp.ServerOptions{
		SupportedProtocolVersions: []string{version},
	})
	mcp.AddTool(server, &mcp.Tool{Name: "confirm"}, func(_ context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		if len(req.Params.InputResponses) == 0 {
			return &mcp.CallToolResult{
				InputRequests: mcp.InputRequestMap{"confirm": &mcp.ElicitParams{Message: "sure?"}},
				RequestState:  "asked",
			}, nil, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil, nil
	})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()

	var trace bytes.Buffer
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, &mcp.ClientOptions{
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "accept"}, nil
		},
	})
	session, err := client.Connect(ctx, Transport(clientTransport, NewWriter(&trace)), &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "confirm"}); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	var first, linked int
	c := NewConversation(&trace, "")
	for {
		e, err := c.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if e.Diagnostic != "" {
			t.Errorf("unexpected diagnostic: %v", e)
		}
		if e.Method != "tools/call" {
			continue
		}
		switch {
		case e.Kind == "request" && e.Continues == 0:
			first = e.Record
		case e.Kind == "response" && e.Continues != 0 && !e.InputRequired:
			linked = e.Continues
		}
	}
	if first == 0 || linked != first {
		t.Errorf("final response continues record %d, want first request %d", linked, first)
	}
}
