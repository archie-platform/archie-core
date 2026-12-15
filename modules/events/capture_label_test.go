package events

import (
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events/internal/store"
)

// TestCaptureViewKeepsTheSourceLabelAfterDeletion guards the capture list
// against showing "(unknown)" for every delivery of a deleted source: the
// capture kept its source label at arrival, and the source row is gone.
func TestCaptureViewKeepsTheSourceLabelAfterDeletion(t *testing.T) {
	sourceID := uuid.New()
	for _, tc := range []struct {
		name       string
		event      store.Event
		labels     map[uuid.UUID]string
		wantSource string
	}{
		{
			name:       "a capture whose source still exists",
			event:      store.Event{SourceID: uuid.NullUUID{UUID: sourceID, Valid: true}, SourceLabel: "paging-check"},
			labels:     map[uuid.UUID]string{sourceID: "paging-check"},
			wantSource: "paging-check",
		},
		{
			name:       "a capture whose source was deleted",
			event:      store.Event{SourceLabel: "paging-check"},
			wantSource: "paging-check",
		},
		{
			name:       "a row stored before captures kept a label",
			event:      store.Event{SourceID: uuid.NullUUID{UUID: sourceID, Valid: true}},
			labels:     map[uuid.UUID]string{sourceID: "renamed-since"},
			wantSource: "renamed-since",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := captureOf(tc.event, tc.labels).Source; got != tc.wantSource {
				t.Errorf("source = %q, want %q", got, tc.wantSource)
			}
		})
	}
}

// TestUnidentifiedSkipsCapturesWhoseSourceIsGone guards the event-type
// proposals against offering a type on a source that no longer exists, which
// rendered as "(unknown)" with nothing to name it on.
func TestUnidentifiedSkipsCapturesWhoseSourceIsGone(t *testing.T) {
	live := uuid.New()
	gone := uuid.New()
	labels := map[uuid.UUID]string{live: "paging-check"}
	captured := []store.Event{
		{ID: uuid.New(), SourceID: uuid.NullUUID{UUID: live, Valid: true}},
		{ID: uuid.New(), SourceID: uuid.NullUUID{UUID: gone, Valid: true}},
		{ID: uuid.New()},
	}
	got := unidentified(nil, captured, labels)
	if len(got) != 1 || got[0].SourceID != live.String() {
		t.Fatalf("proposals = %+v, want only the capture of the live source", got)
	}
}
