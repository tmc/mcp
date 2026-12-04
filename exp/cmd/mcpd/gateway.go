package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tmc/mcp/mcptrace"
)

type gatewayServer struct {
	Command  string   `json:"command,omitempty"`
	Args     []string `json:"args,omitempty"`
	URL      string   `json:"url,omitempty"`
	tokenEnv string   // gateway credential to omit from the command environment
}

// Names appear both in URL path segments and before the "__" namespace separator.
var gatewayName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

func readGatewayConfig(path string) (map[string]gatewayServer, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var config struct {
		Servers map[string]gatewayServer `json:"servers"`
	}
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err := d.Decode(&config); err != nil {
		return nil, fmt.Errorf("decode gateway config: %w", err)
	}
	if err := d.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, fmt.Errorf("unexpected data after gateway config")
	}
	if len(config.Servers) == 0 {
		return nil, fmt.Errorf("gateway config requires at least one server")
	}
	for name, server := range config.Servers {
		if !gatewayName.MatchString(name) || strings.Contains(name, "__") || strings.HasSuffix(name, "_") {
			return nil, fmt.Errorf("invalid gateway server name %q", name)
		}
		if (server.Command == "") == (server.URL == "") {
			return nil, fmt.Errorf("server %q requires exactly one of command and url", name)
		}
		if server.URL != "" {
			u, err := url.Parse(server.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.Fragment != "" {
				return nil, fmt.Errorf("server %q requires an absolute HTTP or HTTPS URL without a fragment", name)
			}
			if len(server.Args) != 0 {
				return nil, fmt.Errorf("server %q specifies args without a command", name)
			}
		}
	}
	return config.Servers, nil
}

func newGateway(ctx context.Context, servers map[string]gatewayServer, interval time.Duration, logger *slog.Logger, trace *mcptrace.Writer) (http.Handler, func()) {
	ctx, cancel := context.WithCancel(ctx)
	mux := http.NewServeMux()
	var backends []*gatewayBackend
	var closeStdio []func()
	route := func(path string, h http.Handler) {
		if trace != nil {
			h = mcptrace.Handler(h, trace)
		}
		mux.Handle(path, h)
	}
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		cfg := servers[name]
		b := newGatewayBackend(ctx, name, cfg, interval)
		backends = append(backends, b)
		var direct http.Handler
		if cfg.URL != "" {
			direct = directHTTP(cfg.URL)
		} else {
			h, close := directStdio(ctx, cfg)
			direct = h
			closeStdio = append(closeStdio, close)
		}
		route("/mcp/"+name, logDirect(direct, logger))
	}
	route("/mcp", gatewayMCP(backends, logger))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		status := make(map[string]string, len(backends))
		for _, b := range backends {
			status[b.name] = "unhealthy"
			if b.healthy() {
				status[b.name] = "healthy"
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]map[string]string{"servers": status})
	})
	return gatewayRequests(mux), func() {
		cancel()
		for _, close := range closeStdio {
			close()
		}
		for _, b := range backends {
			b.Close()
		}
	}
}

// Apply the same listener and body checks to routes served by a relay as
// to routes served by the SDK. LocalAddr is the actual destination of each
// connection, even when mcpd listens on a wildcard address.
func gatewayRequests(next http.Handler) http.Handler {
	protection := http.NewCrossOriginProtection()
	return protection.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local, _ := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
		if local != nil && local.IP.IsLoopback() {
			host := (&url.URL{Host: r.Host}).Hostname()
			if !net.ParseIP(host).IsLoopback() && !strings.EqualFold(host, "localhost") {
				http.Error(w, "invalid host", http.StatusForbidden)
				return
			}
		}
		// A GET can open an MCP event stream. Check its Origin as well as
		// the state-changing methods covered by CrossOriginProtection.
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || !strings.EqualFold(u.Host, r.Host) {
				http.Error(w, "invalid origin", http.StatusForbidden)
				return
			}
		}
		if r.ContentLength > mcp.DefaultMaxRequestBodyBytes {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, mcp.DefaultMaxRequestBodyBytes)
		}
		next.ServeHTTP(w, r)
	}))
}

// addr is the address of the bound TCP listener, including its port.
// The second result names the environment variable holding the gateway credential.
func gatewayAuth(next http.Handler, addr, tokenFile, tokenEnv string, noAuth bool) (http.Handler, string, error) {
	if noAuth {
		if tokenFile != "" || tokenEnv != "" {
			return nil, "", fmt.Errorf("-no-auth conflicts with -token-file and -token-env")
		}
		return next, "", nil
	}
	if tokenFile != "" && tokenEnv != "" {
		return nil, "", fmt.Errorf("choose one of -token-file and -token-env")
	}
	var token string
	switch {
	case tokenFile != "":
		data, err := os.ReadFile(tokenFile)
		if err != nil {
			return nil, "", fmt.Errorf("read token file: %w", err)
		}
		token = strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	case tokenEnv != "":
		token = os.Getenv(tokenEnv)
	default:
		var set bool
		tokenEnv = "MCPD_TOKEN"
		token, set = os.LookupEnv(tokenEnv)
		if !set {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, "", fmt.Errorf("parse listener address: %w", err)
			}
			if net.ParseIP(host).IsLoopback() {
				return next, "", nil
			}
			return nil, "", fmt.Errorf("a gateway bearer token is required on %s; set MCPD_TOKEN or use -token-file", addr)
		}
	}
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, "", fmt.Errorf("gateway bearer token is empty or contains whitespace")
	}
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := r.Header.Values("Authorization")
		if len(headers) == 1 {
			scheme, value, ok := strings.Cut(headers[0], " ")
			if ok && strings.EqualFold(scheme, "Bearer") {
				got := sha256.Sum256([]byte(strings.TrimLeft(value, " ")))
				if subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
					next.ServeHTTP(w, r)
					return
				}
			}
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="mcpd"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}), tokenEnv, nil
}

func runGateway(ctx context.Context) error {
	if *healthInterval <= 0 {
		return fmt.Errorf("-health-interval must be positive")
	}
	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	servers, err := readGatewayConfig(*gatewayFile)
	if err != nil {
		return err
	}
	addr := *httpAddr
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for gateway: %w", err)
	}
	defer ln.Close()

	// Check access before starting backend processes or creating a trace.
	root := http.NewServeMux()
	handler, secretEnv, err := gatewayAuth(root, ln.Addr().String(), *tokenFile, *tokenEnv, *noAuth)
	if err != nil {
		return err
	}
	for name, server := range servers {
		server.tokenEnv = secretEnv
		servers[name] = server
	}
	var trace *mcptrace.Writer
	if *logFile != "" {
		if err := os.MkdirAll(filepath.Dir(*logFile), 0755); err != nil {
			return fmt.Errorf("create gateway trace directory: %w", err)
		}
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return fmt.Errorf("open gateway trace: %w", err)
		}
		defer f.Close()
		if _, err := io.WriteString(f, "# mcptrace:v1\n"); err != nil {
			return fmt.Errorf("write gateway trace header: %w", err)
		}
		trace = mcptrace.NewWriter(f)
	}
	h, closeGateway := newGateway(ctx, servers, *healthInterval, slog.Default(), trace)
	defer closeGateway()
	root.Handle("/", h)
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	slog.Info("gateway listening", "addr", ln.Addr().String())
	fmt.Printf("http://%s/mcp\n", ln.Addr())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			srv.Close()
			return err
		}
		err := <-done
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
