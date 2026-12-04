// Command mcpd manages and provides network access to MCP-compliant server commands
// that communicate over stdin/stdout.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/tmc/mcp/exp/cmd/mcpd/config"
	"github.com/tmc/mcp/exp/cmd/mcpd/daemon"
	"github.com/tmc/mcp/exp/cmd/mcpd/transport"
)

// Version information
const (
	Version = "0.1.0"
)

// Command line flags
var (
	// Server management
	serverMode = flag.String("mode", "once", "Server lifecycle mode: once (default), per-connection")

	// Network options
	socketPath = flag.String("socket", "", "Unix domain socket path (default: auto-generated)")
	tcpAddr    = flag.String("tcp", "", "TCP address to listen on (e.g., :8080)")

	// Gateway options
	gatewayFile    = flag.String("gateway", "", "Serve a Streamable HTTP gateway using this JSON configuration file")
	tokenFile      = flag.String("token-file", "", "Read the gateway bearer token from this file")
	tokenEnv       = flag.String("token-env", "", "Read the gateway bearer token from this environment variable (default: MCPD_TOKEN if set)")
	noAuth         = flag.Bool("no-auth", false, "Allow unauthenticated gateway access on any listener")
	healthInterval = flag.Duration("health-interval", 10*time.Second, "Interval between gateway backend health checks")

	// Streaming options
	httpAddr      = flag.String("http", "", "HTTP listen address for streaming endpoints or the gateway (gateway default: 127.0.0.1:8080)")
	enableSSE     = flag.Bool("enable-sse", false, "Enable Server-Sent Events endpoint (/sse)")
	enableWS      = flag.Bool("enable-ws", false, "Enable WebSocket support (/ws) - experimental")
	enableStream  = flag.Bool("enable-stream", false, "Enable HTTP streaming endpoint (/stream)")
	streamTimeout = flag.Duration("stream-timeout", 1*time.Hour, "Timeout for streaming connections")

	// Logging options
	logFile   = flag.String("log-file", "", "MCP trace file path (.mcp format)")
	serverLog = flag.String("server-log", "", "Log file for server stdout/stderr (default: stderr)")
	verbose   = flag.Bool("v", false, "Enable verbose logging")

	// Process management
	pidFile       = flag.String("pid-file", "", "Path to write PID file")
	serverPidFile = flag.String("server-pid-file", "", "Path to write server process PID file")
	timeout       = flag.Duration("timeout", 0, "Auto-terminate after specified duration (for testing)")

	// Interactive mode
	interactive = flag.Bool("i", false, "Run in interactive mode, handling prompts via TTY")
	noTTYPrompt = flag.Bool("no-tty-prompt", false, "Disable TTY prompting in interactive mode")

	// Authentication options
	oauthProvider = flag.String("oauth-provider", "local", "OAuth provider: github, custom, local")

	// Local authentication options
)

func main() {
	// Parse flags and separate server command
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [flags] -- <server_command> [server_args...]\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "       %s -gateway file [flags]\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Flags:\n")
		flag.PrintDefaults()
	}

	// Find -- separator
	args := os.Args[1:]
	separatorIdx := -1
	for i, arg := range args {
		if arg == "--" {
			separatorIdx = i
			break
		}
	}

	var cmdArgs []string
	if separatorIdx >= 0 {
		// Args before -- are flags, after are command and its args
		flag.CommandLine.Parse(args[:separatorIdx])
		cmdArgs = args[separatorIdx+1:]
	} else {
		// No --, all are flags
		flag.Parse()
		cmdArgs = flag.Args()
	}

	switch *oauthProvider {
	case "local", "github", "custom":
	default:
		log.Fatalf("unsupported OAuth provider: %s", *oauthProvider)
	}

	// Make sure we have a server command
	if *gatewayFile != "" && len(cmdArgs) != 0 {
		log.Fatal("gateway server commands belong in the configuration file")
	}
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "token-file", "token-env", "no-auth":
			if *gatewayFile == "" {
				log.Fatalf("-%s requires -gateway", f.Name)
			}
			if f.Value.String() == "" {
				log.Fatalf("-%s requires a value", f.Name)
			}
		}
	})
	if *gatewayFile == "" && len(cmdArgs) == 0 {
		fmt.Fprintf(os.Stderr, "Error: server command is required\n\n")
		flag.Usage()
		os.Exit(1)
	}

	// Configure logging
	setupLogging()

	// Create a cancellable context for graceful shutdown on signals
	ctx, cancel := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGHUP)
	defer cancel()

	if *gatewayFile != "" {
		if err := runGateway(ctx); err != nil {
			log.Fatal(err)
		}
		return
	}

	// Create a shared struct for storing prompt handler reference
	// This is needed because the prompt handler is created later in daemon initialization
	// but we need to access it from the signal handlers
	type signalHandlerState struct {
		promptHandler *transport.InteractivePromptHandler
		mu            sync.Mutex
	}
	sigHandlerState := &signalHandlerState{}

	// Set up additional signal handling for terminal signals if in interactive mode
	if *interactive {
		termSignals := make(chan os.Signal, 1)

		// Handle terminal-specific signals
		signal.Notify(termSignals,
			syscall.SIGWINCH, // Window size change
			syscall.SIGTSTP,  // Ctrl+Z (suspend)
			syscall.SIGCONT,  // Continue after suspension
			syscall.SIGTTIN,  // Terminal read from background
			syscall.SIGTTOU)  // Terminal write from background

		go func() {
			for sig := range termSignals {
				sigHandlerState.mu.Lock()
				promptHandler := sigHandlerState.promptHandler
				sigHandlerState.mu.Unlock()

				switch sig {
				case syscall.SIGWINCH:
					// Terminal window size changed
					slog.Debug("Terminal window size changed (SIGWINCH)")
					if promptHandler != nil {
						promptHandler.HandleResize()
					}

				case syscall.SIGTSTP:
					// Terminal suspend (Ctrl+Z)
					slog.Debug("Terminal suspend requested (SIGTSTP)")

					// Prepare terminal for suspension if we have a prompt handler
					if promptHandler != nil {
						promptHandler.HandleSuspend()
					}

					// Re-send the signal to ourself to actually suspend
					// But first unblock the signal
					signal.Stop(termSignals)
					syscall.Kill(os.Getpid(), syscall.SIGTSTP)
					signal.Notify(termSignals, syscall.SIGTSTP)

				case syscall.SIGCONT:
					// Continue after suspension
					slog.Debug("Terminal continuing after suspension (SIGCONT)")

					// Restore terminal state that was saved before suspension
					if promptHandler != nil {
						promptHandler.HandleResume()
					}

				case syscall.SIGTTIN, syscall.SIGTTOU:
					// Terminal I/O from background process
					slog.Debug("Terminal I/O from background (SIGTTIN/SIGTTOU)")
				}
			}
		}()

		// Clean up this signal handler when the context is done
		go func() {
			<-ctx.Done()
			signal.Stop(termSignals)
			close(termSignals)
		}()
	}

	// Write PID file if requested
	if *pidFile != "" {
		writePidFile(*pidFile)
		defer os.Remove(*pidFile)
	}

	// Create configuration
	cfg := config.New()
	cfg.SetServerCommand(cmdArgs[0], cmdArgs[1:])

	// Set server mode
	if err := cfg.SetMode(*serverMode); err != nil {
		log.Fatalf("Invalid server mode: %v", err)
	}

	// Set listen address
	if err := cfg.SetListenAddr(*tcpAddr, *socketPath); err != nil {
		log.Fatalf("Failed to set listen address: %v", err)
	}

	// Set other options
	cfg.SetTraceFile(*logFile).
		SetServerLogFile(*serverLog).
		SetPidFile(*pidFile).
		SetServerPidFile(*serverPidFile).
		SetVerbose(*verbose).
		SetTimeout(*timeout).
		SetInteractive(*interactive).
		SetNoTTYPrompt(*noTTYPrompt)

	// Set streaming options if HTTP address is provided
	if *httpAddr != "" {
		cfg.SetHTTPAddr(*httpAddr).
			SetStreamingOptions(*enableSSE, *enableWS, *enableStream).
			SetStreamTimeout(*streamTimeout)
	}

	// Create the daemon
	d, err := daemon.New(cfg)
	if err != nil {
		log.Fatalf("Failed to create daemon: %v", err)
	}

	// Set up prompt handler callback if in interactive mode
	if *interactive {
		d.WithPromptHandlerCallback(func(handler *transport.InteractivePromptHandler) {
			// Store the prompt handler in the shared state for signal handlers
			sigHandlerState.mu.Lock()
			sigHandlerState.promptHandler = handler
			sigHandlerState.mu.Unlock()

			if *verbose {
				slog.Info("Signal handler connected to prompt handler")
			}
		})
	}

	// Start the daemon
	if err := d.Start(ctx); err != nil {
		if err != context.Canceled {
			log.Fatalf("Daemon error: %v", err)
		}

		log.Println("Daemon stopped due to context cancellation")
	}

	// Stop the daemon
	if err := d.Stop(); err != nil {
		log.Printf("Error stopping daemon: %v", err)
	}
}

// setupLogging configures the logger
func setupLogging() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	// Configure structured logging
	logOpts := &slog.HandlerOptions{
		Level:     slog.LevelInfo,
		AddSource: true,
	}

	if *verbose {
		logOpts.Level = slog.LevelDebug
	}

	handler := slog.NewTextHandler(os.Stderr, logOpts)
	slog.SetDefault(slog.New(handler))

	slog.Info("mcpd starting", "version", Version)
}

// writePidFile writes the current process ID to the specified file
func writePidFile(path string) {
	pid := os.Getpid()

	// Ensure directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		log.Fatalf("Failed to create PID file directory: %v", err)
	}

	// Write PID to file
	if err := os.WriteFile(path, []byte(fmt.Sprintf("%d\n", pid)), 0644); err != nil {
		log.Fatalf("Failed to write PID file: %v", err)
	}

	log.Printf("Wrote PID %d to %s", pid, path)
}
