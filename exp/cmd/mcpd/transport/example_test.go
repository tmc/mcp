package transport_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/tmc/mcp/exp/cmd/mcpd/transport"
)

func ExampleListener_Forward() {
	// This server sends one notification before closing its output.
	output := strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")
	var listener transport.Listener
	attach := listener.Forward(context.Background(), io.Discard, output)
	server, client := net.Pipe()
	go attach(server)
	defer client.Close()

	line, _ := bufio.NewReader(client).ReadString('\n')
	fmt.Print(line)
	// Output: {"jsonrpc":"2.0","method":"notifications/initialized"}
}

func ExampleListener_StopAccepting() {
	listener, err := transport.NewListener("tcp://127.0.0.1:0")
	if err != nil {
		fmt.Println(err)
		return
	}
	if err := listener.Listen(); err != nil {
		fmt.Println(err)
		return
	}
	defer listener.Close()

	listener.StopAccepting()
	_, err = listener.Accept()
	fmt.Println(errors.Is(err, net.ErrClosed))
	// Output: true
}
