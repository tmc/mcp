package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tmc/mcp/mcptrace"
)

func TestLegacyUnixSocket(t *testing.T) {
	if os.Args[len(os.Args)-1] == "socket-stdio-child" {
		if err := runDirectStdioTestBackend(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"once", "per-connection"} {
		t.Run(mode, func(t *testing.T) {
			// Relative names also work when TMPDIR exceeds the Unix socket path limit.
			t.Chdir(t.TempDir())
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "test-mcpd", "-mode", mode, "-socket", "sock", "-log-file", "traffic.mcp",
				"--", exe, "-test.run=^TestLegacyUnixSocket$", "--", "socket-stdio-child")
			var logs bytes.Buffer
			cmd.Stderr = &logs
			cmd.WaitDelay = time.Second
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				// Let mcpd stop and reap its children. A stuck daemon is killed
				// through CommandContext if it does not handle the interrupt.
				if err := cmd.Process.Signal(os.Interrupt); err != nil {
					t.Errorf("interrupt mcpd: %v", err)
				}
				kill := time.AfterFunc(3*time.Second, cancel)
				if err := cmd.Wait(); err != nil {
					t.Errorf("wait for mcpd: %v", err)
				}
				kill.Stop()
				if t.Failed() {
					t.Logf("mcpd stderr:\n%s", &logs)
					trace, err := os.ReadFile("traffic.mcp")
					if err == nil {
						t.Logf("trace:\n%s", trace)
					}
				}
			}()
			// mcpd prints the discovery address once the listener is ready.
			if _, err := bufio.NewReader(stdout).ReadString('\n'); err != nil {
				t.Fatalf("read discovery address: %v", err)
			}

			var wantTrace []string
			dial := func() *net.UnixConn {
				t.Helper()
				conn, err := net.DialTimeout("unix", "sock", 5*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { conn.Close() })
				if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				return conn.(*net.UnixConn)
			}
			call := func(conn *net.UnixConn, request, want string, closeWrite bool) {
				t.Helper()
				if _, err := fmt.Fprintln(conn, request); err != nil {
					t.Fatalf("write %s: %v", request, err)
				}
				if closeWrite {
					if err := conn.CloseWrite(); err != nil {
						t.Fatalf("close socket write side: %v", err)
					}
				}
				reply, err := bufio.NewReader(conn).ReadString('\n')
				if err != nil {
					t.Fatalf("read reply to %s: %v", request, err)
				}
				if strings.TrimSpace(reply) != want {
					t.Fatalf("reply = %s, want %s", reply, want)
				}
				wantTrace = append(wantTrace, "recv "+request, "send "+want)
			}

			first := dial()
			call(first, `{"jsonrpc":"2.0","id":1,"method":"test/echo","params":{"text":"hello"}}`,
				`{"jsonrpc":"2.0","id":1,"result":{"text":"hello"}}`, false)
			call(first, `{"jsonrpc":"2.0","id":2,"method":"test/bump"}`, `{"jsonrpc":"2.0","id":2,"result":{}}`, false)
			first.Close()

			// Only a shared process remembers the first client's bump.
			count := 0
			if mode == "once" {
				count = 1
			}
			second := dial()
			call(second, `{"jsonrpc":"2.0","id":3,"method":"test/counts"}`,
				fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"result":{"calls":%d,"notifications":0}}`, count), true)
			second.Close()

			trace, err := os.ReadFile("traffic.mcp")
			if err != nil {
				t.Fatal(err)
			}
			r := mcptrace.NewReader(bytes.NewReader(trace))
			var gotTrace []string
			for {
				rec, err := r.Read()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				gotTrace = append(gotTrace, rec.Direction+" "+string(rec.Message))
			}
			if !slices.Equal(gotTrace, wantTrace) {
				t.Errorf("trace records = %q, want %q", gotTrace, wantTrace)
			}
		})
	}
}
