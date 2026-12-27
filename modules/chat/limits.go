package chat

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/chat"

	"github.com/archie-platform/archie-core/modules/chat/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
)

// maxConsecutiveIdenticalToolCalls is how many identical canonical tool calls
// in a row a single turn may run before the loop breaker refuses the next one.
const maxConsecutiveIdenticalToolCalls = 2

var (
	// errTurnTokenBudget ends a turn when its per-turn token cap is spent or
	// the model stops at MaxTokens.
	errTurnTokenBudget = errors.New("this turn reached its token budget; start a new message to continue")
	// errToolLoop refuses a tool call repeated more than twice in a row with
	// the same canonical input.
	errToolLoop = errors.New("the same tool call was repeated too many times in a row; stop and try another approach")
	// errTurnEffectLimit refuses a mutating tool call once the turn has used
	// its cumulative effect bound.
	errTurnEffectLimit = errors.New("this turn reached its limit on changing tool calls")
	// errRateLimitStoreUnavailable fails closed when durable usage limits or
	// settings cannot be read or updated.
	errRateLimitStoreUnavailable = errors.New("chat usage limits can't be checked right now; try again shortly")
)

// turnGuard enforces per-turn budgets, consecutive identical-call loop
// detection, cumulative mutating effect bounds and a latched circuit breaker.
type turnGuard struct {
	mu          sync.Mutex
	limits      governance.ChatLimits
	spentInput  int64
	spentOutput int64
	spentTotal  int64
	lastDigest  string
	repeatCount int
	effects     int
	breaker     error
}

func newTurnGuard(limits governance.ChatLimits) *turnGuard {
	return &turnGuard{limits: limits}
}

func (g *turnGuard) tripped() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.breaker
}

func (g *turnGuard) trip(err error) {
	if err == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.breaker == nil {
		g.breaker = err
	}
}

func (g *turnGuard) remainingTokens() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	rem := int64(g.limits.TurnTokens) - g.spentTotal
	if rem <= 0 {
		return 0
	}
	return int(rem)
}

func (g *turnGuard) maxTokensFor(modelMaxOutput int) int {
	rem := g.remainingTokens()
	if rem <= 0 {
		return 0
	}
	if modelMaxOutput > 0 && modelMaxOutput < rem {
		return modelMaxOutput
	}
	return rem
}

func (g *turnGuard) recordTokens(in, out, total int64) (exhausted bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.spentInput += in
	g.spentOutput += out
	g.spentTotal += total
	if g.limits.TurnTokens > 0 && g.spentTotal >= int64(g.limits.TurnTokens) {
		if g.breaker == nil {
			g.breaker = errTurnTokenBudget
		}
		return true
	}
	return false
}

func (g *turnGuard) tokenTotals() (input, output int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.spentInput, g.spentOutput
}

// checkLoop refuses more than maxConsecutiveIdenticalToolCalls consecutive
// tool calls with the same canonical digest.
func (g *turnGuard) checkLoop(name, input string) error {
	digest := connectors.Digest(name, canonicalInput(input))
	g.mu.Lock()
	defer g.mu.Unlock()
	if digest == g.lastDigest {
		g.repeatCount++
	} else {
		g.lastDigest = digest
		g.repeatCount = 1
	}
	if g.repeatCount > maxConsecutiveIdenticalToolCalls {
		return errToolLoop
	}
	return nil
}

// takeEffect enforces the turn's cumulative bound on mutating tool calls.
func (g *turnGuard) takeEffect() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.limits.EffectsPerTurn > 0 && g.effects >= g.limits.EffectsPerTurn {
		return errTurnEffectLimit
	}
	g.effects++
	return nil
}

func canonicalInput(input string) jsontext.Value {
	if strings.TrimSpace(input) == "" {
		return jsontext.Value("{}")
	}
	return jsontext.Value(input)
}

func usageTotal(u chat.Usage) int64 {
	if u.TotalTokens > 0 {
		return int64(u.TotalTokens)
	}
	return int64(u.PromptTokens) + int64(u.CompletionTokens)
}

func (m *Module) now() time.Time {
	if m.clock != nil {
		return m.clock()
	}
	return time.Now()
}

func hourWindow(at time.Time) time.Time { return at.UTC().Truncate(time.Hour) }

func dayWindow(at time.Time) time.Time { return at.UTC().Truncate(24 * time.Hour) }

func (m *Module) chatLimits(ctx context.Context, d Deps) (governance.ChatLimits, error) {
	if d.Settings == nil {
		return governance.DefaultChatLimits(), nil
	}
	limits, err := d.Settings.ChatLimits(ctx)
	if err != nil {
		return governance.ChatLimits{}, err
	}
	return limits, nil
}

// checkTurnAdmission enforces daily token budgets and reserves an hourly turn
// slot before a turn is stored. Any store or settings failure fails closed.
func (m *Module) checkTurnAdmission(ctx context.Context, owner string) error {
	if m.store == nil || owner == "" {
		return errRateLimitStoreUnavailable
	}
	d, _ := m.uses()
	limits, err := m.chatLimits(ctx, d)
	if err != nil {
		return err
	}
	now := m.now()
	if err := m.store.UsageOverLimit(ctx, m.orgID, owner, store.MetricTokens, dayWindow(now),
		limits.PersonTokensPerDay, limits.OrgTokensPerDay); err != nil {
		return err
	}
	return m.store.ReserveUsage(ctx, m.orgID, owner, store.MetricTurns, hourWindow(now),
		1, int64(limits.PersonTurnsPerHour), int64(limits.OrgTurnsPerHour))
}

// checkDailyTokens refuses a turn or model step once the person's or
// organisation's daily token cap is spent, or when the store is unavailable.
func (m *Module) checkDailyTokens(ctx context.Context, owner string, limits governance.ChatLimits) error {
	if m.store == nil || owner == "" {
		return errRateLimitStoreUnavailable
	}
	return m.store.UsageOverLimit(ctx, m.orgID, owner, store.MetricTokens, dayWindow(m.now()),
		limits.PersonTokensPerDay, limits.OrgTokensPerDay)
}

// reserveToolCall atomically reserves an hourly tool-call slot for owner and
// the organisation. Any store or settings failure fails closed.
func (m *Module) reserveToolCall(ctx context.Context, d Deps, owner string) error {
	if owner == "" {
		if p, ok := governance.PrincipalFromContext(ctx); ok {
			owner = string(p.IdentityID)
		}
	}
	if m.store == nil || owner == "" {
		return errRateLimitStoreUnavailable
	}
	limits, err := m.chatLimits(ctx, d)
	if err != nil {
		return err
	}
	return m.store.ReserveUsage(ctx, m.orgID, owner, store.MetricToolCalls, hourWindow(m.now()),
		1, int64(limits.PersonToolCallsPerHour), int64(limits.OrgToolCallsPerHour))
}

// recordStepUsage persists one model step's token spend and updates the turn
// guard. A store failure trips the circuit breaker so no further steps run.
func (m *Module) recordStepUsage(ctx context.Context, owner string, guard *turnGuard, u chat.Usage) {
	if guard == nil {
		return
	}
	total := usageTotal(u)
	if total <= 0 {
		return
	}
	guard.recordTokens(int64(u.PromptTokens), int64(u.CompletionTokens), total)
	if m.store == nil || owner == "" {
		guard.trip(errRateLimitStoreUnavailable)
		return
	}
	day := dayWindow(m.now())
	if err := m.store.AddUsage(context.WithoutCancel(ctx), m.orgID, owner, store.MetricTokens, day, total); err != nil {
		m.log.ErrorContext(ctx, "record chat token usage", "error", err)
		guard.trip(errRateLimitStoreUnavailable)
		return
	}
	if err := m.store.UsageOverLimit(context.WithoutCancel(ctx), m.orgID, owner, store.MetricTokens, day,
		guard.limits.PersonTokensPerDay, guard.limits.OrgTokensPerDay); err != nil {
		guard.trip(err)
	}
}

// turnCancelled reports whether the turn has been cancelled locally or in the
// store. A store read error fails closed so a turn cannot outrun a cancellation.
func (m *Module) turnCancelled(ctx context.Context, t store.Turn) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.Cancel {
		return context.Canceled
	}
	if m.store == nil || t.ID == uuid.Nil || t.Owner == "" {
		return nil
	}
	cur, err := m.store.Turn(ctx, m.orgID, t.Owner, t.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if cur.Cancel {
		return context.Canceled
	}
	return nil
}

// beforeTool applies the cancellation, circuit breaker, loop detector,
// cumulative effect bound and durable hourly rate limit before running a tool.
func (m *Module) beforeTool(ctx context.Context, d Deps, t store.Turn, guard *turnGuard, name, input string, mutating bool) error {
	if err := m.turnCancelled(ctx, t); err != nil {
		return err
	}
	if err := checkTurnGuard(guard, name, input, mutating); err != nil {
		return err
	}
	if err := m.reserveToolCall(ctx, d, t.Owner); err != nil {
		if _, ok := errors.AsType[*store.RateLimitError](err); !ok {
			m.log.ErrorContext(ctx, "reserve chat tool call", "tool", name, "error", err)
			if guard != nil {
				guard.trip(errRateLimitStoreUnavailable)
			}
			return errRateLimitStoreUnavailable
		}
		return err
	}
	return nil
}

func checkTurnGuard(guard *turnGuard, name, input string, mutating bool) error {
	if guard == nil {
		return nil
	}
	if err := guard.tripped(); err != nil {
		return err
	}
	if err := guard.checkLoop(name, input); err != nil {
		return err
	}
	if mutating {
		return guard.takeEffect()
	}
	return nil
}

// meteredStream wraps a provider stream so each step's token usage is recorded
// synchronously when the stream ends, before ai-sdk can start another step.
type meteredStream struct {
	chat.Stream
	record func(chat.Usage)
	usage  *chat.Usage
	once   sync.Once
}

func (s *meteredStream) Next(ctx context.Context) (chat.Chunk, error) {
	c, err := s.Stream.Next(ctx)
	if c.Usage != nil {
		u := *c.Usage
		s.usage = &u
	}
	if errors.Is(err, io.EOF) {
		s.commit()
	}
	return c, err
}

func (s *meteredStream) Close() error {
	s.commit()
	return s.Stream.Close()
}

func (s *meteredStream) commit() {
	s.once.Do(func() {
		if s.usage != nil && s.record != nil {
			s.record(*s.usage)
		}
	})
}
