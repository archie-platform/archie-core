package postgres

import (
	"context"
	"time"

	"github.com/archie-platform/archie-core/internal/domain/org"
	"github.com/archie-platform/archie-core/internal/domain/usage"
	"github.com/archie-platform/archie-core/internal/infrastructure/postgres/postgresdb"
)

// RecordUsage appends one model call's usage record.
func (s *Store) RecordUsage(ctx context.Context, r usage.Record) error {
	return postgresdb.New(s.pool).InsertModelUsage(ctx, postgresdb.InsertModelUsageParams{
		TaskID: r.TaskID, OrgID: r.Org, Source: string(r.Source), Attempt: int64(r.Attempt),
		Workflow: r.Workflow, Step: r.Step, Alias: r.Alias, Provider: r.Provider, Model: r.Model,
		IdentityID:  r.Identity,
		InputTokens: r.InputTokens, OutputTokens: r.OutputTokens, CachedTokens: r.CachedTokens, At: r.At,
	})
}

// UsageTotals sums the caller org's model usage over the last days days: one
// row per day, source, provider, model and identity. The org comes from the
// caller, never a parameter, so no call can read another org's usage.
func (s *Store) UsageTotals(ctx context.Context, days int) ([]usage.TotalRow, error) {
	from, to := usage.ReportWindow(days, time.Now())
	rows, err := postgresdb.New(s.pool).ListModelUsageTotals(ctx, postgresdb.ListModelUsageTotalsParams{
		OrgID: string(org.OrgFromContext(ctx)), FromAt: from, ToAt: to,
	})
	if err != nil {
		return nil, err
	}
	out := make([]usage.TotalRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, usage.TotalRow{
			Day: row.Day, Source: usage.Source(row.Source), Provider: row.Provider,
			Model: row.Model, Identity: row.IdentityID, Calls: row.Calls,
			InputTokens: row.InputTokens, OutputTokens: row.OutputTokens, CachedTokens: row.CachedTokens,
		})
	}
	return out, nil
}
