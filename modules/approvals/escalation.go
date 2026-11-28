package approvals

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/deliveries"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
)

// ChangeRequests manages external change requests for actions that require them.
type ChangeRequests interface {
	// Open must be idempotent for the same approval request.
	Open(ctx context.Context, r Request) error
	// Withdraw withdraws r's change request if it is still open.
	Withdraw(ctx context.Context, r Request) error
}

// UseChangeRequests configures the change-request connector. Without one,
// approval requests still go to the approvers' channels.
func (m *Module) UseChangeRequests(c ChangeRequests) { m.changes = c }

// Escalate advances a pending request to step n. It sets the step's deadline
// relative to the time of escalation and routes the escalated prompt (or
// notice for change-request approvals) to the next approver.
func (m *Module) Escalate(ctx context.Context, id uuid.UUID, n int, to governance.PathStep) error {
	row, err := m.reqStore().ByID(ctx, m.orgID, id)
	if err != nil {
		return err
	}
	if row.State != StatePending {
		return nil
	}
	until := m.now().UTC().Add(to.Deadline())
	who := "the next person on the escalation path"
	if to.Name != "" {
		who = to.Name
	}
	key := row.Key + ":escalated:" + strconv.Itoa(n)
	title := "Approval escalated: " + named(row)
	body := "No one responded before the previous deadline. Next approver: " + who + ". Response deadline: " + until.Format("2006-01-02 15:04 UTC") + ". " + row.Summary
	// Send the prompt or notice before updating the request. If the update
	// fails, retrying with the same key won't duplicate the delivery.
	if row.ChangeRequest {
		if err := m.tell.Notify(ctx, deliveries.Notification{
			RunID: row.RunID, Key: key, RecipientID: to.Account, Title: title, Body: body,
		}); err != nil {
			return err
		}
	} else {
		if err := m.tell.Ask(ctx, deliveries.ApprovalRequest{
			RunID: row.RunID, RequestID: row.ID, Key: key, RecipientID: to.Account,
			Title: title, Body: body, ExpiresAt: until,
		}); err != nil {
			return err
		}
	}
	if _, _, err := m.reqStore().Escalate(ctx, m.orgID, id, n, until, to.Account); err != nil {
		return err
	}
	m.log.InfoContext(ctx, "approval request escalated", "request", id, "step", n)
	return nil
}

// Accept counts an approval towards an increase in autonomy just before the
// action runs. Each approval counts at most once; discarded approvals do not count.
func (m *Module) Accept(ctx context.Context, id uuid.UUID) error {
	row, counted, err := m.reqStore().Count(ctx, m.orgID, id)
	if err != nil || !counted {
		return err
	}
	return m.learn(ctx, row, Answer{
		RequestID: row.ID, Approved: true, By: row.AnsweredBy.String, ByID: row.AnsweredByID.String, Via: row.AnsweredVia.String, At: row.AnsweredAt.Time,
	})
}

// Discard records why an approval is no longer valid and notifies the approver.
// A discarded approval cannot count towards an autonomy proposal.
func (m *Module) Discard(ctx context.Context, id uuid.UUID, because string) error {
	row, discarded, err := m.reqStore().Discard(ctx, m.orgID, id, because)
	if err != nil || !discarded {
		return err
	}
	m.log.InfoContext(ctx, "approval discarded", "request", id, "because", because)
	if row.ChangeRequest && m.changes != nil {
		if err := m.changes.Withdraw(ctx, requestOf(row, judgement.Decision{})); err != nil {
			return fmt.Errorf("withdraw change request: %w", err)
		}
	}
	if err := m.tell.Told(ctx, deliveries.ApprovalRequest{
		RunID: row.RunID, RequestID: row.ID, Key: row.Key + ":ask",
		RecipientID: cmp.Or(row.AnsweredByID.String, row.ApproverID),
		Title:       "Approval discarded", Body: because,
	}, "Discarded: "+because); err != nil {
		return fmt.Errorf("tell discard: %w", err)
	}
	return nil
}

// ErrNoPath indicates that an approval request has no escalation path.
var ErrNoPath = errors.New("an approval request needs an escalation path")
