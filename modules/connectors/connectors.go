// Package connectors runs the accepted extension packages in-process behind
// host functions: connectors, guards and MCP servers, with the credentials they
// are configured with. Other modules reach a connector only through the
// Connector this package returns, which validates every payload against the
// connector's declared schemas and checks that only the judged action runs.
// Secret engines still run as go-plugin subprocesses until they are packages.
package connectors

import (
	"cmp"
	"log/slog"

	"github.com/archie-platform/archie-core/modules/connectors/internal/host"
)

// Spec is what an installation runs with. Path, SHA256, Env and Egress launch a
// secret engine binary; settings and secrets configure every contract.
type Spec struct {
	Name string
	// Key identifies the running process; it is the installation ID. It
	// defaults to Name.
	Key string
	// Path is the secret engine binary; SHA256 is the digest it must match.
	Path   string
	SHA256 string
	// Env names host environment variables the secret engine may see.
	Env []string
	// Egress is the accepted host list. A secret engine that touches targets
	// declares it, and runs confined to those hosts.
	Egress   []string
	Settings map[string]string
	Secrets  map[string]string
}

// Host owns the running secret engine processes.
type Host struct {
	procs *host.Host
	log   *slog.Logger
}

// RemoteTLS, RemoteEndpoint, and RemoteConfig configure static gRPC+mTLS
// extension endpoints for hardened Kubernetes deployments.
type (
	RemoteTLS      = host.RemoteTLS
	RemoteEndpoint = host.RemoteEndpoint
	RemoteConfig   = host.RemoteConfig
)

// NewHost returns a host that logs plugin lifecycle to log.
func NewHost(log *slog.Logger) *Host {
	return &Host{procs: host.NewHost(log), log: log}
}

// UseRemotes configures remote gRPC+mTLS extension endpoints on the host.
func (h *Host) UseRemotes(cfg RemoteConfig) error { return h.procs.UseRemotes(cfg) }

func (s Spec) key() string { return cmp.Or(s.Key, s.Name) }

// Stop ends the named extension process.
func (h *Host) Stop(name string) { h.procs.Stop(name) }

// Alive reports whether the named extension's process is running.
func (h *Host) Alive(name string) bool { return h.procs.Alive(name) }

// Close stops every extension process.
func (h *Host) Close() { h.procs.Close() }
