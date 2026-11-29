package audit

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/archie-platform/archie-core/modules/audit/internal/store"
)

// The audit retention policy: which categories the sweep may delete, and
// which it must keep no matter what. The lists are code, not settings: a
// policy window chooses how long a prunable category is kept but can never
// widen this boundary, and a security or configuration record is never
// deleted.

// DefaultRetentionWindow is how long a prunable category is kept by default,
// matching the horizon the old services seeded for the audit trail.
const DefaultRetentionWindow = 90 * 24 * time.Hour

// prunableCategories is the high-volume operational trail the sweep may
// delete, with each category's default window. Run records lead because they
// carry every step and tool call and are the largest payload by far.
var prunableCategories = map[string]time.Duration{
	"runs": DefaultRetentionWindow,
}

// protectedCategories are never deleted: security-relevant records (auth,
// approvals, alerts, extension host calls, access and identity changes) and
// configuration history (policy, settings, governance), which is kept for
// the life of the organisation.
var protectedCategories = []string{
	"alerts", "approval", "auth", "extensions", "governance", "policy", "settings",
}

// systemActor attributes the sweep's own audit row to the binary.
const systemActor = "archie"

// Policy is the per-category retention the sweep applies: category to how
// long its events are kept.
type Policy struct {
	Windows map[string]time.Duration
}

// DefaultPolicy prunes every prunable category for DefaultRetentionWindow.
func DefaultPolicy() Policy {
	return Policy{Windows: maps.Clone(prunableCategories)}
}

// Protected reports whether category is never deleted, whatever a policy
// says: unknown categories are not protected, they are simply not prunable.
func Protected(category string) bool {
	return slices.Contains(protectedCategories, category)
}

// cutoff returns the delete-before instant for category at now. A protected
// or unknown category, or a non-positive window, is never pruned.
func (p Policy) cutoff(category string, now time.Time) (time.Time, bool) {
	if Protected(category) {
		return time.Time{}, false
	}
	w, ok := p.Windows[category]
	if !ok || w <= 0 {
		return time.Time{}, false
	}
	return now.Add(-w), true
}

// cutoffs builds the per-category delete-before instants the sweep applies at
// now, skipping everything the policy does not prune.
func (p Policy) cutoffs(now time.Time) map[string]time.Time {
	out := make(map[string]time.Time, len(p.Windows))
	for category := range p.Windows {
		if c, ok := p.cutoff(category, now); ok {
			out[category] = c.UTC()
		}
	}
	return out
}

// ErrPruneBusy reports that another retention sweep holds the lock.
var ErrPruneBusy = store.ErrPruneBusy

// Sweep deletes this organisation's prunable audit events older than their
// category's window and, when it removed any, records one audit row with the
// rules applied and the rows removed. Protected categories, including all
// configuration history, are never touched.
func (m *Module) Sweep(ctx context.Context, now time.Time, p Policy) (int64, error) {
	if m.store == nil {
		return 0, errors.New("audit store is not configured")
	}
	cutoffs := p.cutoffs(now)
	total, err := m.store.Prune(ctx, m.orgID, cutoffs)
	if err != nil {
		return 0, err
	}
	if total > 0 {
		Emit(ctx, m, m.log, Event{
			Category:     "audit",
			Action:       "retention.sweep",
			ActorID:      systemActor,
			ResourceKind: "audit_events",
			Outcome:      "success",
			Detail:       map[string]any{"rules": cutoffs, "rows": total},
		})
	}
	return total, nil
}
