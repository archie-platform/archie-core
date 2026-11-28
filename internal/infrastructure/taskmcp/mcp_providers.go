package taskmcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/archie-platform/archie-core/internal/config"
	"github.com/archie-platform/archie-core/internal/tools"
	toolprovider "github.com/archie-platform/archie-core/internal/tools/provider"
	mcptoolprovider "github.com/archie-platform/archie-core/internal/tools/provider/mcp"
)

var errUnknownMCPTransport = errors.New("unknown MCP transport")

// Set holds the resources needed to clean up MCP providers.
type Set struct {
	providers []toolprovider.Engine
	Registry  *tools.Registry
}

type mcpProviderBuilder func(config.MCPServer, mcptoolprovider.SamplingHandler) (toolprovider.Engine, string, error)

// Start starts the configured MCP servers and registers their
// tools. sampling answers sampling requests when non-nil. Returns nil with
// no servers.
func Start(
	ctx context.Context,
	servers []config.MCPServer,
	sampling mcptoolprovider.SamplingHandler,
	log *slog.Logger,
	cacheDir string,
) (*Set, error) {
	return startWith(ctx, servers, sampling, log, func(server config.MCPServer, sampling mcptoolprovider.SamplingHandler) (toolprovider.Engine, string, error) {
		return NewProvider(server, sampling, cacheDir)
	})
}

func startWith(
	ctx context.Context,
	servers []config.MCPServer,
	sampling mcptoolprovider.SamplingHandler,
	log *slog.Logger,
	build mcpProviderBuilder,
) (*Set, error) {
	if len(servers) == 0 {
		return nil, nil
	}

	set := &Set{Registry: tools.NewRegistry()}
	var firstErr error
	for _, server := range servers {
		name := strings.TrimSpace(server.Name)
		if name == "" {
			log.WarnContext(ctx, "mcp server skipped: empty name")
			continue
		}

		provider, transportType, err := build(server, sampling)
		if errors.Is(err, errUnknownMCPTransport) {
			log.WarnContext(ctx, "mcp server skipped: unknown transport", "name", name, "transport", transportType)
			continue
		}
		if err != nil {
			log.WarnContext(ctx, "mcp server skipped", "name", name, "err", err)
			firstErr = retainFirstError(firstErr, err)
			continue
		}

		toolCount, err := startMCPProvider(ctx, name, provider, set.Registry, log)
		if err != nil {
			firstErr = retainFirstError(firstErr, err)
			continue
		}

		set.providers = append(set.providers, provider)
		log.InfoContext(ctx, "mcp provider started", "name", name, "transport", transportType, "tools", toolCount)
	}

	if len(set.providers) == 0 {
		return nil, firstErr
	}
	return set, nil
}

// NewProvider builds the same transport and tool names for chat and tasks.
func NewProvider(server config.MCPServer, sampling mcptoolprovider.SamplingHandler, cacheDir string) (toolprovider.Engine, string, error) {
	name := strings.TrimSpace(server.Name)
	transportType := strings.ToLower(strings.TrimSpace(server.Transport))
	if transportType == "" {
		transportType = "stdio"
	}

	if name == "" {
		return nil, transportType, fmt.Errorf("MCP server name is required")
	}
	connect, err := mcpConnector(name, transportType, server, cacheDir)
	if err != nil {
		return nil, transportType, err
	}
	return mcptoolprovider.New(name, connect, server.ParallelToolCalls, sampling), transportType, nil
}

func mcpConnector(name, transportType string, server config.MCPServer, cacheDir string) (mcptoolprovider.Connector, error) {
	switch transportType {
	case "stdio":
		command := strings.TrimSpace(server.Command)
		if command == "" {
			return nil, fmt.Errorf("MCP stdio server %q requires a command", name)
		}
		args := append([]string(nil), server.Args...)
		return func(ctx context.Context) (sdk.Transport, error) {
			cmd := exec.CommandContext(ctx, command, args...) //nolint:gosec // G204: the operator configures the MCP server command.
			cmd.Dir = server.WorkDir
			cmd.Env = append(os.Environ(), npmCacheEnv(command, cacheDir)...)
			return &sdk.CommandTransport{Command: cmd}, nil
		}, nil
	case "http", "streamablehttp":
		url := strings.TrimSpace(server.URL)
		if url == "" {
			return nil, fmt.Errorf("MCP http server %q requires a url", name)
		}
		client := headerClient(server.Headers)
		return func(context.Context) (sdk.Transport, error) {
			return &sdk.StreamableClientTransport{Endpoint: url, HTTPClient: client}, nil
		}, nil
	case "sse":
		endpoint := strings.TrimSpace(server.SSEEndpoint)
		if endpoint == "" {
			return nil, fmt.Errorf("MCP sse server %q requires an sse_endpoint", name)
		}
		client := headerClient(server.Headers)
		return func(context.Context) (sdk.Transport, error) {
			return &sdk.SSEClientTransport{Endpoint: endpoint, HTTPClient: client}, nil
		}, nil
	default:
		return nil, fmt.Errorf("%w: %s", errUnknownMCPTransport, transportType)
	}
}

// npmCacheEnv points npx's package cache at cacheDir, so packages persist
// across tasks. Empty unless the command is npx and cacheDir is set.
func npmCacheEnv(command, cacheDir string) []string {
	if filepath.Base(command) != "npx" || cacheDir == "" {
		return nil
	}
	return []string{"NPM_CONFIG_CACHE=" + cacheDir, "NPM_CONFIG_PREFER_OFFLINE=true"}
}

// headerClient sends the server's configured headers (auth, API keys) on
// every request.
func headerClient(headers map[string]string) *http.Client {
	if len(headers) == 0 {
		return http.DefaultClient
	}
	return &http.Client{Transport: headerTransport{headers: headers, base: http.DefaultTransport}}
}

type headerTransport struct {
	headers map[string]string
	base    http.RoundTripper
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.headers {
		r.Header.Set(k, v)
	}
	return t.base.RoundTrip(r)
}

func startMCPProvider(
	ctx context.Context,
	name string,
	provider toolprovider.Engine,
	registry *tools.Registry,
	log *slog.Logger,
) (int, error) {
	if err := provider.Start(ctx); err != nil {
		log.WarnContext(ctx, "mcp provider start failed", "name", name, "err", err)
		return 0, err
	}

	entries, err := provider.Discover(ctx)
	if err != nil {
		log.WarnContext(ctx, "mcp tool discovery failed", "name", name, "err", err)
		_ = provider.Stop(ctx)
		return 0, err
	}

	for _, entry := range entries {
		if err := registry.Register(entry); err != nil {
			log.WarnContext(ctx, "mcp tool registration failed", "tool", entry.Name, "err", err)
		}
	}
	return len(entries), nil
}

func retainFirstError(firstErr, err error) error {
	if firstErr != nil {
		return firstErr
	}
	return err
}

func (s *Set) Close(ctx context.Context, log *slog.Logger) {
	for _, provider := range s.providers {
		if err := provider.Stop(ctx); err != nil {
			log.WarnContext(ctx, "mcp provider stop failed", "err", err)
		}
	}
}
