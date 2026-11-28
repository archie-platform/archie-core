package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/archie-platform/archie-core/internal/domain/storecontract"
	"github.com/archie-platform/archie-core/internal/domain/workflow"
	workflowtask "github.com/archie-platform/archie-core/internal/domain/workflow/task"
	"github.com/archie-platform/archie-core/internal/domain/workintake"
	"github.com/archie-platform/archie-core/internal/eventbus"
	"github.com/archie-platform/archie-core/internal/events"
	"github.com/archie-platform/archie-core/internal/natsrpc"
)

// ReactionSource is the pull surface the reaction consumer needs: fetch one
// message from the reaction stream, or eventbus.ErrNoMessage when it is
// drained. Narrow on purpose -- the consumer never publishes and never
// subscribes.
type ReactionSource interface {
	Fetch(ctx context.Context) (eventbus.Message, error)
}

// maxReactionsPerCycle bounds one drain pass. Reactions are row updates, not
// agent runs, but an unbounded drain could hold the dispatch loop hostage
// behind a burst; anything past the bound waits for the next cycle.
const maxReactionsPerCycle = 32

// remediableReviewStates are the review states a remediation unit addresses.
// approved is a decision-5 exclusion (recording, not remediating; merging
// stays an operator action) and dismissed is withdrawn feedback.
var remediableReviewStates = map[string]bool{
	"requested_changes": true,
	"commented":         true,
}

// reactionConsumer turns forge review reactions on Archie-owned PRs into queued
// remediate runs.
type reactionConsumer struct {
	lookup       workintake.ReviewTaskLookup
	remediations storecontract.RemediationStarter
	events       interface {
		InsertEvent(context.Context, events.Event) (int64, error)
	}
	botUser func(*workflowtask.Task) string
	log     *slog.Logger
	dropped int64
}

func newReactionConsumer(
	lookup workintake.ReviewTaskLookup,
	remediations storecontract.RemediationStarter,
	recorder interface {
		InsertEvent(context.Context, events.Event) (int64, error)
	},
	botUser func(*workflowtask.Task) string,
	log *slog.Logger,
) *reactionConsumer {
	return &reactionConsumer{lookup: lookup, remediations: remediations, events: recorder, botUser: botUser, log: log}
}

// drain fetches and handles reactions until the stream is idle or the
// per-cycle bound is reached, returning how many messages it handled.
func (c *reactionConsumer) drain(ctx context.Context, src ReactionSource, limit int) (int, error) {
	handled := 0
	for handled < limit {
		msg, err := src.Fetch(ctx)
		if err != nil {
			if errors.Is(err, eventbus.ErrNoMessage) {
				return handled, nil
			}
			return handled, fmt.Errorf("fetch reaction: %w", err)
		}
		if ctx.Err() != nil {
			return handled, ctx.Err()
		}
		c.handle(ctx, msg)
		handled++
	}
	return handled, nil
}

// handle processes one reaction to a terminal outcome: Ack on every decided
// path (drop, dedup, or work queued), Nak only on a transient store failure
// the next delivery can succeed against.
func (c *reactionConsumer) handle(ctx context.Context, msg eventbus.Message) {
	ctx, span := natsrpc.StartConsumer(ctx, msg.Subject(), msg.Header())
	defer span.End()
	envelope, err := workintake.DecodeReviewComment(msg.Data())
	if err != nil {
		c.log.ErrorContext(ctx, "review reaction decode failed", "subject", msg.Subject(), "err", err)
		c.settle(ctx, "ack", msg.Ack) // it will never decode on redelivery
		return
	}

	task, err := c.lookup.OpenTaskByPR(ctx, envelope.Owner, envelope.Repo, envelope.PRNumber)
	if err != nil {
		c.log.ErrorContext(ctx, "review reaction lookup failed", "owner", envelope.Owner, "repo", envelope.Repo, "pr", envelope.PRNumber, "err", err)
		c.settle(ctx, "nak", msg.Nak)
		return
	}
	if task == nil {
		// The resolver counts this: a reaction that does not resolve to a
		// live task Archie owns is dropped, never work.
		c.drop(ctx, msg, "no live task owns this PR")
		return
	}
	if c.botUser(task) != "" && envelope.Author == c.botUser(task) {
		// Decision 5: only Archie's own comments are excluded, so its
		// ReplyToReview replies never retrigger it. Every other author --
		// human or bot -- is actionable.
		c.drop(ctx, msg, "reaction is archie's own comment")
		return
	}

	switch envelope.Kind {
	case workintake.ReviewReactionReview:
		c.handleReview(ctx, msg, task, envelope)
	case workintake.ReviewReactionComment:
		c.handleComment(ctx, msg, task, envelope)
	default:
		c.drop(ctx, msg, "unknown reaction kind")
	}
}

func (c *reactionConsumer) handleReview(ctx context.Context, msg eventbus.Message, task *workflowtask.Task, e workintake.ReviewCommentEnvelope) {
	if e.State == "approved" {
		// No remediation, and never auto-merge (decision 5): the approval is
		// recorded on the task's timeline.
		c.recordApproval(ctx, msg, task, e)
		return
	}
	if !remediableReviewStates[e.State] {
		c.drop(ctx, msg, fmt.Sprintf("review state %q does not trigger remediation", e.State))
		return
	}

	unit := workflow.ReviewUnit{ReviewID: e.ReviewID, Author: e.Author, State: e.State, Body: e.Body}
	payload, err := workflow.EncodeReviewUnit(unit)
	if err != nil {
		c.log.ErrorContext(ctx, "review unit encode failed", "task", task.ID, "err", err)
		c.settle(ctx, "nak", msg.Nak)
		return
	}
	if err := c.remediations.BeginRemediation(ctx, task.ID, payload); err != nil {
		if errors.Is(err, storecontract.ErrStaleTransition) {
			// The task left the states a remediation can start or queue
			// behind, so the reaction resolves to no work. A review that
			// arrives mid-run is absorbed by the store, not dropped here.
			c.log.DebugContext(ctx, "task does not accept remediation", "task", task.ID, "review", e.ReviewID)
			c.settle(ctx, "ack", msg.Ack)
			return
		}
		c.log.ErrorContext(ctx, "BeginRemediation failed", "task", task.ID, "err", err)
		c.settle(ctx, "nak", msg.Nak)
		return
	}
	c.log.InfoContext(ctx, "review reaction queued a remediation", "task", task.ID, "pr", fmt.Sprintf("%s/%s#%d", e.Owner, e.Repo, e.PRNumber), "review", e.ReviewID, "state", e.State)
	c.settle(ctx, "ack", msg.Ack)
}

func (c *reactionConsumer) handleComment(ctx context.Context, msg eventbus.Message, task *workflowtask.Task, e workintake.ReviewCommentEnvelope) {
	if e.ReviewID == 0 {
		// Decision 5: a standalone comment with no parent review is its own
		// unit of one.
		unit := workflow.ReviewUnit{Comments: []workflow.ReviewUnitComment{{
			CommentID: e.CommentID, Path: e.Path, Line: e.Line, Body: e.Body,
		}}}
		payload, err := workflow.EncodeReviewUnit(unit)
		if err != nil {
			c.log.ErrorContext(ctx, "review unit encode failed", "task", task.ID, "err", err)
			c.settle(ctx, "nak", msg.Nak)
			return
		}
		if err := c.remediations.BeginRemediation(ctx, task.ID, payload); err != nil {
			if errors.Is(err, storecontract.ErrStaleTransition) {
				c.settle(ctx, "ack", msg.Ack)
				return
			}
			c.log.ErrorContext(ctx, "BeginRemediation failed", "task", task.ID, "err", err)
			c.settle(ctx, "nak", msg.Nak)
			return
		}
		c.settle(ctx, "ack", msg.Ack)
		return
	}

	// A comment with a parent review is collected into that review's unit
	// while the unit is unclaimed: the queued active unit, or one waiting
	// behind a running remediation. A claimed unit's input is frozen, so a
	// late comment is dropped and the round cap bounds the exchange if the
	// reviewer re-reviews.
	payload, err := workflow.EncodeReviewUnit(workflow.ReviewUnit{
		ReviewID: e.ReviewID,
		Comments: []workflow.ReviewUnitComment{{CommentID: e.CommentID, Path: e.Path, Line: e.Line, Body: e.Body}},
	})
	if err != nil {
		c.log.ErrorContext(ctx, "review unit encode failed", "task", task.ID, "err", err)
		c.settle(ctx, "nak", msg.Nak)
		return
	}
	if err := c.remediations.UpdateReviewPayload(ctx, task.ID, payload); err != nil {
		if errors.Is(err, storecontract.ErrStaleTransition) {
			c.drop(ctx, msg, "parent review's unit is no longer pending")
			return
		}
		c.log.ErrorContext(ctx, "UpdateReviewPayload failed", "task", task.ID, "err", err)
		c.settle(ctx, "nak", msg.Nak)
		return
	}
	c.settle(ctx, "ack", msg.Ack)
}

func (c *reactionConsumer) recordApproval(ctx context.Context, msg eventbus.Message, task *workflowtask.Task, e workintake.ReviewCommentEnvelope) {
	if _, err := c.events.InsertEvent(ctx, events.Event{
		TaskID: task.ID, Kind: events.KindReviewApproved,
		Detail: fmt.Sprintf("%s approved pull request #%d", e.Author, e.PRNumber),
		Data:   map[string]any{"review_id": e.ReviewID, "author": e.Author, "pr_number": e.PRNumber},
	}); err != nil {
		c.log.ErrorContext(ctx, "record approval failed", "task", task.ID, "err", err)
		c.settle(ctx, "nak", msg.Nak)
		return
	}
	c.settle(ctx, "ack", msg.Ack)
}

func (c *reactionConsumer) drop(ctx context.Context, msg eventbus.Message, reason string) {
	c.dropped++
	c.log.InfoContext(ctx, "review reaction dropped", "subject", msg.Subject(), "reason", reason)
	c.settle(ctx, "ack", msg.Ack)
}

// settle runs one ack or nak. A failure leaves the message for JetStream to
// redeliver, so it is logged here rather than returned to the drain loop.
func (c *reactionConsumer) settle(ctx context.Context, how string, fn func() error) {
	if err := fn(); err != nil {
		c.log.WarnContext(ctx, "settle reaction message", "how", how, "err", err)
	}
}
