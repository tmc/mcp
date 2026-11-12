// Package mcptrace reads, writes, and records MCP JSON-RPC traces.
//
// Each record has a direction, one JSON value, and an optional timestamp:
//
//	mcp-send {"jsonrpc":"2.0","id":1,"method":"ping"} # 1234567890.123
//
// Blank lines and lines beginning with # are ignored. Optional fields after
// the timestamp are preserved as metadata.
//
// There are two kinds of recorder. ReadCloser, WriteCloser, RoundTripper, and
// Handler record at byte boundaries: they see the JSON exactly as transmitted,
// and recognize server-sent events whose data lines contain JSON values.
// Transport wraps any SDK transport and records the messages its connections
// exchange, as the SDK encodes them.
package mcptrace
