package events

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events/internal/store"
)

// stoppedRuns records the runs a withdrawal stopped.
type stoppedRuns struct {
	Runs
	stopped []uuid.UUID
}

func (s *stoppedRuns) Cancel(_ context.Context, _ string, id uuid.UUID) error {
	s.stopped = append(s.stopped, id)
	return nil
}

// TestWithdrawalWithoutASubjectStopsNothing guards that a withdrawal only stops
// the runs of the subject its event names. An event whose source identifies no
// subject cancels nothing, so a source whose key fields don't name the issue
// cannot stop every run of the organisation.
func TestWithdrawalWithoutASubjectStopsNothing(t *testing.T) {
	runs := &stoppedRuns{}
	m := testModule(listedSources{}, fakeConnectors{})
	m.runs = runs
	e := store.Event{
		ID: uuid.New(), OrgID: "default", SourceID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
		DeclaredEventType: withdrawType,
	}
	handled, err := m.dispatchBuiltin(t.Context(), nil, e)
	if !handled || err != nil {
		t.Fatalf("dispatchBuiltin = %v, %v; want the event handled", handled, err)
	}
	for _, done := range m.afterCommit {
		done(t.Context())
	}
	if len(runs.stopped) != 0 {
		t.Fatalf("withdrawal stopped %v, want no run", runs.stopped)
	}
}
