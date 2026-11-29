package audit

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

// TestRetentionPolicyKeepsConfigurationHistory guards the sweep's boundary:
// prunable categories get a cutoff at their window, while security and
// configuration categories, and anything unknown, are never pruned.
func TestRetentionPolicyKeepsConfigurationHistory(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	p := DefaultPolicy()

	cutoff, ok := p.cutoff("runs", now)
	if !ok || !cutoff.Equal(now.Add(-DefaultRetentionWindow)) {
		t.Errorf("runs cutoff = %v, %v; want %v, true", cutoff, ok, now.Add(-DefaultRetentionWindow))
	}
	for _, category := range []string{"auth", "approval", "alerts", "extensions", "governance", "policy", "settings", "chat", ""} {
		if _, ok := p.cutoff(category, now); ok {
			t.Errorf("category %q is prunable, want protected or unknown", category)
		}
		if !Protected(category) && category != "chat" && category != "" {
			t.Errorf("Protected(%q) = false, want true", category)
		}
	}
	// A policy that lists a protected category still cannot prune it.
	rogue := Policy{Windows: map[string]time.Duration{"policy": time.Hour, "runs": time.Hour}}
	if _, ok := rogue.cutoff("policy", now); ok {
		t.Error("a policy listing policy pruned it, want the protected boundary to hold")
	}
	if _, ok := rogue.cutoff("runs", now); !ok {
		t.Error("runs not prunable under a custom policy")
	}
	// A zero window keeps the category forever.
	keep := Policy{Windows: map[string]time.Duration{"runs": 0}}
	if _, ok := keep.cutoff("runs", now); ok {
		t.Error("zero window pruned runs, want it kept")
	}
}

type pruneRecorder struct {
	fakeAuditStore
	orgID    string
	cutoffs  map[string]time.Time
	removed  int64
	pruneErr error
}

func (p *pruneRecorder) Prune(_ context.Context, orgID string, cutoffs map[string]time.Time) (int64, error) {
	p.orgID, p.cutoffs = orgID, cutoffs
	return p.removed, p.pruneErr
}

// TestSweepPrunesOnlyPolicyCategoriesAndRecordsTheSweep guards that Sweep
// sends only prunable cutoffs to storage and writes one audit row with the
// rules and the row count when it removed anything.
func TestSweepPrunesOnlyPolicyCategoriesAndRecordsTheSweep(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st := &pruneRecorder{removed: 42}
	m := &Module{orgID: "default", store: st, log: slog.New(slog.DiscardHandler)}

	total, err := m.Sweep(t.Context(), now, Policy{Windows: map[string]time.Duration{
		"runs": time.Hour, "policy": time.Hour,
	}})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if total != 42 {
		t.Errorf("Sweep removed %d, want 42", total)
	}
	if st.orgID != "default" {
		t.Errorf("pruned org %q, want default", st.orgID)
	}
	if len(st.cutoffs) != 1 {
		t.Fatalf("cutoffs = %v, want only runs", st.cutoffs)
	}
	if want := now.Add(-time.Hour).UTC(); !st.cutoffs["runs"].Equal(want) {
		t.Errorf("runs cutoff = %v, want %v", st.cutoffs["runs"], want)
	}
	if len(st.inserted) != 1 {
		t.Fatalf("sweep audit rows = %d, want 1", len(st.inserted))
	}
	row := st.inserted[0]
	if row.Category != "audit" || row.Action != "retention.sweep" || row.ActorID != systemActor {
		t.Errorf("sweep row = %s/%s by %s, want audit/retention.sweep by %s", row.Category, row.Action, row.ActorID, systemActor)
	}

	// A sweep that removes nothing records nothing.
	st2 := &pruneRecorder{removed: 0}
	m2 := &Module{orgID: "default", store: st2, log: slog.New(slog.DiscardHandler)}
	if _, err := m2.Sweep(t.Context(), now, DefaultPolicy()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(st2.inserted) != 0 {
		t.Errorf("empty sweep wrote %d audit rows, want none", len(st2.inserted))
	}
}
