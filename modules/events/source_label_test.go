package events

import (
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events/internal/store"
)

// TestEventViewTellsADeletedSourceFromAScheduleTick guards the two ways an
// event can have no source. A schedule tick never had one; an event whose
// source was deleted kept the label it arrived under. Conflating them leaves a
// list unable to say where an event came from, which is what it looked like
// before events kept a label.
func TestEventViewTellsADeletedSourceFromAScheduleTick(t *testing.T) {
	sourceID := uuid.New()
	for _, tc := range []struct {
		name         string
		event        store.Event
		labels       map[uuid.UUID]string
		wantSource   string
		wantDeleted  bool
		wantSourceID bool
	}{
		{
			name:       "an event whose source still exists",
			event:      store.Event{SourceID: uuid.NullUUID{UUID: sourceID, Valid: true}, SourceLabel: "alertmanager-prod"},
			labels:     map[uuid.UUID]string{sourceID: "alertmanager-prod"},
			wantSource: "alertmanager-prod", wantSourceID: true,
		},
		{
			name:        "a source deleted after the event arrived",
			event:       store.Event{SourceLabel: "alertmanager-prod"},
			wantSource:  "alertmanager-prod",
			wantDeleted: true,
		},
		{
			name:  "a schedule tick, which never had a source",
			event: store.Event{},
		},
		{
			name:       "a row stored before events kept a label",
			event:      store.Event{SourceID: uuid.NullUUID{UUID: sourceID, Valid: true}},
			labels:     map[uuid.UUID]string{sourceID: "renamed-since"},
			wantSource: "renamed-since", wantSourceID: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := viewOf(tc.event, tc.labels)
			if got.Source != tc.wantSource {
				t.Errorf("source = %q, want %q", got.Source, tc.wantSource)
			}
			if got.SourceDeleted != tc.wantDeleted {
				t.Errorf("source_deleted = %v, want %v", got.SourceDeleted, tc.wantDeleted)
			}
			if (got.SourceID != nil) != tc.wantSourceID {
				t.Errorf("source_id present = %v, want %v", got.SourceID != nil, tc.wantSourceID)
			}
		})
	}
}
