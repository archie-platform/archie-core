package toolendpoint

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"slices"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Binding is one sandbox step's live MCP endpoint and credential.
type Binding struct {
	id        string
	token     string
	tokenHash [32]byte
	expiresAt time.Time
	registry  *Registry
	cfg       Config
	tools     map[string]compiledTool

	server     *sdk.Server
	mcpHandler *sdk.StreamableHTTPHandler

	// bindCtx tracks whether this binding is still open so in-flight tool
	// calls stop as soon as the step ends or is revoked.
	bindCtx   context.Context //nolint:containedctx // cancelled on Revoke to stop in-flight MCP calls
	cancel    context.CancelFunc
	stopAfter func() bool
	done      chan struct{}
	once      sync.Once
	now       func() time.Time

	mu             sync.Mutex
	findings       []Finding
	calls          []CallRecord
	outcomeUnknown bool
}

// ID returns the unique identifier for this binding.
func (b *Binding) ID() string { return b.id }

// Token returns the bearer credential issued for this sandbox step.
func (b *Binding) Token() string { return b.token }

// ExpiresAt returns when this binding's credential expires, or zero if it
// expires only when revoked or when its context ends.
func (b *Binding) ExpiresAt() time.Time { return b.expiresAt }

// Handler returns an http.Handler serving only this binding, enforcing bearer
// authentication, expiry, and revocation.
func (b *Binding) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r)
		if !ok {
			unauthorized(w, "missing or malformed bearer credential")
			return
		}
		sum := sha256.Sum256([]byte(token))
		if subtle.ConstantTimeCompare(sum[:], b.tokenHash[:]) != 1 {
			unauthorized(w, "credential not recognized")
			return
		}
		if err := b.checkActive(); err != nil {
			b.Revoke()
			unauthorized(w, err.Error())
			return
		}
		b.mcpHandler.ServeHTTP(w, r)
	})
}

// Findings returns a snapshot of policy-violation findings recorded for this
// binding.
func (b *Binding) Findings() []Finding {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.findings)
}

// Calls returns a snapshot of tool calls processed by this binding.
func (b *Binding) Calls() []CallRecord {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

// OutcomeUnknown reports whether any mutating action through this binding ended
// with an unconfirmed outcome (R15).
func (b *Binding) OutcomeUnknown() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.outcomeUnknown
}

// Revoke immediately invalidates the binding's credential, stops active MCP
// sessions, and removes it from its registry.
func (b *Binding) Revoke() {
	b.once.Do(func() {
		if b.stopAfter != nil {
			b.stopAfter()
		}
		b.cancel()
		b.registry.remove(b.tokenHash)
		if b.server != nil {
			for ss := range b.server.Sessions() {
				_ = ss.Close()
			}
		}
		close(b.done)
	})
}

// Close revokes the binding and implements io.Closer.
func (b *Binding) Close() error {
	b.Revoke()
	return nil
}

func (b *Binding) checkActive() error {
	select {
	case <-b.done:
		return ErrRevoked
	default:
	}
	if !b.expiresAt.IsZero() && b.now().UTC().After(b.expiresAt) {
		return ErrExpired
	}
	if err := b.bindCtx.Err(); err != nil {
		return ErrRevoked
	}
	return nil
}

func (b *Binding) recordFinding(f Finding) {
	b.mu.Lock()
	b.findings = append(b.findings, f)
	b.mu.Unlock()
}

func (b *Binding) recordCallSummary(rec CallRecord) {
	b.mu.Lock()
	b.calls = append(b.calls, rec)
	b.mu.Unlock()
}

func (b *Binding) markUnknown() {
	b.mu.Lock()
	b.outcomeUnknown = true
	b.mu.Unlock()
}
