# Authentication in mcpd

The experimental transport packages support local, GitHub, and custom providers
through `transport.AuthConfig` and `transport.SetupAuthentication`.

In single-server mode, `-oauth-provider` selects a provider and defaults to
`local`. The single-server listeners are unauthenticated. Applications
using the transport packages must configure and attach authentication themselves.

Gateway mode accepts a bearer token from a file or an environment variable.
See [Gateway mode](README.md#gateway-mode).
