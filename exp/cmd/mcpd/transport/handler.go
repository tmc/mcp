package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// HandleConnection forwards one client to a dedicated server. If serverIn is a
// closer, a client half-close also closes the server's stdin. After the last
// reply, the server has three idle seconds to finish writing and exit.
func (t *Listener) HandleConnection(ctx context.Context, conn net.Conn, serverIn io.Writer, serverOut io.Reader) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stdin, _ := serverIn.(io.Closer)
	t.forwardClient(ctx, conn, serverIn, serverOutput(ctx, serverOut), stdin)
}

// Forward returns a function that attaches clients to a shared server, one at
// a time. The server keeps its stdin and stdout across connections. The caller
// must interrupt blocked server I/O when ctx is canceled.
func (t *Listener) Forward(ctx context.Context, serverIn io.Writer, serverOut io.Reader) func(net.Conn) {
	output := serverOutput(ctx, serverOut)
	var mu sync.Mutex
	return func(conn net.Conn) {
		mu.Lock()
		defer mu.Unlock()
		t.forwardClient(ctx, conn, serverIn, output, nil)
	}
}

func serverOutput(ctx context.Context, serverOut io.Reader) <-chan []byte {
	output := make(chan []byte)
	go func() {
		defer close(output)
		err := readLines(serverOut, func(line []byte) error {
			select {
			case output <- line:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		if err != io.EOF && ctx.Err() == nil {
			slog.Error("Read from server", "error", err)
		}
	}()

	return output
}

// readLines preserves each line on the wire, including a final unterminated line.
func readLines(r io.Reader, send func([]byte) error) error {
	b := bufio.NewReader(r)
	for {
		line, err := b.ReadBytes('\n')
		if len(line) > 0 {
			if err := send(line); err != nil {
				return err
			}
		}
		if err != nil {
			return err
		}
	}
}

func (t *Listener) forwardClient(ctx context.Context, conn net.Conn, serverIn io.Writer, output <-chan []byte, closeStdin io.Closer) {
	defer t.RemoveConnection(conn)
	defer conn.Close()
	if ctx.Err() != nil {
		return
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	calls := &pendingCalls{client: make(map[jsonrpc.ID]bool), server: make(map[jsonrpc.ID]bool)}
	var writeMu sync.Mutex // Client messages and local prompt responses share stdin.
	send := func(line []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		calls.record(line, true)
		if t.TraceLogger != nil {
			if err := t.TraceLogger.LogClientToServer(line); err != nil {
				slog.Error("Log client message", "error", err)
			}
		}
		_, err := serverIn.Write(line)
		return err
	}

	input := make(chan error, 1)
	go func() {
		// Socket EOF and reset both end client input. A failed pipe write, on
		// the other hand, leaves a request for which no reply can arrive.
		var writeErr error
		readLines(conn, func(line []byte) error {
			writeErr = send(line)
			return writeErr
		})
		input <- writeErr
	}()
	defer func() {
		conn.Close()
		if input != nil {
			if closeStdin != nil {
				closeStdin.Close()
			}
			<-input
		}
	}()

	disconnected := false
	for {
		var idle <-chan time.Time
		if input == nil {
			// All the client's writes have reached the server. If a shared
			// server is waiting for a callback, it can now only get an error.
			if closeStdin == nil {
				if err := calls.rejectCallbacks(send); err != nil {
					slog.Debug("Answer abandoned callback", "error", err)
					return
				}
			}
			if calls.clientDone() {
				if closeStdin == nil {
					return
				}
				// Give the child a chance to flush notifications and close stdout.
				// Reap a child that ignores stdin EOF and stops making progress.
				idle = time.After(3 * time.Second)
			}
		}
		select {
		case <-idle:
			return
		case <-ctx.Done():
			return

		case err := <-input:
			input = nil
			if closeStdin != nil {
				closeStdin.Close()
			}
			if err != nil {
				if ctx.Err() == nil {
					slog.Debug("Write to server", "error", err)
				}
				return
			}
		case line, ok := <-output:
			if !ok {
				return
			}
			if t.TraceLogger != nil {
				if err := t.TraceLogger.LogServerToClient(line); err != nil {
					slog.Error("Log server message", "error", err)
				}
			}
			if t.PromptHandler != nil && t.PromptHandler.IsInteractive() {
				msg, _ := jsonrpc.DecodeMessage(line)
				if r, ok := msg.(*jsonrpc.Request); ok && r.Method == "interactive/promptUser" {
					response, err := t.PromptHandler.HandleAndGenerateResponse(line)
					if err == nil {
						err = send(append(response, '\n'))
					}
					if err != nil {
						slog.Error("Answer interactive prompt", "error", err)
					}
					continue
				}
			}
			calls.record(line, false)
			if !disconnected {
				if _, err := conn.Write(line); err != nil {
					if closeStdin != nil {
						return
					}
					disconnected = true
					conn.Close()
				}
			}
		}
	}
}

// Each side may use the same ID for a different call.
type pendingCalls struct {
	mu     sync.Mutex
	client map[jsonrpc.ID]bool
	server map[jsonrpc.ID]bool
}

func (p *pendingCalls) clientDone() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.client) == 0
}

func (p *pendingCalls) record(line []byte, fromClient bool) {
	line = bytes.TrimSpace(line)
	frames := []json.RawMessage{line}
	if len(line) > 0 && line[0] == '[' {
		if json.Unmarshal(line, &frames) != nil {
			return
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	requests, replies := p.client, p.server
	if !fromClient {
		requests, replies = p.server, p.client
	}
	for _, frame := range frames {
		msg, _ := jsonrpc.DecodeMessage(frame)
		switch m := msg.(type) {
		case *jsonrpc.Request:
			if m.IsCall() {
				requests[m.ID] = true
			}
		case *jsonrpc.Response:
			delete(replies, m.ID)
		}
	}
}

// rejectCallbacks runs after the input goroutine finishes. Sending each error
// records the response and removes its ID from the server's outstanding calls.
func (p *pendingCalls) rejectCallbacks(send func([]byte) error) error {
	for id := range p.server {
		line, err := jsonrpc.EncodeMessage(&jsonrpc.Response{
			ID:    id,
			Error: &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "client disconnected"},
		})
		if err != nil {
			return err
		}
		if err := send(append(line, '\n')); err != nil {
			return err
		}
	}
	return nil
}
