package chat

import (
	"context"
	"errors"

	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/core"

	"github.com/archie-platform/archie-core/modules/chat/internal/store"
)

// errToolsChanged ends a turn whose offered tools a later model request may no
// longer show: access was withdrawn, the policy chain went away, or a
// connector stopped. The operator can send the message again with what remains.
var errToolsChanged = errors.New("this conversation's tools changed or are unavailable; send the message again")

// guardedProvider re-checks the turn's offered tools before every model
// request. The stream client builds the wire tool schemas once, so a tool that
// is no longer permitted must stop the turn rather than be omitted silently: a
// request that carried it would still describe it to the model.
type guardedProvider struct {
	chat.Provider
	m       *Module
	d       Deps
	t       store.Turn
	offered core.ToolSet
	guard   *turnGuard
}

func (p guardedProvider) ChatStream(ctx context.Context, req chat.Request) (chat.Stream, error) {
	ctx, req, err := p.prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	stream, err := p.Provider.ChatStream(ctx, req)
	if err != nil || p.guard == nil || stream == nil {
		return stream, err
	}
	return &meteredStream{
		Stream: stream,
		record: func(u chat.Usage) { p.m.recordStepUsage(ctx, p.t.Owner, p.guard, u) },
	}, nil
}

func (p guardedProvider) Chat(ctx context.Context, req chat.Request) (chat.Response, error) {
	ctx, req, err := p.prepare(ctx, req)
	if err != nil {
		return chat.Response{}, err
	}
	resp, err := p.Provider.Chat(ctx, req)
	if err == nil && p.guard != nil {
		p.m.recordStepUsage(ctx, p.t.Owner, p.guard, resp.Usage)
	}
	return resp, err
}

// prepare checks cancellation, circuit-breaker and token budgets, clamps
// req.MaxTokens to the remaining turn budget, and confirms every offered tool
// is still permitted and declared before sending the request.
func (p guardedProvider) prepare(ctx context.Context, req chat.Request) (context.Context, chat.Request, error) {
	if err := p.m.turnCancelled(ctx, p.t); err != nil {
		return nil, req, err
	}
	var err error
	if req, err = p.applyBudget(ctx, req); err != nil {
		return nil, req, err
	}
	ctx, err = p.refresh(ctx)
	if err != nil {
		return nil, req, err
	}
	return ctx, req, nil
}

func (p guardedProvider) applyBudget(ctx context.Context, req chat.Request) (chat.Request, error) {
	if p.guard == nil {
		return req, nil
	}
	if err := p.guard.tripped(); err != nil {
		return req, err
	}
	if err := p.m.checkDailyTokens(ctx, p.t.Owner, p.guard.limits); err != nil {
		if _, ok := errors.AsType[*store.RateLimitError](err); ok {
			p.guard.trip(err)
			return req, err
		}
		p.guard.trip(errRateLimitStoreUnavailable)
		return req, errRateLimitStoreUnavailable
	}
	maxOut := p.guard.maxTokensFor(req.MaxTokens)
	if maxOut <= 0 {
		p.guard.trip(errTurnTokenBudget)
		return req, errTurnTokenBudget
	}
	req.MaxTokens = maxOut
	return req, nil
}

// refresh acts as the conversation's owner now and confirms every offered tool
// is still permitted and declared. A missing tool ends the turn before the
// request is made, so the model never sees a stale schema or summary grow.
func (p guardedProvider) refresh(ctx context.Context) (context.Context, error) {
	ctx, err := p.m.actingAs(ctx, p.d, p.t.Owner)
	if err != nil {
		return nil, err
	}
	current := p.m.tools(ctx, p.d, p.t)
	for name := range p.offered {
		if _, ok := current[name]; !ok {
			return nil, errToolsChanged
		}
	}
	return ctx, nil
}
