package events

import (
	"log/slog"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

// TestListenedEventsPassTheDeliveryPolicyBeforeStoring guards connector
// listener intake: a streamed batch is evaluated against its source's delivery
// policy, as a webhook delivery is. A denial stores nothing and does not fail
// the stream, so the cursor advances. An unavailable decision fails the stream
// so that the batch is fetched again.
func TestListenedEventsPassTheDeliveryPolicyBeforeStoring(t *testing.T) {
	tests := []struct {
		name       string
		policy     governance.Decision
		unwired    bool
		wantErr    bool
		wantStored int
	}{
		{name: "an allowed batch is stored", policy: governance.Allowed(), wantStored: 1},
		{name: "a denied batch is dropped without failing the stream", policy: governance.DeniedAt(governance.LevelObject, []string{"tg-deny"})},
		{name: "an unavailable decision fails the stream so the batch is fetched again", policy: governance.Unavailable(), wantErr: true},
		{name: "no policy wired fails the stream", unwired: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := &deliveryPolicy{decision: tt.policy}
			inserter := &onceInserter{stored: map[string]bool{}}
			m := &Module{orgID: "default", log: slog.New(slog.DiscardHandler), inserter: inserter, deliveries: noEcho{}}
			if !tt.unwired {
				m.UseDeliveryPolicy(policy)
			}
			src := store.Source{ID: hookID, OrgID: "default", Connector: "telegram"}
			err := m.storeListened(t.Context(), src, []connectors.Event{{Type: "message", SourceEventID: "evt-1"}})
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error %v", err, tt.wantErr)
			}
			if len(inserter.stored) != tt.wantStored {
				t.Fatalf("events stored = %d, want %d", len(inserter.stored), tt.wantStored)
			}
		})
	}
}
