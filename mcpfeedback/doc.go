// Package mcpfeedback collects bug reports and suggested improvements for an
// MCP server. Register send_feedback with [AddTool] before serving clients.
// Use [FileSink] to append records to a JSON Lines file or [MemorySink] to
// keep them in memory.
//
// Feedback is untrusted text. The tool asks callers to omit personal
// information, strips control characters, and rejects bodies over 4096 bytes.
package mcpfeedback
