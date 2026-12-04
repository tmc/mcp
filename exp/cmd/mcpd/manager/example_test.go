package manager_test

import (
	"context"
	"fmt"

	"github.com/tmc/mcp/exp/cmd/mcpd/manager"
)

func ExampleServerManager_WaitServer() {
	m := manager.New("true", nil, manager.ModeSingle)
	if _, err := m.StartServer(context.Background(), "shared"); err != nil {
		fmt.Println(err)
		return
	}
	defer m.StopAllServers()
	fmt.Println(m.WaitServer("shared"))
	// Output: <nil>
}
