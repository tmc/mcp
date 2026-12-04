// Package daemon implements the mcpd daemon.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"

	"github.com/tmc/mcp/exp/cmd/mcpd/config"
	"github.com/tmc/mcp/exp/cmd/mcpd/manager"
	"github.com/tmc/mcp/exp/cmd/mcpd/transport"
)

// Daemon is the main daemon that manages server processes and connections
type Daemon struct {
	Config        *config.Config
	ServerManager *manager.ServerManager
	Listener      *transport.Listener

	// Optional streaming transport
	StreamTransport *transport.StreamingTransport

	traceFile             *os.File
	wg                    sync.WaitGroup
	promptHandlerCallback func(handler *transport.InteractivePromptHandler)
}

// New creates a new daemon with the given configuration
func New(cfg *config.Config) (*Daemon, error) {
	// Validate configuration
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	d := &Daemon{
		Config: cfg,
	}

	return d, nil
}

// WithPromptHandlerCallback sets a callback for when the prompt handler is created
func (d *Daemon) WithPromptHandlerCallback(callback func(handler *transport.InteractivePromptHandler)) *Daemon {
	d.promptHandlerCallback = callback
	return d
}

// Start starts the daemon
func (d *Daemon) Start(ctx context.Context) error {
	// Set up tracing if requested
	if d.Config.TraceFile != "" {
		if err := d.setupTracing(); err != nil {
			return fmt.Errorf("failed to set up tracing: %w", err)
		}
	}

	// Set up server manager
	d.ServerManager = manager.New(
		d.Config.ServerCommand,
		d.Config.ServerArgs,
		manager.ProcessMode(d.Config.Mode),
	)

	// Configure server manager
	d.ServerManager.WithPidFile(d.Config.ServerPidFile)
	d.ServerManager.WithLogFile(d.Config.ServerLogFile)

	// Create listener
	var err error
	d.Listener, err = transport.NewListener(d.Config.ListenAddr)
	if err != nil {
		return fmt.Errorf("failed to create listener: %w", err)
	}

	// Set up trace logger if tracing is enabled
	if d.traceFile != nil {
		traceLogger := transport.NewTraceLogger(d.traceFile)
		d.Listener.WithTraceLogger(traceLogger)
	}

	// Set up interactive prompt handler if enabled
	if d.Config.Interactive {
		promptHandler := transport.NewInteractivePromptHandler(!d.Config.NoTTYPrompt)
		d.Listener.WithPromptHandler(promptHandler)

		// Invoke callback if registered
		if d.promptHandlerCallback != nil {
			d.promptHandlerCallback(promptHandler)
		}

		if d.Config.Verbose {
			if promptHandler.IsInteractive() {
				slog.Info("Interactive prompt handling enabled")
			} else {
				slog.Info("Interactive mode enabled but no TTY available for prompting")
			}
		}
	}

	// Set up streaming transport if HTTP address is provided
	if d.Config.HTTPAddr != "" {
		// Create streaming transport using the base listener
		d.StreamTransport = transport.NewStreamingTransport(d.Listener, d.Config.HTTPAddr)

		// Enable requested streaming features
		if d.Config.EnableSSE {
			d.StreamTransport.EnableSSE()
		}

		if d.Config.EnableWS {
			d.StreamTransport.EnableWebSockets()
		}

		if d.Config.EnableStream {
			d.StreamTransport.EnableHTTPStreaming()
		}

		// Set timeout for streaming connections
		if d.Config.StreamTimeout > 0 {
			d.StreamTransport.SetStreamTimeout(d.Config.StreamTimeout)
		}

		// Start the streaming transport
		if err := d.StreamTransport.Start(ctx); err != nil {
			return fmt.Errorf("failed to start streaming transport: %w", err)
		}

		slog.Info("Streaming enabled",
			"http_addr", d.Config.HTTPAddr,
			"sse", d.Config.EnableSSE,
			"websocket", d.Config.EnableWS,
			"http_stream", d.Config.EnableStream,
		)
	} else {
		// Start listening on the regular listener
		if err := d.Listener.Listen(); err != nil {
			return fmt.Errorf("failed to start listener: %w", err)
		}
	}

	slog.Info("Daemon started",
		"listen_addr", d.Config.ListenAddr,
		"server_command", d.Config.ServerCommand,
		"mode", d.Config.Mode,
		"interactive", d.Config.Interactive,
	)

	// Print listener address to stdout for discovery
	discoveryAddr, err := d.Config.GetSocketPathForDiscovery()
	if err != nil {
		slog.Error("Failed to get discovery address", "error", err)
	} else {
		fmt.Println(discoveryAddr)
	}

	if d.Config.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d.Config.Timeout)
		defer cancel()
	}
	return d.acceptConnections(ctx)
}

// setupTracing sets up the trace file
func (d *Daemon) setupTracing() error {
	// Ensure directory exists
	traceDir := filepath.Dir(d.Config.TraceFile)
	if err := os.MkdirAll(traceDir, 0755); err != nil {
		return fmt.Errorf("failed to create trace directory: %w", err)
	}

	// Open trace file
	var err error
	d.traceFile, err = os.OpenFile(d.Config.TraceFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return fmt.Errorf("failed to open trace file: %w", err)
	}

	// Write trace header
	if _, err := d.traceFile.WriteString("# mcptrace:v1\n"); err != nil {
		return fmt.Errorf("failed to write trace header: %w", err)
	}

	slog.Info("Tracing enabled", "file", d.Config.TraceFile)
	return nil
}

// acceptConnections serves the shared stdio stream serially or starts a
// dedicated child for each accepted connection.
func (d *Daemon) acceptConnections(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { d.Listener.Close() })
	defer stop()

	var shared func(net.Conn)
	if d.Config.Mode == config.ModeSingle {
		const id = "shared"
		stdin, stdout, err := d.startServer(ctx, id)
		if err != nil {
			return fmt.Errorf("start shared server: %w", err)
		}
		shared = d.Listener.Forward(ctx, stdin, stdout)
		go func() {
			if err := d.ServerManager.WaitServer(id); err != nil && ctx.Err() == nil {
				slog.Error("Shared server exited", "error", err)
			}
			// Wake Accept while allowing the active client to drain final stdout.
			d.Listener.StopAccepting()
		}()
	}

	for n := 1; ; n++ {
		conn, err := d.Listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept connection: %w", err)
		}
		if shared != nil {
			shared(conn)
			continue
		}

		id := fmt.Sprintf("conn-%d", n)
		stdin, stdout, err := d.startServer(ctx, id)
		if err != nil {
			slog.Error("Start server for connection", "id", id, "error", err)
			conn.Close()
			d.Listener.RemoveConnection(conn)
			continue
		}
		d.wg.Go(func() {
			defer d.ServerManager.StopServer(id)
			d.Listener.HandleConnection(ctx, conn, stdin, stdout)
		})
	}
}

func (d *Daemon) startServer(ctx context.Context, id string) (io.WriteCloser, io.ReadCloser, error) {
	if _, err := d.ServerManager.StartServer(ctx, id); err != nil {
		return nil, nil, err
	}
	return d.ServerManager.CreateServerSession(id)
}

// Stop stops the daemon
func (d *Daemon) Stop() error {
	// Close the streaming transport if it exists
	if d.StreamTransport != nil {
		if err := d.StreamTransport.Close(); err != nil {
			slog.Error("Failed to close streaming transport", "error", err)
		}
	} else if d.Listener != nil {
		// If we didn't use streaming transport, close the listener directly
		if err := d.Listener.Close(); err != nil {
			slog.Error("Failed to close listener", "error", err)
		}
	}

	// Stop all server processes
	if d.ServerManager != nil {
		d.ServerManager.StopAllServers()
	}

	// Wait for all connection handlers to complete
	d.wg.Wait()

	// Close trace file if open
	if d.traceFile != nil {
		if err := d.traceFile.Close(); err != nil {
			slog.Error("Failed to close trace file", "error", err)
		}
	}

	slog.Info("Daemon stopped")
	return nil
}
