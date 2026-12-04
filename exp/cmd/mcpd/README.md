# mcpd - MCP Server Daemon

`mcpd` manages and provides network access to MCP-compliant server commands that communicate over stdin/stdout. It defaults to using Unix domain sockets for client connections and logs all interactions to an MCP trace file.

## Overview

`mcpd` acts as a bridge between clients and MCP servers that communicate via stdin/stdout. It:

1. Starts an MCP server command
2. Listens for client connections on a Unix socket (default) or TCP port
3. Passes client requests to the server's stdin
4. Returns server responses from stdout back to clients
5. Logs all traffic to an MCP trace file for recording and analysis
6. Optionally handles interactive prompts directly via TTY

## Usage

```
mcpd [flags] -- <server_command> [server_args...]
```

The `--` separator is mandatory to distinguish between `mcpd` flags and the server command with its arguments.

## Gateway mode

Run `mcpd -gateway servers.json` to expose several MCP servers through one
Streamable HTTP listener. For example, this configuration connects a local
stdio command and a remote Streamable HTTP server.

```json
{
  "servers": {
    "local": {"command": "/usr/local/bin/notes-mcp", "args": ["--stdio"]},
    "remote": {"url": "https://mcp.example.org/mcp"}
  }
}
```

Each server has a unique name starting with an ASCII letter or digit.
Subsequent characters may also include dots, hyphens and underscores.
The double underscore separates namespaces, and a name must end in a
character other than an underscore. A command and its arguments are
executed directly.

| Route | Response |
| --- | --- |
| `/mcp` | Tools, prompts and resources from healthy servers. Names have the form `local__name`. Use the listed URI to read a resource. |
| `/mcp/<server>` | A direct route to one backend. The client and backend exchange MCP messages under their original method names, resource URIs, protocol versions and capabilities. |
| `GET /healthz` | JSON such as `{"servers":{"local":"healthy","remote":"unhealthy"}}`. A successful probe makes a backend available in the aggregate again. |

The listener defaults to `127.0.0.1:8080`. Use `-http host:port` to change it.
On startup, mcpd prints the aggregate URL, including the bound port when
given port zero. Health checks start immediately and repeat at
`-health-interval` (default `10s`). The gateway sends MCP `ping` to each
backend. For backends that support only protocol versions starting with
`2026-07-28`, which removed `ping`, it sends `server/discover`.

Use a direct route for operations specific to one server. For an HTTP
backend the gateway relays Streamable HTTP to the configured URL. A direct
stdio route uses one process per legacy session and serializes calls within
that session so the client can handle callbacks from the server. Starting
with protocol `2026-07-28`, each POST uses its own stdio process.

All routes require a bearer token when one is configured. Clients send it in
the `Authorization: Bearer <token>` header. Use `-token-file path` to load the
token from a file or `-token-env name` to load it from an environment variable.
With neither flag, mcpd checks `MCPD_TOKEN`. A non-loopback listener
requires a token unless started with `-no-auth`.

```sh
mcpd -gateway servers.json -http :8080 -token-file /run/secrets/mcpd-token
```

Structured logs on stderr record the method, elapsed time and error status.
To record the request and response bodies in a separate MCP trace, pass
`-log-file gateway.mcp`.

## Example Usage

Start a simple time server and expose it via a Unix socket:

```sh
mcpd -log-file time-server.mcp -- ./your-server
```

Start an echo server on TCP port 8080:

```sh
mcpd -tcp :8080 -log-file echo-server.mcp -- ./your-server
```

Use the per-connection mode to create a new server instance for each client:

```sh
mcpd -mode per-connection -log-file per-conn.mcp -- ./your-server
```

## Main Features

- **Network Bridging**: Exposes stdio-based MCP servers over Unix domain sockets or TCP
- **Trace Logging**: Records all interactions to an MCP trace file (.mcp format)
- **Server Management**:
  - `once` mode (default): Clients take turns using one server process. After a client closes its write side, mcpd drains replies to its outstanding calls before attaching the next client. A backend that leaves a call unanswered can delay the next connection.
  - `per-connection` mode: Each client has its own server process. Closing the socket's write side sends EOF to the child. After the last reply, mcpd forwards any remaining output until stdout closes or the child is idle for three seconds.
- **Auto-Discovery**: Outputs the listening endpoint for easy connection by clients
- **Process Management**: Optional PID file management for both mcpd and server processes

## Flags

```
-log-file string
    MCP trace file path (.mcp format)
-mode string
    Server lifecycle mode: once (default), per-connection (default "once")
-pid-file string
    Path to write PID file
-server-log string
    Log file for server stdout/stderr (default: stderr)
-server-pid-file string
    Path to write server process PID file
-socket string
    Unix domain socket path (default: auto-generated)
-tcp string
    TCP address to listen on (e.g., :8080)
-timeout duration
    Auto-terminate after specified duration (for testing)
-v    Enable verbose logging
-i    Run in interactive mode, handling prompts via TTY
-no-tty-prompt
    Disable TTY prompting in interactive mode
```

## Primary Use Case

`mcpd` is particularly useful for:

1. Exposing stdio-based MCP servers over network interfaces
2. Testing MCP servers in isolated environments (e.g., scripttest)
3. Creating reliable trace recordings of MCP interactions
4. Converting local processes into network services
5. Providing interactive shell-like sessions with MCP servers

## Trace Files

All client-server interactions are logged to the specified trace file in `.mcp` format, which can be analyzed or replayed using other MCP tools like `mcp-replay`.

## Interactive Mode

In interactive mode (enabled with the `-i` flag), mcpd can handle interactive prompts from the server directly via the TTY:

1. When a server sends a special `interactive/promptUser` request, mcpd displays the prompt to the user
2. The user inputs a response via the terminal
3. mcpd collects the input and sends it back to the server as an `interactive/userInput` request
4. The server receives the user's input and continues processing

This creates a seamless experience similar to `script -r`, where an interactive session can be recorded and replayed.

### Interactive Example

```sh
$ mcpd -i -socket /tmp/interactive.sock -- ./my_interactive_server
SERVICE_SOCKET=/tmp/interactive.sock
```

In another terminal:
```sh
$ echo '{"jsonrpc":"2.0","id":"1","method":"prompt","params":{}}' | nc -U /tmp/interactive.sock
```

The first terminal will display a prompt, collect input, and send it back to the server.

## Integration with mcp-attach

For non-interactive usage or when multiple shells need to interact with the same server, the `mcp-attach` tool can be used to "attach" a shell session to a specific mcpd instance:

```sh
mcp-attach 12345  # Attach to mcpd with PID 12345
```

## Authentication

The single-server listeners are unauthenticated. The experimental transport
packages support additional [authentication providers](README_OAUTH.md).
For bearer-token authentication, see [Gateway mode](#gateway-mode).
