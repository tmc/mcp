package mcptrace_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tmc/mcp/mcptrace"
)

func ExampleTransport() {
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server := mcp.NewServer(&mcp.Implementation{Name: "server", Version: "1"}, nil)
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer serverSession.Close()

	var trace bytes.Buffer
	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "1"}, nil)
	session, err := client.Connect(ctx, mcptrace.Transport(clientTransport, mcptrace.NewWriter(&trace)), nil)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := session.ListTools(ctx, nil); err != nil {
		log.Fatal(err)
	}
	session.Close()

	conversation := mcptrace.NewConversation(&trace, "")
	for {
		event, err := conversation.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Fatal(err)
		}
		if event.Method == "tools/list" {
			fmt.Println(event.Direction, event.Kind, event.Method)
		}
	}
	// Output:
	// send request tools/list
	// recv response tools/list
}
