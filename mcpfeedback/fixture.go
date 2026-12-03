package mcpfeedback

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/txtar"
)

// WriteFixture writes a txtar regression test for mcpfixture check. It saves r
// in feedback.json and the triggering tool request's Params in fixture.json.
// A nil call leaves params unset, even if r names a tool. Before running the
// script, fill in the expected tool result and any missing call, and set
// MCP_SERVER to the test server executable. The runner supports isolated
// tool calls. Calls that depend on client callbacks need a test client
// that implements those callbacks.
func WriteFixture(w io.Writer, r Record, call *mcp.CallToolParamsRaw) error {
	fixture := map[string]any{
		"protocolVersion": r.ProtocolVersion,
		"clientInfo":      mcp.Implementation{Name: r.ClientName, Version: r.ClientVersion},
		"params":          call,
		"expected":        nil,
	}
	if call != nil {
		if info, ok := call.Meta[mcp.MetaKeyClientInfo]; ok {
			fixture["clientInfo"] = info
		}
		if caps, ok := call.Meta[mcp.MetaKeyClientCapabilities]; ok {
			fixture["clientCapabilities"] = caps
		}
	}
	recordJSON, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("encode feedback: %w", err)
	}
	fixtureJSON, err := json.MarshalIndent(fixture, "", "  ")
	if err != nil {
		return fmt.Errorf("encode fixture: %w", err)
	}
	const script = "# Fill in the expected result and any missing call in fixture.json.\n" +
		"# Set MCP_SERVER to the test server executable.\n" +
		"exec mcpfixture check fixture.json -- $MCP_SERVER\n"
	archive := txtar.Archive{
		Comment: []byte(script),
		Files: []txtar.File{
			{Name: "feedback.json", Data: recordJSON},
			{Name: "fixture.json", Data: fixtureJSON},
		},
	}
	if _, err := w.Write(txtar.Format(&archive)); err != nil {
		return fmt.Errorf("write fixture: %w", err)
	}
	return nil
}
