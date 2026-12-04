package main

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const gatewayConnectTimeout = 5 * time.Second

// Each backend owns a health probe and one upstream session for each
// downstream SDK session. The probe never carries a caller's capabilities.
type gatewayBackend struct {
	name string
	cfg  gatewayServer

	ctx     context.Context
	cancel  context.CancelFunc
	stopped chan struct{}

	mu         sync.Mutex
	caps       *mcp.ServerCapabilities
	generation uint64
	peers      map[*mcp.ServerSession]*gatewayPeer
	reaps      sync.WaitGroup
}

type gatewayPeer struct {
	mu         sync.Mutex
	up         *mcp.ClientSession
	generation uint64
}

func newGatewayBackend(ctx context.Context, name string, cfg gatewayServer, interval time.Duration) *gatewayBackend {
	ctx, cancel := context.WithCancel(ctx)
	b := &gatewayBackend{
		name:    name,
		cfg:     cfg,
		ctx:     ctx,
		cancel:  cancel,
		stopped: make(chan struct{}),
		peers:   make(map[*mcp.ServerSession]*gatewayPeer),
	}
	go b.run(interval)
	return b
}

func (b *gatewayBackend) healthy() bool {
	return b.capabilities() != nil
}

func (b *gatewayBackend) capabilities() *mcp.ServerCapabilities {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.caps
}

func (b *gatewayBackend) Close() {
	b.cancel()
	<-b.stopped
}

func (b *gatewayBackend) run(interval time.Duration) {
	defer close(b.stopped)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var probe *mcp.ClientSession
	var failed bool
	for b.ctx.Err() == nil {
		ctx, cancel := context.WithTimeout(b.ctx, gatewayConnectTimeout)
		var err error
		if probe == nil {
			// Prefer a ping-capable session. A modern-only peer removed ping
			// from its protocol, so negotiate again and use server/discover.
			probe, err = b.connect(ctx, nil, nil, nil, "2025-11-25")
			if err != nil && ctx.Err() == nil {
				probe, err = b.connect(ctx, nil, nil, nil, "")
			}
		}
		var caps *mcp.ServerCapabilities
		if err == nil {
			init := probe.InitializeResult()
			if init.ProtocolVersion >= "2026-07-28" {
				var res *mcp.DiscoverResult
				res, err = probe.Discover(ctx, nil)
				if err == nil {
					caps = res.Capabilities
				}
			} else {
				err = probe.Ping(ctx, nil)
				caps = init.Capabilities
			}
			if err == nil && caps == nil {
				caps = &mcp.ServerCapabilities{}
			}
		}
		cancel()
		if err != nil {
			caps = nil
		}
		b.mu.Lock()
		// After an outage the server may have forgotten every session ID.
		// Invalidate old sessions before publishing the successful probe.
		if failed && err == nil {
			b.generation++
		}
		failed = err != nil
		b.caps = caps
		b.mu.Unlock()
		if err != nil && probe != nil {
			probe.Close()
			probe = nil
		}
		select {
		case <-b.ctx.Done():
		case <-tick.C:
		}
	}

	if probe != nil {
		probe.Close()
	}
	b.mu.Lock()
	b.caps = nil
	var peers []*mcp.ServerSession
	for down := range b.peers {
		peers = append(peers, down)
	}
	b.mu.Unlock()
	for _, down := range peers {
		down.Close()
	}
	b.reaps.Wait()
}

// session returns the upstream session for this caller. The SDK gives legacy
// HTTP clients a persistent session and stateless requests a temporary one.
func (b *gatewayBackend) session(ctx context.Context, req mcp.Request) (*mcp.ClientSession, error) {
	down := req.GetSession().(*mcp.ServerSession)
	b.mu.Lock()
	if err := b.ctx.Err(); err != nil {
		b.mu.Unlock()
		return nil, err
	}
	p := b.peers[down]
	if p == nil {
		p = new(gatewayPeer)
		b.peers[down] = p
		b.reaps.Add(1)
		go b.reap(down, p)
	}
	b.mu.Unlock()

	p.mu.Lock()
	defer p.mu.Unlock()
	b.mu.Lock()
	generation := b.generation
	b.mu.Unlock()
	if p.up != nil {
		if p.generation == generation {
			return p.up, nil
		}
		// Let in-flight calls finish on the old session. New calls get a
		// fresh connection and never replay an operation after an error.
		go p.up.Close()
		p.up = nil
	}
	params := req.(interface {
		ProtocolVersion() string
		ClientInfo() *mcp.Implementation
		ClientCapabilities() *mcp.ClientCapabilities
	})
	// This connection outlives its first downstream POST. The SDK preserves
	// context values for callbacks, so inheriting that POST's routing ID
	// would direct future callbacks to a stream that has already closed.
	dialCtx, cancel := context.WithTimeout(context.Background(), gatewayConnectTimeout)
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	defer cancel()
	up, err := b.connect(dialCtx, down, params.ClientInfo(), params.ClientCapabilities(), params.ProtocolVersion())
	if err != nil {
		return nil, err
	}
	p.up = up
	p.generation = generation
	go func() {
		up.Wait()
		p.mu.Lock()
		if p.up == up {
			p.up = nil
		}
		p.mu.Unlock()
	}()
	return up, nil
}

// reap releases a client's subprocess or HTTP session when its downstream
// session closes, including when the HTTP handler expires an idle session.
func (b *gatewayBackend) reap(down *mcp.ServerSession, p *gatewayPeer) {
	defer b.reaps.Done()
	down.Wait()
	p.mu.Lock()
	up := p.up
	p.up = nil
	p.mu.Unlock()
	if up != nil {
		up.Close()
	}
	b.mu.Lock()
	delete(b.peers, down)
	b.mu.Unlock()
}

func (b *gatewayBackend) connect(ctx context.Context, down *mcp.ServerSession, info *mcp.Implementation, caps *mcp.ClientCapabilities, version string) (*mcp.ClientSession, error) {
	if info == nil {
		info = &mcp.Implementation{Name: "mcpd", Version: Version}
	}
	if caps == nil {
		caps = &mcp.ClientCapabilities{}
	}
	opts := &mcp.ClientOptions{
		Capabilities:   caps,
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	}
	if down != nil && caps.Sampling != nil {
		opts.CreateMessageWithToolsHandler = func(ctx context.Context, req *mcp.CreateMessageWithToolsRequest) (*mcp.CreateMessageWithToolsResult, error) {
			return down.CreateMessageWithTools(ctx, req.Params)
		}
	}
	if down != nil && caps.Elicitation != nil {
		opts.ElicitationHandler = func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return down.Elicit(ctx, req.Params)
		}
		opts.ElicitationCompleteHandler = func(ctx context.Context, req *mcp.ElicitationCompleteNotificationRequest) {
			down.NotifyElicitationComplete(ctx, req.Params)
		}
	}
	client := mcp.NewClient(info, opts)
	if down != nil && version < "2026-07-28" && (caps.RootsV2 != nil || caps.Elicitation != nil || caps.Sampling != nil) {
		relay := &gatewayCallbacks{slot: make(chan struct{}, 1), down: down, roots: caps.RootsV2 != nil}
		client.AddSendingMiddleware(relay.send)
		client.AddReceivingMiddleware(relay.receive)
	}
	client.AddSendingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			ctx, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(b.ctx, cancel)
			defer stop()
			defer cancel()
			return next(ctx, method, req)
		}
	})
	var transport mcp.Transport
	if b.cfg.URL != "" {
		transport = &mcp.StreamableClientTransport{Endpoint: b.cfg.URL, DisableStandaloneSSE: down == nil}
	} else {
		transport = b.cfg.stdioTransport(b.ctx)
	}
	return client.Connect(ctx, transport, &mcp.ClientSessionOptions{ProtocolVersion: version})
}

func (cfg gatewayServer) stdioTransport(lifetime context.Context) *mcp.CommandTransport {
	cmd := exec.CommandContext(lifetime, cfg.Command, cfg.Args...)
	if key := cfg.tokenEnv; key != "" {
		cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
			return strings.HasPrefix(entry, key+"=")
		})
	}
	return &mcp.CommandTransport{Command: cmd}
}

// Legacy server-initiated calls have no parent call ID. Run one upstream RPC
// at a time on a callback-capable connection so its callbacks can use the
// originating downstream POST stream even when the caller has no GET stream.
type gatewayCallbacks struct {
	slot  chan struct{}
	down  *mcp.ServerSession
	roots bool

	mu     sync.Mutex
	active context.Context
}

func (c *gatewayCallbacks) send(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		select {
		case c.slot <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		c.mu.Lock()
		c.active = ctx
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			c.active = nil
			c.mu.Unlock()
			<-c.slot
		}()
		return next(ctx, method, req)
	}
}

func (c *gatewayCallbacks) receive(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		c.mu.Lock()
		active := c.active
		c.mu.Unlock()
		if active != nil {
			route, cancel := context.WithCancel(active)
			stop := context.AfterFunc(ctx, cancel)
			defer cancel()
			defer stop()
			ctx = route
		}
		if r, ok := req.(*mcp.ListRootsRequest); ok && c.roots {
			return c.down.ListRoots(ctx, r.Params)
		}
		return next(ctx, method, req)
	}
}
