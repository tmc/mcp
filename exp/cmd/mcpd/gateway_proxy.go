package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tmc/mcp/mcpmiddleware"
)

type gatewayRoute struct {
	backends []*gatewayBackend
}

func gatewayMCP(backends []*gatewayBackend, logger *slog.Logger) http.Handler {
	route := &gatewayRoute{backends: backends}
	server := mcp.NewServer(&mcp.Implementation{Name: "mcpd", Version: Version}, &mcp.ServerOptions{
		// The aggregate implements all three catalogs even while they are empty.
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{}, Prompts: &mcp.PromptCapabilities{}, Resources: &mcp.ResourceCapabilities{},
		},
	})
	if logger == nil {
		logger = slog.Default()
	}
	server.AddReceivingMiddleware(mcpmiddleware.Log(slog.New(gatewayLogHandler{logger.Handler()})), route.proxy)
	getServer := func(*http.Request) *mcp.Server { return server }
	legacy := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{
		SessionTimeout: 30 * time.Minute,
	})
	modern := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{
		Stateless: true, PropagateRequestCancellation: true,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("MCP-Protocol-Version") >= "2026-07-28" {
			modern.ServeHTTP(w, r)
		} else {
			legacy.ServeHTTP(w, r)
		}
	})
}

// Upstream errors can include an HTTP response body or rejected arguments.
// Keep the error code in the log and deliver the full error to the caller.
type gatewayLogHandler struct{ slog.Handler }

func (h gatewayLogHandler) Handle(ctx context.Context, record slog.Record) error {
	redacted := slog.NewRecord(record.Time, record.Level, record.Message, record.PC)
	record.Attrs(func(a slog.Attr) bool {
		if a.Key == "error" {
			var rpcErr *jsonrpc.Error
			if err, ok := a.Value.Any().(error); ok && errors.As(err, &rpcErr) {
				redacted.AddAttrs(slog.Int64("code", rpcErr.Code))
			}
			a = slog.String("error", "request failed")
		}
		redacted.AddAttrs(a)
		return true
	})
	return h.Handler.Handle(ctx, redacted)
}

func (r *gatewayRoute) proxy(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		switch method {
		case "tools/list", "prompts/list", "resources/list", "resources/templates/list":
			return r.list(ctx, method, req)
		case "tools/call", "prompts/get", "resources/read":
			return r.call(ctx, req)
		default:
			return next(ctx, method, req)
		}
	}
}

// Backend names are case-sensitive, so they belong in the URI path.
const gatewayURIPrefix = "mcp-gateway:///"

func gatewayURI(server, uri string) string {
	// An unescaped suffix preserves URI templates, query strings and fragments.
	return gatewayURIPrefix + server + "/" + uri
}

func (r *gatewayRoute) target(name string, uri bool) (*gatewayBackend, string, error) {
	var server, native string
	if uri {
		if rest, ok := strings.CutPrefix(name, gatewayURIPrefix); ok {
			server, native, _ = strings.Cut(rest, "/")
		}
	} else {
		server, native, _ = strings.Cut(name, "__")
	}
	if native != "" {
		for _, b := range r.backends {
			if b.name == server && b.healthy() {
				return b, native, nil
			}
		}
	}
	return nil, "", &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "unknown gateway target"}
}

func gatewayMeta(req mcp.Request) mcp.Meta {
	if !mcp.HasParams(req) {
		return nil
	}
	// The SDK supplies these fields for the negotiated upstream protocol.
	// Keeping downstream keys would break a connection negotiated down to
	// an older revision that did not use per-request capabilities.
	meta := maps.Clone(req.GetParams().GetMeta())
	delete(meta, mcp.MetaKeyProtocolVersion)
	delete(meta, mcp.MetaKeyClientInfo)
	delete(meta, mcp.MetaKeyClientCapabilities)
	return meta
}

func (r *gatewayRoute) call(ctx context.Context, req mcp.Request) (mcp.Result, error) {
	var name string
	var uri bool
	switch p := req.GetParams().(type) {
	case *mcp.CallToolParamsRaw:
		name = p.Name
	case *mcp.GetPromptParams:
		name = p.Name
	case *mcp.ReadResourceParams:
		name, uri = p.URI, true
	}
	b, native, err := r.target(name, uri)
	if err != nil {
		return nil, err
	}
	session, err := b.session(ctx, req)
	if err != nil {
		return nil, err
	}
	meta := gatewayMeta(req)
	switch p := req.GetParams().(type) {
	case *mcp.CallToolParamsRaw:
		args := &mcp.CallToolParams{Name: native, Meta: meta,
			InputResponses: p.InputResponses, RequestState: p.RequestState}
		if len(p.Arguments) != 0 {
			args.Arguments = p.Arguments
		}
		result, err := session.CallTool(ctx, args)
		if err == nil {
			for _, c := range result.Content {
				scopeContent(b.name, c)
			}
		}
		return result, err
	case *mcp.GetPromptParams:
		args := *p
		args.Name, args.Meta = native, meta
		result, err := session.GetPrompt(ctx, &args)
		if err == nil {
			for _, msg := range result.Messages {
				if msg != nil {
					scopeContent(b.name, msg.Content)
				}
			}
		}
		return result, err
	case *mcp.ReadResourceParams:
		args := *p
		args.URI, args.Meta = native, meta
		result, err := session.ReadResource(ctx, &args)
		if err != nil {
			return nil, err
		}
		// The SDK may have cached result by URI.
		out := *result
		out.Meta = maps.Clone(result.Meta)
		out.Contents = make([]*mcp.ResourceContents, 0, len(result.Contents))
		for _, c := range result.Contents {
			if c != nil {
				copy := *c
				copy.URI = gatewayURI(b.name, c.URI)
				out.Contents = append(out.Contents, &copy)
			}
		}
		return &out, nil
	}
	return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "unknown gateway method"}
}

// A link in a tool result or a prompt must be usable in a later resources/read.
func scopeContent(server string, c mcp.Content) {
	switch v := c.(type) {
	case *mcp.ResourceLink:
		v.Name = server + "__" + v.Name
		v.URI = gatewayURI(server, v.URI)
	case *mcp.EmbeddedResource:
		if v.Resource != nil {
			v.Resource.URI = gatewayURI(server, v.Resource.URI)
		}
	}
}

// list returns one page from each contributor. An aggregate cursor records
// only the backends that still have another page, with their own opaque cursors.
func (r *gatewayRoute) list(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
	var cursor string
	if mcp.HasParams(req) {
		switch p := req.GetParams().(type) {
		case *mcp.ListToolsParams:
			cursor = p.Cursor
		case *mcp.ListPromptsParams:
			cursor = p.Cursor
		case *mcp.ListResourcesParams:
			cursor = p.Cursor
		case *mcp.ListResourceTemplatesParams:
			cursor = p.Cursor
		}
	}
	var cursors map[string]string
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &cursors); err != nil || len(cursors) == 0 {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "invalid gateway cursor"}
		}
	}
	pages := make(map[string]string)
	catalog := gatewayCatalog{
		tools: []*mcp.Tool{}, prompts: []*mcp.Prompt{}, resources: []*mcp.Resource{}, templates: []*mcp.ResourceTemplate{},
	}
	for _, b := range r.backends {
		if !b.healthy() {
			continue
		}
		var start string
		if cursors != nil {
			var ok bool
			if start, ok = cursors[b.name]; !ok {
				continue
			}
		}
		session, err := b.session(ctx, req)
		if err == nil {
			more, err := catalog.page(ctx, session, method, gatewayMeta(req), start, b.name)
			if err == nil && more != "" {
				pages[b.name] = more
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	var more string
	if len(pages) > 0 {
		data, _ := json.Marshal(pages) // map[string]string always encodes
		more = string(data)
	}
	cache := mcp.Cacheable{CacheScope: "private"}
	switch method {
	case "tools/list":
		return &mcp.ListToolsResult{Tools: catalog.tools, NextCursor: more, Cacheable: cache}, nil
	case "prompts/list":
		return &mcp.ListPromptsResult{Prompts: catalog.prompts, NextCursor: more, Cacheable: cache}, nil
	case "resources/list":
		return &mcp.ListResourcesResult{Resources: catalog.resources, NextCursor: more, Cacheable: cache}, nil
	default:
		return &mcp.ListResourceTemplatesResult{ResourceTemplates: catalog.templates, NextCursor: more, Cacheable: cache}, nil
	}
}

type gatewayCatalog struct {
	tools     []*mcp.Tool
	prompts   []*mcp.Prompt
	resources []*mcp.Resource
	templates []*mcp.ResourceTemplate
}

func (c *gatewayCatalog) page(ctx context.Context, s *mcp.ClientSession, method string, meta mcp.Meta, cursor, server string) (string, error) {
	caps := s.InitializeResult().Capabilities
	if caps == nil {
		caps = new(mcp.ServerCapabilities)
	}
	switch method {
	case "tools/list":
		if caps.Tools == nil {
			break
		}
		p, err := s.ListTools(ctx, &mcp.ListToolsParams{Meta: meta, Cursor: cursor})
		if err != nil {
			return "", err
		}
		for _, t := range p.Tools {
			if t != nil {
				item := *t
				item.Name = server + "__" + t.Name
				c.tools = append(c.tools, &item)
			}
		}
		return p.NextCursor, nil
	case "prompts/list":
		if caps.Prompts == nil {
			break
		}
		p, err := s.ListPrompts(ctx, &mcp.ListPromptsParams{Meta: meta, Cursor: cursor})
		if err != nil {
			return "", err
		}
		for _, prompt := range p.Prompts {
			if prompt != nil {
				item := *prompt
				item.Name = server + "__" + prompt.Name
				c.prompts = append(c.prompts, &item)
			}
		}
		return p.NextCursor, nil
	case "resources/list":
		if caps.Resources == nil {
			break
		}
		p, err := s.ListResources(ctx, &mcp.ListResourcesParams{Meta: meta, Cursor: cursor})
		if err != nil {
			return "", err
		}
		for _, res := range p.Resources {
			if res != nil {
				item := *res
				item.Name, item.URI = server+"__"+res.Name, gatewayURI(server, res.URI)
				c.resources = append(c.resources, &item)
			}
		}
		return p.NextCursor, nil
	case "resources/templates/list":
		if caps.Resources == nil {
			break
		}
		p, err := s.ListResourceTemplates(ctx, &mcp.ListResourceTemplatesParams{Meta: meta, Cursor: cursor})
		if err != nil {
			return "", err
		}
		for _, tmpl := range p.ResourceTemplates {
			if tmpl != nil {
				item := *tmpl
				item.Name, item.URITemplate = server+"__"+tmpl.Name, gatewayURI(server, tmpl.URITemplate)
				c.templates = append(c.templates, &item)
			}
		}
		return p.NextCursor, nil
	}
	return "", nil
}
