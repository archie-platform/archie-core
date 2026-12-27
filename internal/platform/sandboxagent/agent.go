// Package sandboxagent is the process a sandboxed agent step runs inside the
// sandbox. It reaches Archie only through the per-run tool endpoint and the
// model provider the gateway fronts, and works on the sandbox's own
// filesystem with the shell, read, write, edit, grep and find tools.
package sandboxagent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/samcharles93/ai-sdk/agentloop"
	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/core"
	"github.com/samcharles93/ai-sdk/runtime"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
	"github.com/archie-platform/archie-core/internal/platform/sandboxagent/tools"
)

// Environment variable names the sandbox host and the step set. The tool
// endpoint ones are written by the sandbox backend; the others are in the
// judged policy's environment.
const (
	EnvEndpointURL   = "ARCHIE_TOOL_ENDPOINT_URL"
	EnvEndpointToken = "ARCHIE_TOOL_ENDPOINT_TOKEN" //nolint:gosec // the name of an environment variable, not a credential
	EnvEndpointCA    = "ARCHIE_TOOL_ENDPOINT_CA_BASE64"
	EnvModel         = "ARCHIE_MODEL"
	EnvModelClass    = "ARCHIE_MODEL_CLASS"
	EnvModelBaseURL  = "ARCHIE_MODEL_BASE_URL"
	EnvSystem        = "ARCHIE_AGENT_SYSTEM"
	EnvWorkdir       = "ARCHIE_WORKDIR"
	EnvMaxSteps      = "ARCHIE_AGENT_MAX_STEPS"
	EnvWallClock     = "ARCHIE_AGENT_WALL_CLOCK"
	// EnvTaskBrief carries the task brief as JSON; the agent writes it to
	// <workdir>/.git/task.json at boot, where it is never committed.
	EnvTaskBrief = "ARCHIE_TASK_BRIEF"
	// EnvReadOnly restricts the sandbox agent to read-only built-in tools
	// (read, grep and find), with no file writes or shell access.
	EnvReadOnly = "ARCHIE_READ_ONLY"
	// EnvProtectTests forbids write and edit calls targeting test files.
	EnvProtectTests   = "ARCHIE_PROTECT_TESTS"
	defaultMaxSteps   = 30
	defaultWallClock  = 10 * time.Minute
	resultToolName    = "return_result"
	maxToolResultSize = 1 << 20
)

// Enabled reports whether the process is running as a sandboxed agent: the
// sandbox backend sets the tool endpoint URL only for one.
func Enabled(getenv func(string) string) bool {
	return getenv(EnvEndpointURL) != ""
}

// Run executes one sandboxed agent to completion. It returns nil only when the
// agent handed its result back through the tool endpoint, so the sandbox's exit
// status tells the step whether there is a result to collect.
func Run(ctx context.Context, getenv func(string) string, log *slog.Logger) error {
	cfg, err := configFromEnv(getenv)
	if err != nil {
		return err
	}
	if raw := getenv(EnvTaskBrief); raw != "" {
		if err := writeTaskBrief(cfg.workdir, raw); err != nil {
			return err
		}
	}
	session, err := connect(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()

	endpointTools, err := endpointTools(ctx, session)
	if err != nil {
		return err
	}
	set, err := localTools(cfg.workdir, cfg.readOnly, cfg.protectTests)
	if err != nil {
		return err
	}
	var returned bool
	maps.Copy(set, endpointTools)
	if t, ok := set[resultToolName]; ok {
		call := t.Execute
		t.Execute = func(ctx context.Context, input string) (string, error) {
			out, err := call(ctx, input)
			returned = returned || err == nil
			return out, err
		}
	}
	provider, info, err := modelProvider(ctx, cfg, getenv)
	if err != nil {
		return err
	}
	res, err := agentloop.RunLoop(ctx, agentloop.LoopConfig{
		Provider:  provider,
		Model:     cfg.model,
		ModelInfo: info,
		System:    cfg.system,
		Prompt:    prompts.SandboxAgentTask(),
		Tools:     set,
		Budget:    agentloop.Budget{MaxSteps: cfg.maxSteps, WallClock: cfg.wallClock},
	})
	log.InfoContext(ctx, "agent loop ended", "status", res.Status, "stop_reason", res.StopReason, "steps", len(res.Steps))
	if err != nil {
		return fmt.Errorf("agent loop: %w", err)
	}
	if !returned {
		return fmt.Errorf("agent finished without returning a result (%s)", res.StopReason)
	}
	return nil
}

// writeTaskBrief writes the boot-time brief to <workdir>/.git/task.json, so
// the task's metadata travels with its worktree without ever being committed.
func writeTaskBrief(workdir, raw string) error {
	if !jsontext.Value(raw).IsValid() {
		return fmt.Errorf("%s isn't valid JSON", EnvTaskBrief)
	}
	gitDir := filepath.Join(workdir, ".git")
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		return fmt.Errorf("task brief: %w", err)
	}
	return os.WriteFile(filepath.Join(gitDir, "task.json"), []byte(raw), 0o600)
}

type config struct {
	endpointURL   string
	endpointToken string
	endpointCA    []byte
	model         string
	modelClass    string
	modelBaseURL  string
	system        string
	workdir       string
	maxSteps      int
	wallClock     time.Duration
	readOnly      bool
	protectTests  bool
}

func configFromEnv(getenv func(string) string) (config, error) {
	cfg := config{
		endpointURL:   getenv(EnvEndpointURL),
		endpointToken: getenv(EnvEndpointToken),
		model:         getenv(EnvModel),
		modelClass:    getenv(EnvModelClass),
		modelBaseURL:  getenv(EnvModelBaseURL),
		system:        getenv(EnvSystem),
		workdir:       getenv(EnvWorkdir),
		maxSteps:      defaultMaxSteps,
		wallClock:     defaultWallClock,
		readOnly:      envBool(getenv(EnvReadOnly)),
		protectTests:  envBool(getenv(EnvProtectTests)),
	}
	if cfg.endpointURL == "" || cfg.endpointToken == "" {
		return config{}, errors.New("tool endpoint URL and token are required")
	}
	if cfg.model == "" || cfg.modelClass == "" {
		return config{}, errors.New("model and model class are required")
	}
	if cfg.workdir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return config{}, fmt.Errorf("working directory: %w", err)
		}
		cfg.workdir = wd
	}
	if raw := getenv(EnvEndpointCA); raw != "" {
		ca, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return config{}, fmt.Errorf("tool endpoint CA: %w", err)
		}
		cfg.endpointCA = ca
	}
	if raw := getenv(EnvMaxSteps); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return config{}, fmt.Errorf("%s must be a positive integer", EnvMaxSteps)
		}
		cfg.maxSteps = n
	}
	if raw := getenv(EnvWallClock); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return config{}, fmt.Errorf("%s must be a positive duration", EnvWallClock)
		}
		cfg.wallClock = d
	}
	return cfg, nil
}

// bearerTransport adds the sandbox's endpoint credential to every request.
type bearerTransport struct {
	token string
	next  http.RoundTripper
}

func (b bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(req)
}

func connect(ctx context.Context, cfg config) (*mcp.ClientSession, error) {
	base := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // the default transport is an *http.Transport
	if len(cfg.endpointCA) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(cfg.endpointCA) {
			return nil, errors.New("tool endpoint CA holds no certificate")
		}
		base.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "archie-sandbox-agent", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   cfg.endpointURL,
		HTTPClient: &http.Client{Transport: bearerTransport{token: cfg.endpointToken, next: base}},
		// The endpoint answers requests only; it sends nothing unprompted.
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to the tool endpoint: %w", err)
	}
	return session, nil
}

// endpointTools offers each tool the endpoint serves as an agent tool. The
// endpoint judges and records every call; the agent only forwards it.
func endpointTools(ctx context.Context, session *mcp.ClientSession) (core.ToolSet, error) {
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list endpoint tools: %w", err)
	}
	set := make(core.ToolSet, len(listed.Tools))
	for _, t := range listed.Tools {
		schema, err := json.Marshal(t.InputSchema)
		if err != nil {
			return nil, fmt.Errorf("tool %q schema: %w", t.Name, err)
		}
		name := t.Name
		set[name] = &core.Tool{
			Name:        name,
			Description: t.Description,
			Parameters:  schema,
			Execute: func(ctx context.Context, input string) (string, error) {
				return callEndpoint(ctx, session, name, input)
			},
		}
	}
	return set, nil
}

func callEndpoint(ctx context.Context, session *mcp.ClientSession, name, input string) (string, error) {
	args := json.RawMessage(input)
	if len(strings.TrimSpace(input)) == 0 {
		args = json.RawMessage("{}")
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", err
	}
	var text strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			text.WriteString(t.Text)
		}
	}
	if res.IsError {
		return "", errors.New(cmpText(text.String(), "the tool call failed"))
	}
	return text.String(), nil
}

func cmpText(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

// localTools are the tools that work on the sandbox itself. The sandbox's own
// filesystem and network policy confine them; the jail keeps file paths inside
// the workspace as well.
func localTools(workdir string, readOnly, protectTests bool) (core.ToolSet, error) {
	reg := tools.NewRegistry()
	jail := tools.Jail{Root: workdir}
	if readOnly {
		if err := tools.RegisterReadOnlyBuiltins(reg, jail); err != nil {
			return nil, fmt.Errorf("register read-only tools: %w", err)
		}
	} else {
		if err := tools.RegisterBuiltins(reg, jail); err != nil {
			return nil, fmt.Errorf("register tools: %w", err)
		}
	}
	set := core.ToolSet{}
	for _, t := range reg.All() {
		name := t.Schema.Name
		set[name] = &core.Tool{
			Name:        name,
			Description: t.Schema.Description,
			Parameters:  t.Schema.Parameters,
			Execute: func(ctx context.Context, input string) (string, error) {
				if protectTests && (name == "write" || name == "edit") {
					if path := toolPath(input); isTestFile(path) {
						return "", fmt.Errorf("test file %q is write-protected in this step", path)
					}
				}
				res, err := t.Execute(ctx, json.RawMessage(input), tools.NonInteractiveBridge{})
				if err != nil {
					return "", err
				}
				content := res.Content
				if len(content) > maxToolResultSize {
					content = content[:maxToolResultSize] + "\n[truncated]"
				}
				if res.IsError {
					return "", errors.New(content)
				}
				return content, nil
			},
		}
	}
	return set, nil
}

func envBool(raw string) bool {
	b, err := strconv.ParseBool(strings.TrimSpace(raw))
	return err == nil && b
}

func toolPath(input string) string {
	var p struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal([]byte(input), &p)
	return p.Path
}

// isTestFile reports whether path looks like a test file under common Go, JS/TS,
// Python, Rust and directory conventions.
func isTestFile(path string) bool {
	if path == "" {
		return false
	}
	norm := filepath.ToSlash(strings.ToLower(path))
	base := filepath.Base(norm)
	if strings.Contains(base, "_test.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") || strings.HasPrefix(base, "test_") {
		return true
	}
	for seg := range strings.SplitSeq(norm, "/") {
		if seg == "tests" || seg == "__tests__" {
			return true
		}
	}
	return false
}

// keyEnv is the environment variable a model class's API key lives in. The
// gateway puts a placeholder there and swaps in the key on the wire.
func keyEnv(class string) string {
	switch class {
	case "anthropic":
		return "ANTHROPIC_API_KEY"
	case "gemini", "gemini-interactions":
		return "GEMINI_API_KEY"
	case "cohere":
		return "COHERE_API_KEY"
	case "deepseek":
		return "DEEPSEEK_API_KEY"
	case "groq":
		return "GROQ_API_KEY"
	case "mistral":
		return "MISTRAL_API_KEY"
	case "perplexity":
		return "PERPLEXITY_API_KEY"
	case "xai":
		return "XAI_API_KEY"
	case "togetherai":
		return "TOGETHER_API_KEY"
	default:
		return "OPENAI_API_KEY"
	}
}

func modelProvider(ctx context.Context, cfg config, getenv func(string) string) (chat.Provider, chat.ModelInfo, error) {
	auth := runtime.AuthConfig{Type: runtime.AuthTypeNone}
	if key := getenv(keyEnv(cfg.modelClass)); key != "" {
		auth = runtime.AuthConfig{Type: runtime.AuthTypeAPIKey, APIKey: key}
	}
	rt := runtime.NewRuntime(runtime.Config{Providers: map[string]runtime.ProviderConfig{
		"agent": {ID: "agent", Class: cfg.modelClass, BaseURL: cfg.modelBaseURL, Auth: auth},
	}})
	ref := "agent/" + cfg.model
	provider, _, err := rt.ChatProvider(ctx, ref)
	if err != nil {
		return nil, chat.ModelInfo{}, fmt.Errorf("model %s: %w", ref, err)
	}
	info, err := rt.ChatModelInfo(ref)
	if err != nil {
		return nil, chat.ModelInfo{}, fmt.Errorf("model %s: %w", ref, err)
	}
	return provider, info, nil
}
