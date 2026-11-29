package events

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events/internal/cron"
	"github.com/archie-platform/archie-core/modules/events/internal/expr"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runs"
)

const (
	scheduleType              = "schedule.tick"
	scheduleCheck             = 10 * time.Second
	defaultScheduleStaleAfter = time.Hour
	defaultScheduleRetention  = 30 * 24 * time.Hour
	defaultScheduleKeepRuns   = 100
)

// ScheduleEndCondition declares when an active schedule artefact should retire
// automatically.
type ScheduleEndCondition struct {
	Until                *time.Time `json:"until,omitzero"`
	MaxRuns              int        `json:"max_runs,omitzero"`
	CleanRunsConsecutive int        `json:"clean_runs_consecutive,omitzero"`
	Done                 bool       `json:"done,omitzero"`
}

// EvaluateEndCondition reports whether a schedule's end_condition is satisfied
// given the schedule's durable executed run count, its newest-first recent run
// history and the current time. Only clean_runs_consecutive reads the history,
// which is pruned, so max_runs depends on executedRuns alone.
func EvaluateEndCondition(raw jsontext.Value, executedRuns int, recentRuns []store.ScheduleRun, now time.Time) bool {
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return false
	}
	var ec ScheduleEndCondition
	if json.Unmarshal(raw, &ec) != nil {
		return false
	}
	if ec.Done {
		return true
	}
	if ec.Until != nil && !now.Before(*ec.Until) {
		return true
	}
	if ec.MaxRuns > 0 && executedRuns >= ec.MaxRuns {
		return true
	}
	if ec.CleanRunsConsecutive > 0 && consecutiveCleanRuns(recentRuns) >= ec.CleanRunsConsecutive {
		return true
	}
	return false
}

func consecutiveCleanRuns(recentRuns []store.ScheduleRun) int {
	streak := 0
	for _, r := range recentRuns {
		switch r.Result {
		case store.ScheduleRunSkipped, store.ScheduleRunRunning:
			continue
		case store.ScheduleRunSucceeded:
			streak++
		default:
			return streak
		}
	}
	return streak
}

// tick retires schedules whose end condition is met, claims and executes due
// schedules, and prunes old schedule run history.
func (m *Module) tick(ctx context.Context, now time.Time) error {
	if m.artefacts == nil || m.store == nil {
		return nil
	}
	active := true
	arts, err := m.artefacts.List(ctx, artefacts.ListFilter{
		OrgID: m.orgID, Kind: artefacts.KindSchedule, Active: &active,
	})
	if err != nil {
		return err
	}
	rows, err := m.store.AllSchedules(ctx, m.orgID)
	if err != nil {
		return err
	}
	byID := make(map[uuid.UUID]store.Schedule, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	for _, a := range arts {
		if a.CurrentVersion == 0 {
			continue
		}
		sc, ok := byID[a.ID]
		if !ok {
			continue
		}
		if err := m.tickOneSchedule(ctx, a, sc, now); err != nil {
			m.log.ErrorContext(ctx, "process schedule", "schedule", a.ID, "name", a.Name, "error", err)
		}
	}
	if _, err := m.store.PruneScheduleRuns(ctx, m.orgID, now.Add(-defaultScheduleRetention), defaultScheduleKeepRuns); err != nil {
		m.log.WarnContext(ctx, "prune schedule runs", "error", err)
	}
	return nil
}

func (m *Module) tickOneSchedule(ctx context.Context, a artefacts.Artefact, sc store.Schedule, now time.Time) error {
	recent, err := m.store.ScheduleRuns(ctx, m.orgID, sc.ID, defaultScheduleKeepRuns)
	if err != nil {
		return err
	}
	if EvaluateEndCondition(a.EndCondition, sc.ExecutedRuns, recent, now) {
		return m.retireCompletedSchedule(ctx, a.ID, a.Name)
	}
	if !sc.NextRunAt.Valid || sc.NextRunAt.Time.After(now) {
		return nil
	}
	spec := cronSpecOf(sc)
	nextAt, hasNext, err := spec.Next(sc.NextRunAt.Time)
	if err != nil {
		return err
	}
	var nextNull sql.NullTime
	if hasNext {
		nextNull = sql.NullTime{Time: nextAt, Valid: true}
	}
	sr, claimed, err := m.store.ClaimScheduleSlot(ctx, m.orgID, sc.ID, sc.NextRunAt.Time, nextNull, now, defaultScheduleStaleAfter)
	if err != nil || !claimed || sr.Result != store.ScheduleRunRunning {
		return err
	}
	return m.executeClaimedSchedule(ctx, a, sc, sr)
}

func (m *Module) retireCompletedSchedule(ctx context.Context, id uuid.UUID, name string) error {
	if err := m.artefacts.Retire(ctx, m.orgID, id); err != nil && !errors.Is(err, artefacts.ErrNotFound) {
		return fmt.Errorf("retire schedule %s: %w", name, err)
	}
	if err := m.store.ClearScheduleNextRun(ctx, m.orgID, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("clear retired schedule next run: %w", err)
	}
	m.log.InfoContext(ctx, "schedule retired after end condition met", "schedule", id, "name", name)
	return nil
}

func (m *Module) executeClaimedSchedule(ctx context.Context, a artefacts.Artefact, sc store.Schedule, sr store.ScheduleRun) error {
	fieldsMap := scheduleFields(a.ID, a.Name, sr.ScheduledFor)
	fieldsRaw, err := json.Marshal(fieldsMap)
	if err != nil {
		return m.store.FinishScheduleRun(ctx, m.orgID, sr.ID, store.ScheduleRunFailed, uuid.NullUUID{}, uuid.NullUUID{}, err.Error(), time.Now())
	}
	eventID, err := m.store.RecordScheduleTick(ctx, m.orgID, sc.ID, sr.ScheduledFor, fieldsRaw)
	var eventNull uuid.NullUUID
	if err == nil && eventID != uuid.Nil {
		eventNull = uuid.NullUUID{UUID: eventID, Valid: true}
	}
	input, err := m.scheduleRunInput(ctx, sc, sr.ScheduledFor, fieldsRaw, eventID)
	if err != nil {
		return m.store.FinishScheduleRun(ctx, m.orgID, sr.ID, store.ScheduleRunFailed, uuid.NullUUID{}, eventNull, err.Error(), time.Now())
	}
	runCtx := governance.WithPrincipal(ctx, governance.WorkloadPrincipal(governance.DefaultOrgID))
	runID, startErr := m.runs.Start(runCtx, runs.StartRequest{
		OrgID:      m.orgID,
		WorkflowID: sc.WorkflowID,
		Key:        fmt.Sprintf("schedule:%s:%s", sc.ID, sr.ScheduledFor.UTC().Format(time.RFC3339Nano)),
		Input:      input,
	})
	if startErr != nil {
		return m.store.FinishScheduleRun(ctx, m.orgID, sr.ID, store.ScheduleRunFailed, uuid.NullUUID{}, eventNull, startErr.Error(), time.Now())
	}
	m.log.InfoContext(ctx, "schedule fired", "schedule", a.ID, "name", a.Name, "slot", sr.ScheduledFor, "run", runID)
	return m.store.FinishScheduleRun(ctx, m.orgID, sr.ID, store.ScheduleRunSucceeded, uuid.NullUUID{UUID: runID, Valid: true}, eventNull, "", time.Now())
}

func (m *Module) scheduleRunInput(ctx context.Context, sc store.Schedule, slot time.Time, fields jsontext.Value, eventID uuid.UUID) (jsontext.Value, error) {
	ev := store.Event{
		ID:                eventID,
		OrgID:             m.orgID,
		DeclaredEventType: scheduleType,
		Fields:            fields,
		OccurredAt:        sql.NullTime{Time: slot, Valid: true},
		ReceivedAt:        slot,
	}
	var specs map[string]runs.InputSpec
	if m.runs != nil && sc.WorkflowID != uuid.Nil {
		specs, _ = m.runs.WorkflowInputs(ctx, m.orgID, sc.WorkflowID)
	}
	env := expr.NewEnv()
	celCtx := celContextFor(ev, nil, nil)
	extra, why := evalTriggerInputs(env, celCtx, sc.Inputs, specs)
	if why != nil {
		return nil, fmt.Errorf("%s: %s", why.Code, why.Detail)
	}
	return runInputWith(ev, nil, extra), nil
}

func cronSpecOf(sc store.Schedule) cron.Spec {
	s := cron.Spec{
		Kind:     sc.Kind,
		Cron:     sc.Cron,
		TimeZone: sc.TimeZone,
	}
	if sc.EverySeconds.Valid {
		s.EverySeconds = sc.EverySeconds.Int64
	}
	if sc.AtTime.Valid {
		at := sc.AtTime.Time
		s.At = &at
	}
	return s
}

func scheduleFields(id uuid.UUID, name string, slot time.Time) map[string]string {
	fields := map[string]string{
		"schedule_id": id.String(),
		"slot":        slot.UTC().Format(time.RFC3339),
	}
	if name != "" {
		fields["schedule"] = name
	}
	return fields
}

func validateScheduleExpressions(inputs map[string]string, specs map[string]runs.InputSpec) ([]*expr.Program, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	env := expr.NewEnv()
	var compiled []*expr.Program
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		wantType := ""
		if specs != nil {
			spec, ok := specs[name]
			if !ok {
				return nil, fmt.Errorf("input %q is not declared by the workflow", name)
			}
			wantType = spec.Type
		}
		prg, err := env.CompileInput(inputs[name], wantType)
		if err != nil {
			return nil, fmt.Errorf("input %q: %w", name, err)
		}
		compiled = append(compiled, prg)
	}
	return compiled, nil
}
