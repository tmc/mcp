package mcpfeedback_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tmc/mcp/mcpfeedback"
	"github.com/tmc/mcp/mcptest"
)

func Example() {
	server := mcp.NewServer(&mcp.Implementation{Name: "catalog", Version: "1"}, nil)
	sink := mcpfeedback.FileSink("feedback.jsonl")
	mcpfeedback.AddTool(server, sink)
	fmt.Println("Feedback will be saved to", sink)
	// Output: Feedback will be saved to feedback.jsonl
}

func ExampleAddTool() {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "catalog", Version: "1"}, nil)
	var sink mcpfeedback.MemorySink
	mcpfeedback.AddTool(server, &sink)

	client := mcp.NewClient(&mcp.Implementation{Name: "editor", Version: "2"}, nil)
	f, err := mcptest.New(ctx, server, client)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close(ctx)
	result, err := f.Client.CallTool(ctx, &mcp.CallToolParams{
		Name:      "send_feedback",
		Arguments: map[string]any{"source": "user", "type": "improvement", "body": "Show units on prices."},
	})
	if err != nil {
		log.Fatal(err)
	}
	if result.IsError {
		log.Fatal(result.Content)
	}
	r := sink.Records()[0]
	fmt.Println(r.ClientName, r.Type, r.Body)
	// Output: editor improvement Show units on prices.
}

func ExampleFileSink() {
	sink := mcpfeedback.FileSink(filepath.Join("logs", "feedback.jsonl"))
	fmt.Println(filepath.Base(string(sink)))
	// Output: feedback.jsonl
}

func ExampleFileSink_Store() {
	dir, err := os.MkdirTemp("", "feedback")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sink := mcpfeedback.FileSink(filepath.Join(dir, "feedback.jsonl"))
	err = sink.Store(context.Background(), mcpfeedback.Record{
		Source: "model", Type: "bug", Body: "Search returned an empty page.",
	})
	fmt.Println(err)
	// Output: <nil>
}

func ExampleMemorySink() {
	var sink mcpfeedback.MemorySink
	fmt.Println(len(sink.Records()))
	// Output: 0
}

func ExampleMemorySink_Store() {
	var sink mcpfeedback.MemorySink
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fmt.Println(sink.Store(ctx, mcpfeedback.Record{}))
	// Output: context canceled
}

func ExampleMemorySink_Records() {
	var sink mcpfeedback.MemorySink
	if err := sink.Store(context.Background(), mcpfeedback.Record{Body: "Show units."}); err != nil {
		log.Fatal(err)
	}
	records := sink.Records()
	records[0].Body = "edited copy"
	fmt.Println(sink.Records()[0].Body)
	// Output: Show units.
}

func ExampleRecord() {
	r := mcpfeedback.Record{Source: "user", Type: "improvement", Tool: "find", Body: "Include titles."}
	fmt.Println(r.Tool, r.Body)
	// Output: find Include titles.
}

func ExampleSink() {
	var sink mcpfeedback.Sink = new(mcpfeedback.MemorySink)
	err := sink.Store(context.Background(), mcpfeedback.Record{Source: "user", Type: "bug", Body: "Missing units."})
	fmt.Println(err)
	// Output: <nil>
}
