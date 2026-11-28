package sessioncurator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/archie-platform/archie-core/internal/domain/curator"
	domainmemory "github.com/archie-platform/archie-core/internal/domain/memory"
	"github.com/archie-platform/archie-core/internal/prompts"
)

// Name is the identifier this curator registers under.
const Name = "session-memory"

// ActionExtracted records a session's extracted observations being
// written.
const ActionExtracted = "memory.extracted"

// ActionSkipped records a session that could not be attributed, with the
// reason.
const ActionSkipped = "memory.skipped"

// DefaultInterval is the check-in cadence used when nothing more
// specific configures one, matching skillcurator.DefaultInterval's
// convention (no per-curator interval config surface exists yet).
const DefaultInterval = time.Hour

const (
	// messageTailSize bounds how much of a session's history one pass reads,
	// deliberately generous against the model's context rather than tuned
	// tightly.
	messageTailSize = 40
	// maxObservationsPerSession caps how many facts one pass writes for
	// one session -- a prompt-precision problem to fix, not a limit to
	// quietly lift.
	maxObservationsPerSession = 5
	// defaultLookback is what an unset PassInput.Since resolves to (the
	// first pass, or the runtime declining to name a horizon).
	defaultLookback = 24 * time.Hour
)

// Curator implements domain/curator.CuratorEngine.
type Curator struct {
	interval   time.Duration
	engineName string
	host       curator.Registrar
}

// New builds a session-memory curator that checks in every interval and
// writes through the named memory engine.
func New(interval time.Duration, engineName string) *Curator {
	return &Curator{interval: interval, engineName: engineName}
}

func (c *Curator) Name() string    { return Name }
func (c *Curator) Version() string { return "1" }

func (c *Curator) Manifest() curator.Manifest {
	return curator.Manifest{
		Interval:      c.interval,
		OnInput:       true,
		Conversations: true,
		MemoryEngine:  c.engineName,
	}
}

func (c *Curator) Bind(host curator.Registrar) { c.host = host }

func (c *Curator) Start(context.Context) error { return nil }

func (c *Curator) Health(context.Context) curator.Health {
	return curator.Health{Status: curator.HealthHealthy}
}

func (c *Curator) Stop(context.Context) error { return nil }

// Check reports whether any session has been active since the effective
// lookback horizon. Cheap: a session list, no model call.
func (c *Curator) Check(ctx context.Context) (bool, error) {
	sessions, err := c.host.Conversations.RecentSessions(ctx, effectiveSince(time.Time{}, c.host.Clock.Now()))
	if err != nil {
		return false, err
	}
	return len(sessions) > 0, nil
}

// Pass extracts durable observations from every session active since the last
// pass (or defaultLookback on the first pass) and writes them through the bound
// memory engine.
func (c *Curator) Pass(ctx context.Context, in curator.PassInput) (curator.PassResult, error) {
	engine, ok := c.host.MemoryEngines.Get(c.engineName)
	if !ok {
		return curator.PassResult{}, fmt.Errorf("sessioncurator: memory engine %q not found", c.engineName)
	}

	since := effectiveSince(in.Since, c.host.Clock.Now())
	sessions, err := c.host.Conversations.RecentSessions(ctx, since)
	if err != nil {
		return curator.PassResult{}, err
	}

	var actions []curator.Action
	for _, sess := range sessions {
		action, err := c.reviewOne(ctx, engine, sess)
		if err != nil {
			return curator.PassResult{}, fmt.Errorf("session %q: %w", sess.ID, err)
		}
		if action != nil {
			actions = append(actions, *action)
		}
	}
	return curator.PassResult{Actions: actions}, nil
}

// effectiveSince resolves a zero PassInput.Since to defaultLookback
// before now, rather than the beginning of time -- extracting from a
// session's entire history on the first pass is exactly the unbounded
// cold-start cost Check exists to keep cheap.
func effectiveSince(since, now time.Time) time.Time {
	if since.IsZero() {
		return now.Add(-defaultLookback)
	}
	return since
}

// reviewOne extracts observations from one session and writes them as
// agent-user memory for its single participant. It returns nil when nothing
// was extracted, or a skip action when the session cannot be attributed.
func (c *Curator) reviewOne(ctx context.Context, engine domainmemory.MemoryEngine, sess curator.SessionRef) (*curator.Action, error) {
	msgs, err := c.host.Conversations.Messages(ctx, sess.ID, messageTailSize)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, nil
	}

	// Skip sessions without an agent before calling the model.
	if sess.AgentID == "" {
		return &curator.Action{
			At:     c.host.Clock.Now(),
			Type:   ActionSkipped,
			Detail: sess.ID,
			Reason: "no agent id: bot_user is unset (agent-user memory needs an agent and a user)",
		}, nil
	}

	participant, reason := sessionParticipant(msgs)
	if participant == "" {
		return &curator.Action{
			At:     c.host.Clock.Now(),
			Type:   ActionSkipped,
			Detail: sess.ID,
			Reason: reason,
		}, nil
	}

	// Agent-user scope is what chat turns read back, so it is both what the
	// model must not repeat and where new facts go.
	scope := domainmemory.Scope{
		Kind:  domainmemory.ScopeAgentUser,
		Agent: domainmemory.AgentID(sess.AgentID),
		User:  domainmemory.IdentityID(participant),
	}
	known, err := knownFacts(ctx, engine, scope)
	if err != nil {
		return nil, err
	}
	text, err := c.askModel(ctx, msgs, known)
	if err != nil {
		// A real model-call failure (provider down, timeout) is a Pass
		// error: it says nothing about whether this session had anything
		// worth extracting, unlike an unparseable response below.
		return nil, err
	}
	facts, err := parseFacts(text)
	if err != nil {
		// A response that doesn't parse is "nothing extracted", not a
		// pass failure -- the next pass tries again, and this is a
		// curator, not a build gate.
		return nil, nil //nolint:nilerr // documented above: a parse failure degrades to a no-op for this session, not a Pass error
	}
	if len(facts) == 0 {
		return nil, nil
	}
	if len(facts) > maxObservationsPerSession {
		facts = facts[:maxObservationsPerSession]
	}

	for _, fact := range facts {
		if _, err := engine.Create(ctx, domainmemory.NewRecord{
			Scope:      scope,
			Kind:       "note",
			Content:    fact,
			Author:     Name,
			OriginUser: domainmemory.IdentityID(participant),
			Source:     sess.ID,
		}); err != nil {
			return nil, err
		}
	}

	return &curator.Action{
		At:     c.host.Clock.Now(),
		Type:   ActionExtracted,
		Detail: fmt.Sprintf("%s: wrote %d observation(s)", sess.ID, len(facts)),
		Reason: "session active since last pass",
	}, nil
}

// sessionParticipant returns the session's single user-role sender, or why
// there is none. Any user message without a sender makes the session
// unattributable.
func sessionParticipant(msgs []curator.ConversationMessage) (participant, reason string) {
	senders := make(map[string]struct{})
	unidentified := 0
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		if m.SenderID == "" {
			unidentified++
			continue
		}
		senders[m.SenderID] = struct{}{}
	}

	if unidentified > 0 {
		return "", fmt.Sprintf("no single participant: %d distinct sender(s), %d unidentified user message(s)", len(senders), unidentified)
	}
	if len(senders) == 1 {
		for id := range senders {
			return id, ""
		}
	}
	return "", fmt.Sprintf("no single participant: %d distinct sender(s)", len(senders))
}

// askModel sends msgs plus the extraction instruction and returns the
// model's raw response text. A non-nil error here is a real failure
// (provider down, timeout) -- distinct from parseFacts failing on a
// response that came back but wasn't valid JSON.
func (c *Curator) askModel(ctx context.Context, msgs []curator.ConversationMessage, known []string) (string, error) {
	chatMsgs := make([]curator.Message, 0, len(msgs)+1)
	chatMsgs = append(chatMsgs, curator.Message{Role: "system", Content: prompts.SessionMemory(known)})
	for _, m := range msgs {
		chatMsgs = append(chatMsgs, curator.Message{Role: m.Role, Content: m.Content})
	}

	res, err := c.host.LLM.Chat(ctx, curator.ChatRequest{Model: c.host.Model, Messages: chatMsgs})
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

// knownFactsBytes bounds the remembered facts shown to the model, newest
// first, so a large memory cannot crowd out the excerpt being reviewed.
const knownFactsBytes = 8 << 10

// knownFacts returns the newest facts already remembered in scope, up to
// knownFactsBytes.
func knownFacts(ctx context.Context, engine domainmemory.MemoryEngine, scope domainmemory.Scope) ([]string, error) {
	records, err := engine.Query(ctx, domainmemory.Query{Scopes: []domainmemory.Scope{scope}, Limit: 200})
	if err != nil {
		return nil, fmt.Errorf("sessioncurator: read remembered facts: %w", err)
	}
	var known []string
	size := 0
	for _, r := range records {
		size += len(r.Content)
		if size > knownFactsBytes {
			break
		}
		known = append(known, r.Content)
	}
	return known, nil
}

// parseFacts parses the model's response as a JSON array of strings.
func parseFacts(text string) ([]string, error) {
	var facts []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &facts); err != nil {
		return nil, err
	}
	return facts, nil
}
