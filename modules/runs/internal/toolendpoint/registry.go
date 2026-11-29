package toolendpoint

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors"
)

// Registry manages per-sandbox MCP tool endpoints and authenticates incoming
// HTTP requests with per-step bearer credentials.
type Registry struct {
	log   *slog.Logger
	audit audit.Recorder
	mark  ProvenanceMarker
	now   func() time.Time

	mu       sync.RWMutex
	bindings map[[32]byte]*Binding
}

// NewRegistry constructs a Registry for per-run MCP tool endpoints.
func NewRegistry(log *slog.Logger, auditRec audit.Recorder, mark ProvenanceMarker) *Registry {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Registry{
		log:      log,
		audit:    auditRec,
		mark:     mark,
		now:      time.Now,
		bindings: make(map[[32]byte]*Binding),
	}
}

// Bind creates an isolated MCP server and credential for one sandbox step.
// When ctx is cancelled, the binding is revoked automatically.
func (r *Registry) Bind(ctx context.Context, cfg Config) (*Binding, error) {
	compiled, err := validateAndCompile(cfg)
	if err != nil {
		return nil, err
	}
	token, hash, err := newCredential()
	if err != nil {
		return nil, err
	}
	// The binding's context is a child of the step's, so it is already ended by
	// the time the step's cancellation returns, not when Revoke gets its turn.
	bindCtx, cancel := context.WithCancel(ctx)
	b := &Binding{
		id:        uuid.NewString(),
		token:     token,
		tokenHash: hash,
		registry:  r,
		cfg:       cfg,
		tools:     compiled,
		bindCtx:   bindCtx,
		cancel:    cancel,
		done:      make(chan struct{}),
		now:       r.now,
	}
	if cfg.Lifetime > 0 {
		b.expiresAt = r.now().UTC().Add(cfg.Lifetime)
	}
	b.initServer()
	b.stopAfter = context.AfterFunc(ctx, b.Revoke)

	r.mu.Lock()
	r.bindings[hash] = b
	r.mu.Unlock()
	return b, nil
}

// Close revokes every active binding in the registry.
func (r *Registry) Close() {
	r.mu.RLock()
	list := make([]*Binding, 0, len(r.bindings))
	for _, b := range r.bindings {
		list = append(list, b)
	}
	r.mu.RUnlock()
	for _, b := range list {
		b.Revoke()
	}
}

// ServeHTTP authenticates the per-sandbox bearer token and routes the MCP
// request to that sandbox's isolated server.
func (r *Registry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	token, ok := bearerToken(req)
	if !ok {
		unauthorized(w, "missing or malformed bearer credential")
		return
	}
	sum := sha256.Sum256([]byte(token))
	r.mu.RLock()
	b := r.bindings[sum]
	r.mu.RUnlock()
	if b == nil || subtle.ConstantTimeCompare(sum[:], b.tokenHash[:]) != 1 {
		unauthorized(w, "credential not recognized")
		return
	}
	if err := b.checkActive(); err != nil {
		b.Revoke()
		unauthorized(w, err.Error())
		return
	}
	b.mcpHandler.ServeHTTP(w, req)
}

func (r *Registry) remove(hash [32]byte) {
	r.mu.Lock()
	delete(r.bindings, hash)
	r.mu.Unlock()
}

func validateAndCompile(cfg Config) (map[string]compiledTool, error) {
	if cfg.Run == nil {
		return nil, errors.New("tool endpoint requires a run context")
	}
	if cfg.Toolbox == nil {
		return nil, errors.New("tool endpoint requires a toolbox")
	}
	if cfg.Judge == nil {
		return nil, errors.New("tool endpoint requires a judge")
	}
	if strings.TrimSpace(cfg.Step) == "" {
		return nil, errors.New("tool endpoint requires a step name")
	}
	if cfg.Lifetime < 0 {
		return nil, errors.New("tool endpoint lifetime cannot be negative")
	}
	compiled := make(map[string]compiledTool, len(cfg.Tools))
	for _, spec := range cfg.Tools {
		if spec.ToolName == "" {
			return nil, errors.New("tool declaration has an empty tool name")
		}
		if _, exists := compiled[spec.ToolName]; exists {
			return nil, fmt.Errorf("duplicate tool %q in endpoint policy", spec.ToolName)
		}
		if cfg.ReadOnly && !spec.ReadOnly {
			return nil, fmt.Errorf("tool %q is not read-only", spec.ToolName)
		}
		if spec.Kind != connectors.KindLookup && spec.Kind != connectors.KindAction {
			return nil, fmt.Errorf("tool %q has unknown kind %q", spec.ToolName, spec.Kind)
		}
		schemaObj, resolved, err := compileSchema(spec.Schema)
		if err != nil {
			return nil, fmt.Errorf("tool %q schema: %w", spec.ToolName, err)
		}
		compiled[spec.ToolName] = compiledTool{spec: spec, schema: resolved, schemaObj: schemaObj}
	}
	return compiled, nil
}

func compileSchema(raw []byte) (map[string]any, *jsonschema.Resolved, error) {
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte(`{"type":"object"}`)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, nil, err
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, nil, err
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return nil, nil, err
	}
	return obj, resolved, nil
}

func newCredential() (string, [32]byte, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", [32]byte{}, fmt.Errorf("generate tool endpoint credential: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	return token, sha256.Sum256([]byte(token)), nil
}

func bearerToken(r *http.Request) (string, bool) {
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return "", false
	}
	token := strings.TrimSpace(auth[len(prefix):])
	return token, token != ""
}

func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="archie-tool-endpoint"`)
	http.Error(w, msg, http.StatusUnauthorized)
}

func (b *Binding) initServer() {
	opts := &sdk.ServerOptions{
		Logger: b.registry.log,
		Capabilities: &sdk.ServerCapabilities{
			Tools: &sdk.ToolCapabilities{},
		},
	}
	srv := sdk.NewServer(&sdk.Implementation{Name: "archie-tool-endpoint", Version: "1.0.0"}, opts)
	srv.AddReceivingMiddleware(b.policyMiddleware)
	for _, spec := range b.cfg.Tools {
		ct := b.tools[spec.ToolName]
		srv.AddTool(&sdk.Tool{
			Name:        ct.spec.ToolName,
			Description: ct.spec.Description,
			InputSchema: ct.schemaObj,
		}, func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return b.handleToolCall(ctx, ct, req)
		})
	}
	b.server = srv
	b.mcpHandler = sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server {
		if err := b.checkActive(); err != nil {
			return nil
		}
		return b.server
	}, &sdk.StreamableHTTPOptions{
		Logger:                     b.registry.log,
		DisableLocalhostProtection: true,
	})
}
