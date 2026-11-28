package proposals

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/proposals/internal/store"
	"github.com/archie-platform/archie-core/modules/runs"
)

type fakeGroupsForTest struct {
	savedSchedules []events.ScheduleSpec
}

func (*fakeGroupsForTest) Group(context.Context, uuid.UUID) (events.Group, bool, error) {
	return events.Group{}, false, nil
}

func (*fakeGroupsForTest) GroupEvents(context.Context, uuid.UUID, int) ([]events.Stored, error) {
	return nil, nil
}

func (*fakeGroupsForTest) Replayed(context.Context, uuid.UUID, string, uuid.UUID) error {
	return nil
}

func (*fakeGroupsForTest) SaveTrigger(context.Context, events.TriggerSpec) error { return nil }

func (*fakeGroupsForTest) TriggerNamed(context.Context, string) (uuid.UUID, bool, error) {
	return uuid.Nil, false, nil
}

func (*fakeGroupsForTest) PreviewTrigger(context.Context, events.TriggerPreviewRequest) (events.DryRunPreview, error) {
	return events.DryRunPreview{}, nil
}

func (*fakeGroupsForTest) RunTriggerForEvents(context.Context, events.TriggerSpec, []events.Stored) (int, error) {
	return 0, nil
}

func (*fakeGroupsForTest) ValidateTriggerExpressions(context.Context, string, map[string]string, *uuid.UUID, map[string]runs.InputSpec) ([]string, error) {
	return nil, nil
}

func (f *fakeGroupsForTest) SaveSchedule(_ context.Context, s events.ScheduleSpec) error {
	f.savedSchedules = append(f.savedSchedules, s)
	return nil
}

func (*fakeGroupsForTest) ScheduleNamed(context.Context, string) (uuid.UUID, bool, error) {
	return uuid.Nil, false, nil
}

type fakeWorkflowsForTest struct{}

func (fakeWorkflowsForTest) Install(context.Context, string, string, string, string) (uuid.UUID, int, error) {
	return uuid.Nil, 0, nil
}

func (fakeWorkflowsForTest) InstallWithMeta(context.Context, string, string, string, string, runs.WorkflowMeta) (uuid.UUID, int, error) {
	return uuid.Nil, 0, nil
}

func (fakeWorkflowsForTest) WorkflowNamed(context.Context, string, string) (uuid.UUID, error) {
	return uuid.Nil, runs.ErrNoWorkflow
}

func (fakeWorkflowsForTest) Start(context.Context, runs.StartRequest) (uuid.UUID, error) {
	return uuid.Nil, nil
}

func (fakeWorkflowsForTest) StartDry(context.Context, runs.DryRequest) (uuid.UUID, error) {
	return uuid.Nil, nil
}

func (fakeWorkflowsForTest) DryReport(context.Context, string, uuid.UUID) (runs.DryReport, bool, error) {
	return runs.DryReport{}, false, nil
}

type fakePoliciesForTest struct{}

func (fakePoliciesForTest) Check(context.Context, string, string) error { return nil }

func (fakePoliciesForTest) Append(context.Context, string, string, string) (judgement.PolicySetView, error) {
	return judgement.PolicySetView{}, nil
}

type fakeOwnerLookup struct {
	owner string
	ok    bool
}

func (f fakeOwnerLookup) LookupTargetOwner(context.Context, string, string) (string, bool, error) {
	return f.owner, f.ok, nil
}

// TestPublishTriggerRequiresOwnerAndPurpose guards the Vision amendment
// invariant: a drafted trigger without an explicit owner or purpose cannot be
// approved or published, and HTTP error mapping reports 422.
func TestPublishTriggerRequiresOwnerAndPurpose(t *testing.T) {
	validDoc := runs.InvestigateDocument()
	m := &Module{
		orgID:     "default",
		groups:    &fakeGroupsForTest{},
		workflows: fakeWorkflowsForTest{},
		policies:  fakePoliciesForTest{},
		log:       slog.New(slog.DiscardHandler),
	}

	encode := func(c triggerChange) store.Proposal {
		raw, err := json.Marshal(c)
		if err != nil {
			t.Fatalf("marshal triggerChange: %v", err)
		}
		return store.Proposal{
			ID:     uuid.New(),
			OrgID:  "default",
			Kind:   KindTrigger,
			State:  StatePending,
			Change: raw,
		}
	}

	tests := []struct {
		name    string
		change  triggerChange
		wantErr error
	}{
		{
			name: "missing owner fails readyToApprove",
			change: triggerChange{
				GroupID:           uuid.New(),
				TriggerID:         uuid.New(),
				Name:              "pager-high",
				Purpose:           "Handle high alerts.",
				SourceID:          uuid.New(),
				DeclaredEventType: "alert.fired",
				Workflow:          validDoc,
				PolicyKind:        judgement.KindHardRules,
			},
			wantErr: artefacts.ErrOwnerRequired,
		},
		{
			name: "missing purpose fails readyToApprove",
			change: triggerChange{
				GroupID:           uuid.New(),
				TriggerID:         uuid.New(),
				Name:              "pager-high",
				Owner:             "alice",
				SourceID:          uuid.New(),
				DeclaredEventType: "alert.fired",
				Workflow:          validDoc,
				PolicyKind:        judgement.KindHardRules,
			},
			wantErr: artefacts.ErrPurposeRequired,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := encode(tt.change)
			err := m.readyToApprove(t.Context(), p, nil, nil, "approver")
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("readyToApprove err = %v, want %v", err, tt.wantErr)
			}
			if err := m.publishTrigger(t.Context(), p); !errors.Is(err, tt.wantErr) {
				t.Fatalf("publishTrigger err = %v, want %v", err, tt.wantErr)
			}
			httpErr := m.problem(t.Context(), "approve", err)
			var statusErr huma.StatusError
			if !errors.As(httpErr, &statusErr) || statusErr.GetStatus() != http.StatusUnprocessableEntity {
				t.Fatalf("HTTP status = %#v, want 422", httpErr)
			}
		})
	}
}

// TestTriggerDraftLineageAndOwnerLookup guards that drafted trigger records
// carry their target owner lookup, findings when unresolved, and dependency
// edges for source, event type, group, targets and CEL fields.
func TestTriggerDraftLineageAndOwnerLookup(t *testing.T) {
	sourceID := uuid.New()
	groupID := uuid.New()
	c := triggerChange{
		GroupID:           groupID,
		SourceID:          sourceID,
		DeclaredEventType: "incident.opened",
	}
	candidates := events.ExtractTargetCandidates(map[string]string{"service": "checkout"}, jsontext.Value(`{}`))

	t.Run("unresolved owner records finding", func(t *testing.T) {
		m := &Module{ownerLookup: fakeOwnerLookup{}}
		owner, resolved, findings := m.lookupTriggerOwner(t.Context(), candidates)
		if owner != "" || len(resolved) != 0 || len(findings) == 0 {
			t.Fatalf("got owner=%q resolved=%v findings=%v, want empty owner with finding", owner, resolved, findings)
		}
	})

	t.Run("resolved owner populates dependencies cleanly", func(t *testing.T) {
		m := &Module{ownerLookup: fakeOwnerLookup{owner: "alice", ok: true}}
		owner, resolved, findings := m.lookupTriggerOwner(t.Context(), candidates)
		if owner != "alice" || len(resolved) != 1 || len(findings) != 0 {
			t.Fatalf("got owner=%q resolved=%v findings=%v, want alice with no findings", owner, resolved, findings)
		}
		deps := draftedTriggerDependencies(c, resolved, []string{"severity"})
		want := map[string]string{
			"source":              sourceID.String(),
			"declared_event_type": "incident.opened",
			"event_group":         groupID.String(),
			"event_field":         "severity",
			"target":              "service:checkout",
		}
		if len(deps) != len(want) {
			t.Fatalf("deps count = %d (%#v), want %d", len(deps), deps, len(want))
		}
		for _, d := range deps {
			if want[d.Kind] != d.Ref {
				t.Fatalf("dep %s = %q, want %q", d.Kind, d.Ref, want[d.Kind])
			}
		}
	})
}

// TestRootCauseFixPublishesHourlyScheduleWithEndCondition guards the Vision
// amendment rule for #8: a schedule proposed from a root-cause fix must carry
// an end condition or review date, and approving the proposal saves an @hourly
// schedule artefact carrying them.
func TestRootCauseFixPublishesHourlyScheduleWithEndCondition(t *testing.T) {
	fg := &fakeGroupsForTest{}
	m := &Module{
		orgID:     "default",
		groups:    fg,
		schedules: fg,
		workflows: fakeWorkflowsForTest{},
		policies:  fakePoliciesForTest{},
		log:       slog.New(slog.DiscardHandler),
	}

	t.Run("schedule without end condition or review date is rejected", func(t *testing.T) {
		err := m.checkRootCauseSchedule(t.Context(), &rootCauseSchedule{
			ID:   uuid.New(),
			Name: "verify-disk-full",
			Cron: "@hourly",
		})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("checkRootCauseSchedule = %v, want ErrInvalid", err)
		}
	})

	t.Run("approved root-cause fix saves hourly schedule with end condition", func(t *testing.T) {
		reviewAt := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
		change := rootCauseChange{
			Cause: "disk-full",
			Schedule: &rootCauseSchedule{
				ID:           uuid.New(),
				Name:         "verify-web1-disk-full",
				Owner:        "alice",
				Purpose:      "Verify hourly that disk-full on host web-1 has not recurred.",
				Cron:         "@hourly",
				EndCondition: jsontext.Value(`{"clean_runs_consecutive":3}`),
				ReviewAt:     &reviewAt,
				Workflow:     runs.InvestigateDocument(),
			},
		}
		raw, err := json.Marshal(change)
		if err != nil {
			t.Fatal(err)
		}
		p := store.Proposal{
			ID:           uuid.New(),
			OrgID:        "default",
			Kind:         KindRootCauseFix,
			State:        StateApproved,
			Change:       raw,
			AnsweredByID: sql.NullString{String: "approver-1", Valid: true},
		}
		if err := m.publishRootCauseFix(t.Context(), p); err != nil {
			t.Fatalf("publishRootCauseFix: %v", err)
		}
		if len(fg.savedSchedules) != 1 {
			t.Fatalf("savedSchedules = %d, want 1", len(fg.savedSchedules))
		}
		got := fg.savedSchedules[0]
		if got.Cron != "@hourly" || got.Owner != "alice" || len(got.EndCondition) == 0 || got.ReviewAt == nil {
			t.Fatalf("saved schedule = %+v, want @hourly owner=alice end_condition & review_at", got)
		}
	})
}
