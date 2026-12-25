package connectors

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// GuardRequest is one concrete action put to a guard.
type GuardRequest struct {
	Connector   string
	Name        string
	Input       []byte
	Digest      string
	Target      Target
	Effect      Effect
	RunID       string
	DecisionKey string
	// Deadline is how long the host waits; the caller's context enforces it.
	Deadline time.Duration
	At       time.Time
	// Diagnosis and Evidence are what the proposing agent concluded and read.
	Diagnosis string
	Evidence  []GuardEvidence
}

// GuardEvidence is one tool result the agent read.
type GuardEvidence struct {
	Source string
	Text   string
}

// GuardFinding is one thing a guard noticed. Strength is "weak", "moderate"
// or "strong", or empty when the guard didn't say.
type GuardFinding struct {
	Text     string
	Evidence string
	Strength string
}

// GuardAnswer is a guard package's verdict. Ceiling is 1 (act quietly) to 5
// (never), or 0 when the guard gave none.
type GuardAnswer struct {
	Ceiling    int
	Findings   []GuardFinding
	BlindSpots []string
}

// GuardClient puts one action to a guard.
type GuardClient interface {
	Judge(ctx context.Context, r GuardRequest) (GuardAnswer, error)
}

// Guard is a running guard package.
type Guard struct {
	id       uuid.UUID
	name     string
	version  string
	digest   string
	advisory bool
	values   map[string]string
	settings []Setting
	client   GuardClient
}

// NewGuard wraps a client of a guard. digest is the package digest
// recorded with every verdict.
func NewGuard(name, version, digest string, advisory bool, values map[string]string, settings []Setting, client GuardClient) *Guard {
	return &Guard{
		name: name, version: version, digest: digest, advisory: advisory,
		values: values, settings: settings, client: client,
	}
}

// ID is the guard installation's stable UUID, or uuid.Nil when constructed
// without an installation.
func (g *Guard) ID() uuid.UUID { return g.id }

// Name is the guard's name in verdicts.
func (g *Guard) Name() string { return g.name }

// Version is the guard's own release, as it described itself.
func (g *Guard) Version() string { return g.version }

// Digest is the SHA-256 of the package that is running.
func (g *Guard) Digest() string { return g.digest }

// Advisory says the guard's verdicts set no ceiling.
func (g *Guard) Advisory() bool { return g.advisory }

// SettingsSchema is what the guard declared an operator enters, including the
// judge it asks.
func (g *Guard) SettingsSchema() []Setting { return g.settings }

// Settings is what the guard was configured with. A secret is the reference
// the guard resolves, never its value.
func (g *Guard) Settings() map[string]string { return g.values }

// Judge asks the guard about one action. ctx bounds the wait.
func (g *Guard) Judge(ctx context.Context, r GuardRequest) (GuardAnswer, error) {
	if g.client == nil {
		return GuardAnswer{}, fmt.Errorf("guard %q isn't running", g.name)
	}
	a, err := g.client.Judge(ctx, r)
	if err != nil {
		return GuardAnswer{}, fmt.Errorf("guard %q: %w", g.name, err)
	}
	return a, nil
}
