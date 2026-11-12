# Changelog

## Unreleased

This repository provides development tools built on the official Go MCP SDK.

- Record and inspect MCP conversations with `mcptrace` and `mcpinspect`.
- Capture tool API baselines and compare supported schemas with `mcpapi`.
- Check direct low-level tool registrations with `mcpvet`.
- Connect SDK peers in tests with `mcptest`.
- Convert recorded calls and catalog prerequisites into editable regression
  fixtures with `mcpfixture`.
- Extract tool arguments into fuzz seeds with `mcpcorpus`.
- Compare correlated calls with `mcpdiff -calls`.
- Log SDK method traffic, with JSON-RPC request IDs, with `mcpmiddleware`.
- Record any SDK transport, including in-memory ones, with
  `mcptrace.Transport`.
- Record the `Mcp-*` HTTP headers of protocol version 2026-07-28 with each
  traced message, and report headers that disagree with the message body.
- Follow multi round-trip calls (`input_required` results and their retries)
  in `mcptrace.Conversation` and `mcpinspect`.
- Run MCP script tests with `mcpscripttest`.

See [examples](examples/README.md) for recording and regression workflows.
Experimental commands and packages under `exp` may change without notice.
