package statestore

import (
	"context"
	"time"

	"github.com/archie-platform/archie-core/internal/domain/access"
)

// denialSweepInterval is how often the configured denial retention is applied.
const denialSweepInterval = time.Hour

// sweepDenials deletes denial records older than the configured
// access.denial_retention until ctx ends. A non-positive retention keeps the
// records forever, so the sweep does not run at all in that case.
func (b *server) sweepDenials(ctx context.Context) {
	pruner, ok := b.st.(access.DenialPruner)
	if !ok {
		return
	}
	retention := b.cfg.Access.DenialRetention.Std()
	if retention <= 0 {
		return
	}
	ticker := time.NewTicker(denialSweepInterval)
	defer ticker.Stop()
	for {
		cutoff := time.Now().Add(-retention)
		rows, err := pruner.PruneDenials(ctx, cutoff)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				b.log.WarnContext(ctx, "prune access denials", "err", err)
			}
		case rows > 0:
			b.log.InfoContext(ctx, "pruned access denials", "rows", rows, "cutoff", cutoff.UTC())
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
