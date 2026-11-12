package mcpmiddleware

import (
	"context"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Log returns middleware that records method names, JSON-RPC request IDs,
// elapsed time, and errors. The id attribute matches the id of the message in
// a trace of the same session; it is omitted for notifications and for
// requests the SDK originates itself. If logger is nil, slog.Default is used.
func Log(logger *slog.Logger) mcp.Middleware {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			start := time.Now()
			result, err := next(ctx, method, req)
			attrs := []slog.Attr{
				slog.String("method", method),
				slog.Duration("duration", time.Since(start)),
			}
			if req != nil {
				if id := req.GetID(); id.IsValid() {
					attrs = append(attrs, slog.Any("id", id.Raw()))
				}
			}
			if err != nil {
				attrs = append(attrs, slog.Any("error", err))
			}
			logger.LogAttrs(ctx, slog.LevelInfo, "mcp method", attrs...)
			return result, err
		}
	}
}
