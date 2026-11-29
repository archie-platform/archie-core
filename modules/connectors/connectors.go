// Package connectors runs the accepted extension packages in-process behind
// host functions: connectors, guards, secret engines and MCP servers, with the
// credentials they are configured with. Other modules reach a connector only
// through the Connector this package returns, which validates every payload
// against the connector's declared schemas and checks that only the judged
// action runs.
package connectors

// Spec is what a package installation runs with: its settings, and the secrets
// its credential slots resolved to.
type Spec struct {
	Settings map[string]string
	Secrets  map[string]string
}
