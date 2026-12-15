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
	scheduleFallback          = 300 * time.Second
	scheduleDueBatch          = 50
	schedulePruneEvery        = time.Hour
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

// tick retires schedules whose end condition is met, fires every schedule that
// is due, prunes run history once an hour, and returns when the next pass is
// needed. The result is never earlier than one retry delay, so a schedule that
// keeps failing cannot spin the loop.
func (m *Module) tick(ctx context.Context, now time.Time) time.Time {
	wake := now.Add(scheduleFallback)
	if m.artefacts == nil || m.store == nil {
		return wake
	}
	until, err := m.retireEndedSchedules(ctx, now)
	if err != nil {
		m.log.ErrorContext(ctx, "retire schedules", "error", err)
	} else if !until.IsZero() && until.Before(wake) {
		wake = until
	}
	m.fireDueSchedules(ctx, now)
	next, err := m.store.NextScheduleRunAt(ctx, m.orgID)
	if err != nil {
		m.log.ErrorContext(ctx, "read next schedule run", "error", err)
	} else if next.Valid && next.Time.Before(wake) {
		wake = next.Time
	}
	if now.After(m.nextPrune) {
		if _, err := m.store.PruneScheduleRuns(ctx, m.orgID, now.Add(-defaultScheduleRetention), defaultScheduleKeepRuns); err != nil {
			m.log.WarnContext(ctx, "prune schedule runs", "error", err)
		}
		m.nextPrune = now.Add(schedulePruneEvery)
	}
	if floor := now.Add(retryDelay); wake.Before(floor) {
		return floor
	}
	return wake
}

// retireEndedSchedules retires active schedules whose until has passed or whose
// done flag is set, whether or not they are due. It returns the earliest until
// still in the future, or the zero time.
func (m *Module) retireEndedSchedules(ctx context.Context, now time.Time) (time.Time, error) {
	active := true
	arts, err := m.artefacts.List(ctx, artefacts.ListFilter{
		OrgID: m.orgID, Kind: artefacts.KindSchedule, Active: &active,
	})
	if err != nil {
		return time.Time{}, err
	}
	var earliest time.Time
	for _, a := range arts {
		if a.CurrentVersion == 0 {
			continue
		}
		if EvaluateEndCondition(a.EndCondition, 0, nil, now) {
			if err := m.retireCompletedSchedule(ctx, a.ID, a.Name); err != nil {
				m.log.ErrorContext(ctx, "retire schedule", "schedule", a.ID, "name", a.Name, "error", err)
			}
			continue
		}
		ec, ok := parseEndCondition(a.EndCondition)
		if ok && ec.Until != nil && (earliest.IsZero() || ec.Until.Before(earliest)) {
			earliest = *ec.Until
		}
	}
	return earliest, nil
}

func parseEndCondition(raw jsontext.Value) (ScheduleEndCondition, bool) {
	var ec ScheduleEndCondition
	if len(raw) == 0 || json.Unmarshal(raw, &ec) != nil {
		return ScheduleEndCondition{}, false
	}
	return ec, true
}

// fireDueSchedules claims and executes due schedules until none make progress.
// A schedule missed during downtime fires one slot per claim, so catch-up runs
// without sleeping between slots.
func (m *Module) fireDueSchedules(ctx context.Context, now time.Time) {
	for ctx.Err() == nil {
		rows, err := m.store.DueSchedules(ctx, m.orgID, now, scheduleDueBatch)
		if err != nil {
			m.log.ErrorContext(ctx, "list due schedules", "error", err)
			return
		}
		progressed := false
		for _, sc := range rows {
			ok, err := m.fireDueSchedule(ctx, sc, now)
			if err != nil {
				m.log.ErrorContext(ctx, "process schedule", "schedule", sc.ID, "error", err)
			}
			progressed = progressed || ok
		}
		if !progressed {
			return
		}
	}
}

// fireDueSchedule reports whether it moved the schedule off its due time. A row
// whose artefact is not live is disarmed instead of fired.
func (m *Module) fireDueSchedule(ctx context.Context, sc store.Schedule, now time.Time) (bool, error) {
	a, err := m.artefacts.Get(ctx, m.orgID, sc.ID)
	if err != nil && !errors.Is(err, artefacts.ErrNotFound) {
		return false, err
	}
	if err != nil || a.RetiredAt != nil || !a.Active || a.CurrentVersion == 0 {
		if err := m.store.ClearScheduleNextRun(ctx, m.orgID, sc.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return false, err
		}
		return true, nil
	}
	return m.tickOneSchedule(ctx, a, sc, now)
}

func (m *Module) tickOneSchedule(ctx context.Context, a artefacts.Artefact, sc store.Schedule, now time.Time) (bool, error) {
	var recent []store.ScheduleRun
	if ec, ok := parseEndCondition(a.EndCondition); ok && ec.CleanRunsConsecutive > 0 {
		var err error
		if recent, err = m.store.ScheduleRuns(ctx, m.orgID, sc.ID, defaultScheduleKeepRuns); err != nil {
			return false, err
		}
	}
	if EvaluateEndCondition(a.EndCondition, sc.ExecutedRuns, recent, now) {
		return true, m.retireCompletedSchedule(ctx, a.ID, a.Name)
	}
	spec := cronSpecOf(sc)
	nextAt, hasNext, err := spec.Next(sc.NextRunAt.Time)
	if err != nil {
		return false, err
	}
	var nextNull sql.NullTime
	if hasNext {
		nextNull = sql.NullTime{Time: nextAt, Valid: true}
	}
	sr, claimed, err := m.store.ClaimScheduleSlot(ctx, m.orgID, sc.ID, sc.NextRunAt.Time, nextNull, now, defaultScheduleStaleAfter)
	if m.metrics != nil {
		m.metrics.ClaimAttempt(queueSchedules)
		if claimed {
			m.metrics.Claimed(queueSchedules, now.Sub(sc.NextRunAt.Time))
		}
	}
	if err != nil || !claimed {
		return false, err
	}
	if sr.Result != store.ScheduleRunRunning {
		return true, nil
	}
	return true, m.executeClaimedSchedule(ctx, a, sc, sr)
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
