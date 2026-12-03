package mcpfeedback_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tmc/mcp/mcpfeedback"
	"github.com/tmc/mcp/mcpfixture"
	"github.com/tmc/mcp/mcptest"
	"golang.org/x/tools/txtar"
)

func ExampleWriteFixture() {
	r := mcpfeedback.Record{Tool: "search", Body: "Search timed out."}
	var out bytes.Buffer
	if err := mcpfeedback.WriteFixture(&out, r, nil); err != nil {
		fmt.Println(err)
		return
	}
	for _, f := range txtar.Parse(out.Bytes()).Files {
		fmt.Println(f.Name)
	}
	// Output:
	// feedback.json
	// fixture.json
}

func TestFixtureWithoutCall(t *testing.T) {
	const body = "more context\n-- ../../other --\nexec other\n"
	r := mcpfeedback.Record{Tool: "search", Body: body}
	var out bytes.Buffer
	if err := mcpfeedback.WriteFixture(&out, r, nil); err != nil {
		t.Fatal(err)
	}
	a := txtar.Parse(out.Bytes())
	if len(a.Files) != 2 || a.Files[0].Name != "feedback.json" || a.Files[1].Name != "fixture.json" {
		t.Fatalf("unexpected archive files: %s", out.Bytes())
	}
	if strings.Contains(string(a.Comment), "other") {
		t.Fatalf("feedback entered script: %q", a.Comment)
	}
	var feedback mcpfeedback.Record
	if err := json.Unmarshal(a.Files[0].Data, &feedback); err != nil || feedback.Body != body {
		t.Fatalf("decode feedback body: got %q, err %v", feedback.Body, err)
	}
	var f map[string]json.RawMessage
	if err := json.Unmarshal(a.Files[1].Data, &f); err != nil {
		t.Fatal(err)
	}
	if string(f["params"]) != "null" || string(f["expected"]) != "null" {
		t.Fatalf("generated a call or expectation: %s", a.Files[1].Data)
	}
}

func TestFixtureCheck(t *testing.T) {
	const arg = "an argument\n-- another-file --\nexec other $ENV"
	r := mcpfeedback.Record{ClientName: "test", ClientVersion: "1", Body: "Return my input.", Tool: "echo"}
	server := mcp.NewServer(&mcp.Implementation{Name: "echo", Version: "1"}, nil)
	calls := make(chan *mcp.CallToolParamsRaw, 2)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		calls <- req.Params
		var args struct{ Text string }
		if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
			return nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: args.Text}}}, nil
	})
	client := mcp.NewClient(&mcp.Implementation{Name: r.ClientName, Version: r.ClientVersion}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
	s := mcptest.Connect(t, server, client)
	r.ProtocolVersion = s.Client.InitializeResult().ProtocolVersion
	result, err := s.Client.CallTool(t.Context(), &mcp.CallToolParams{Name: "echo", Arguments: map[string]string{"text": arg}})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || len(result.Content) != 1 || result.Content[0].(*mcp.TextContent).Text != arg {
		t.Fatalf("unexpected echo response: %+v", result)
	}

	var out bytes.Buffer
	if err := mcpfeedback.WriteFixture(&out, r, <-calls); err != nil {
		t.Fatal(err)
	}
	a := txtar.Parse(out.Bytes())
	if len(a.Files) != 2 || a.Files[1].Name != "fixture.json" || bytes.Contains(a.Comment, []byte("another-file")) {
		t.Fatalf("unexpected archive: %s", out.Bytes())
	}
	// A developer completes the skeleton by supplying the desired result.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(a.Files[1].Data, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["expected"], err = json.Marshal(result); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := mcpfixture.Read(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := mcpfixture.Check(t.Context(), s.Client, fixture); err != nil {
		t.Fatal(err)
	}
}
