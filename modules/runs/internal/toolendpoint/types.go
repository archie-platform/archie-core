// Package toolendpoint serves per-run, token-authenticated MCP endpoints for
// sandboxed steps. Only the tools declared in a sandbox's judged policy are
// offered, every call is judged and recorded on the run, and all results are
// marked with untrusted provenance.
package toolendpoint

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/agentloop"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/judgement"
)

var (
	// ErrOutsidePolicy means a sandbox attempted to call a tool not in its
	// judged policy.
	ErrOutsidePolicy = errors.New("tool call is outside the judged tool set")
	// ErrOutcomeUnknown means a mutating action may have started in an earlier
	// attempt or returned an unconfirmed outcome.
	ErrOutcomeUnknown = errors.New("action outcome unknown")
	// ErrRevoked means the sandbox step ended and its credential was revoked.
	ErrRevoked = errors.New("tool endpoint credential revoked")
	// ErrExpired means the sandbox credential's lifetime elapsed.
	ErrExpired = errors.New("tool endpoint credential expired")
)

// ToolSpec describes one allowed tool exposed by a sandbox's MCP endpoint.
type ToolSpec struct {
	ToolName    string
	Connector   string
	Name        string
	Ref         string
	Kind        string
	Description string
	Schema      jsontext.Value
	ReadOnly    bool
	TrustLevel  string
	// LocalLookup optionally handles a built-in read-only lookup (such as
	// memory_past_incidents) instead of resolving through Toolbox.
	LocalLookup func(ctx context.Context, input jsontext.Value) (string, bool, error)
}

type compiledTool struct {
	spec      ToolSpec
	schema    *jsonschema.Resolved
	schemaObj map[string]any
}

// Finding records a policy violation observed on the tool endpoint.
type Finding struct {
	Tool   string    `json:"tool"`
	Input  string    `json:"input,omitzero"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// CallRecord summarizes one tool call handled by the endpoint.
type CallRecord struct {
	Position int64     `json:"position"`
	Key      string    `json:"key"`
	Tool     string    `json:"tool"`
	Kind     string    `json:"kind"`
	Outcome  string    `json:"outcome"`
	At       time.Time `json:"at"`
}

// RunContext bridges the endpoint to the owning durable run.
type RunContext interface {
	RunID() uuid.UUID
	Dry() bool
	NextKey(ctx context.Context) (pos int64, key string, err error)
	Begin(ctx context.Context, key string) (started bool, err error)
	AssessRequest(key, connector, action string, input jsontext.Value) judgement.Request
	MayExecute(d judgement.Decision) bool
	RecordCall(ctx context.Context, pos int64, entry agentloop.Entry) error
}

// Toolbox resolves connectors for declared lookups and actions.
type Toolbox interface {
	Tool(ctx context.Context, ref string) (connectors.Tool, bool)
}

// Judge assesses and executes concrete actions.
type Judge interface {
	Assess(ctx context.Context, req judgement.Request) (judgement.Decision, error)
	Execute(ctx context.Context, d judgement.Decision, input jsontext.Value, key string) (string, error)
}

// ProvenanceMarker wraps external tool results with their provenance metadata.
type ProvenanceMarker func(toolName, runID, step, output string) string

// Config configures one per-sandbox MCP endpoint binding.
type Config struct {
	Run      RunContext
	Step     string
	Toolbox  Toolbox
	Judge    Judge
	Tools    []ToolSpec
	ReadOnly bool
	Lifetime time.Duration
}
