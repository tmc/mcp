# Changelog

## v0.1.0 (2026-12-19)

This repository provides development tools built on the official Go MCP SDK
(`github.com/modelcontextprotocol/go-sdk` v1.9.1).

- Record and inspect MCP conversations with `mcptrace` and `mcpinspect`.
- Capture tool API baselines and compare supported schemas with `mcpapi`.
- Check direct low-level tool registrations with `mcpvet`.
- Connect SDK peers in tests with `mcptest`.
- Convert recorded calls and catalog prerequisites into editable regression
  fixtures with `mcpfixture`.
- Extract tool arguments into fuzz seeds with `mcpcorpus`.
- Compare correlated calls with `mcpdiff -calls`.
- Record server feedback and write regression fixtures with `mcpfeedback`, and
  summarize and deduplicate feedback reports with `cmd/mcpfeedback`.
- Log SDK method traffic, with JSON-RPC request IDs, with `mcpmiddleware`,
  sharing method logging with transport proxies.
- Record any SDK transport, including in-memory ones, with
  `mcptrace.Transport`.
- Record the `Mcp-*` HTTP headers of protocol version 2026-07-28 with each
  traced message, and report headers that disagree with the message body.
- Follow multi round-trip calls (`input_required` results and their retries)
  in `mcptrace.Conversation` and `mcpinspect`.
- Run MCP script tests with `mcpscripttest`, draining command output
  concurrently to avoid replay hangs.
- Serve multiple MCP backends over Streamable HTTP and fix legacy socket
  forwarding in `exp/cmd/mcpd`.
- Update `go.mod` and `examples/go.mod` dependencies to
  `modelcontextprotocol/go-sdk` v1.9.1 and current `golang.org/x/*` releases,
  fix `staticcheck` HTTP status constant findings in `exp/cmd/mcpd`, and
  remove unreachable internal and experimental code.

See [examples](examples/README.md) for recording and regression workflows.
Experimental commands and packages under `exp` may change without notice.
