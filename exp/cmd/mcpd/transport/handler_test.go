package transport_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/tmc/mcp/exp/cmd/mcpd/transport"
)

func TestDedicatedSocketDrainsStdout(t *testing.T) {
	t.Chdir(t.TempDir())
	l, err := net.Listen("unix", "sock")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	client, err := net.Dial("unix", "sock")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := client.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}

	const reply = `{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"
	const notice = `{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"closing"}}` + "\n"
	stdin, toServer := io.Pipe()
	defer stdin.Close()
	fromServer, stdout := io.Pipe()
	defer fromServer.Close()
	go func() {
		defer stdout.Close()
		// A dedicated child can finish writing after its stdin closes.
		if _, err := io.Copy(io.Discard, stdin); err == nil {
			io.WriteString(stdout, reply+notice)
		}
	}()
	var listener transport.Listener
	go listener.HandleConnection(ctx, conn, toServer, fromServer)

	if _, err := io.WriteString(client, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if err := client.(*net.UnixConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(client)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != reply+notice {
		t.Fatalf("received %q, want %q", got, reply+notice)
	}
}

func TestSharedCallbackOnDisconnect(t *testing.T) {
	for _, closeBeforeCallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("closeBeforeCallback=%t", closeBeforeCallback), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			pipe := func() (net.Conn, net.Conn) {
				a, b := net.Pipe()
				for _, c := range []net.Conn{a, b} {
					c.SetDeadline(time.Now().Add(4 * time.Second))
					t.Cleanup(func() { c.Close() })
				}
				return a, b
			}
			send := func(c net.Conn, line string) {
				t.Helper()
				if _, err := fmt.Fprintln(c, line); err != nil {
					t.Fatal(err)
				}
			}
			read := func(c net.Conn) string {
				t.Helper()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				return line[:len(line)-1]
			}

			stdio, child := pipe()
			var listener transport.Listener
			attach := listener.Forward(ctx, stdio, stdio)
			socket, first := pipe()
			go attach(socket)
			const request = `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`
			const callback = `{"jsonrpc":"2.0","id":"roots","method":"roots/list"}`
			send(first, request)
			if got := read(child); got != request {
				t.Fatalf("child got %s, want %s", got, request)
			}
			if closeBeforeCallback {
				first.Close()
			}
			send(child, callback)
			if !closeBeforeCallback {
				if got := read(first); got != callback {
					t.Fatalf("client got %s, want %s", got, callback)
				}
				first.Close()
			}
			// The child needs an answer to its callback before it can finish
			// the original call and serve another client.
			var answer struct {
				ID    string
				Error *struct{ Code int }
			}
			line := read(child)
			if err := json.Unmarshal([]byte(line), &answer); err != nil || answer.ID != "roots" || answer.Error == nil {
				t.Fatalf("callback error response = %s", line)
			}
			const result = `{"jsonrpc":"2.0","id":1,"result":{}}`
			send(child, result)
			socket, second := pipe()
			go attach(socket)
			send(second, request) // The next client can reuse the same ID.
			if got := read(child); got != request {
				t.Fatalf("child got %s after reconnect, want %s", got, request)
			}
			send(child, result)
			if got := read(second); got != result {
				t.Fatalf("reconnected client got %s, want %s", got, result)
			}
		})
	}
}
