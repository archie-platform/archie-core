package judgement

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/judgement/internal/store"
)

// Spend counts the changing actions the module has judged. Refused actions
// cost nothing.
type Spend struct {
	store *store.Store
	orgID string
}

// NewSpend returns the action counts for orgID.
func NewSpend(db *sqlx.DB, orgID string) *Spend { return &Spend{store: store.New(db), orgID: orgID} }

// Actions counts the run's actions, and the organisation's in the 24 hours
// before now, leaving out the attempt named key so a replay isn't charged twice.
func (s *Spend) Actions(ctx context.Context, runID uuid.UUID, key string, now time.Time) (inRun, inDay int, err error) {
	return s.store.CountActions(ctx, s.orgID, runID, key, now.Add(-24*time.Hour))
}
