package events

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events/internal/store"
)

// A trigger matching an event has four possible outcomes, and only one of them
// creates a run. The other three are what an operator sees as "nothing ran", so
// they are reported with the event rather than left in a table nothing reads.
const (
	// OutcomeStarted means the trigger started a run.
	OutcomeStarted = "started"
	// OutcomeDenied means a hard rule or the access model refused the start.
	OutcomeDenied = "denied"
	// OutcomeDisabled means the workflow the trigger starts is disabled.
	OutcomeDisabled = "disabled"
	// OutcomeFailed means starting the run failed, and the reason says why.
	OutcomeFailed = "failed"
)

// Dispatch is what one trigger did about an event.
type Dispatch struct {
	Trigger string `json:"trigger,omitempty"`
	// RunID is set only when a run started.
	RunID   *uuid.UUID `json:"run_id,omitempty"`
	Outcome string     `json:"outcome"`
	// Reason says why no run started, as the dispatch recorded it.
	Reason jsontext.Value `json:"reason,omitempty"`
}

// EventSummary is one recent event with what every matching trigger did about
// it. It answers why nothing ran: no trigger matched, or a trigger matched and
// its start was denied, its workflow disabled, or the start failed.
type EventSummary struct {
	ID                uuid.UUID `json:"id"`
	Source            string    `json:"source,omitempty"`
	DeclaredEventType string    `json:"declared_event_type"`
	ReceivedAt        time.Time `json:"received_at"`
	// Matched is false when no trigger matched, so the event waits in a group
	// rather than starting anything.
	Matched bool `json:"matched"`
	// DispatchError is why the last attempt to dispatch the event failed, while
	// it waits to retry.
	DispatchError string     `json:"dispatch_error,omitempty"`
	Dispatches    []Dispatch `json:"dispatches,omitempty"`
}

// UnmatchedGroup is a set of events no trigger matched, which is what a trigger
// would be written for.
type UnmatchedGroup struct {
	ID                uuid.UUID         `json:"id"`
	Source            string            `json:"source,omitempty"`
	DeclaredEventType string            `json:"declared_event_type"`
	Filter            map[string]string `json:"filter,omitempty"`
	Count             int64             `json:"count"`
	FirstSeen         time.Time         `json:"first_seen"`
	LastSeen          time.Time         `json:"last_seen"`
}

// RecentEvents returns the events the caller may see, newest first, with what
// each matching trigger did. When matched is set, only events that matched (or
// only those that didn't) are returned.
func (m *Module) RecentEvents(ctx context.Context, limit int, matched *bool) ([]EventSummary, error) {
	if limit <= 0 {
		limit = 20
	}
	events, err := m.store.Recent(ctx, m.orgID, caller(ctx), store.EventFilter{Limit: limit, Matched: matched})
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	labels, err := m.labels(ctx)
	if err != nil {
		return nil, fmt.Errorf("read source labels: %w", err)
	}
	ids := make([]uuid.UUID, 0, len(events))
	for _, e := range events {
		ids = append(ids, e.ID)
	}
	dispatches, err := m.store.RunsForEvents(ctx, m.orgID, ids)
	if err != nil {
		return nil, fmt.Errorf("read dispatch outcomes: %w", err)
	}
	names := m.triggerNames(ctx)
	out := make([]EventSummary, 0, len(events))
	for _, e := range events {
		summary := EventSummary{
			ID: e.ID, Source: labels[e.SourceID.UUID], DeclaredEventType: e.DeclaredEventType,
			ReceivedAt: e.ReceivedAt, Matched: e.Matched, DispatchError: e.DispatchError,
		}
		for _, d := range dispatches[e.ID] {
			dispatch := Dispatch{Trigger: d.Trigger, Outcome: d.Outcome}
			if dispatch.Trigger == "" {
				dispatch.Trigger = names[d.TriggerID]
			}
			if d.RunID.Valid {
				run := d.RunID.UUID
				dispatch.RunID = &run
			}
			if len(d.Reason) > 0 && validJSON(d.Reason) {
				dispatch.Reason = d.Reason
			}
			summary.Dispatches = append(summary.Dispatches, dispatch)
		}
		out = append(out, summary)
	}
	return out, nil
}

// UnmatchedGroups returns the groups of events no trigger matched, the busiest
// first: each is a trigger waiting to be written.
func (m *Module) UnmatchedGroups(ctx context.Context, limit int) ([]UnmatchedGroup, error) {
	if limit <= 0 {
		limit = 20
	}
	groups, err := m.store.Groups(ctx, m.orgID, caller(ctx), limit)
	if err != nil {
		return nil, fmt.Errorf("list groups: %w", err)
	}
	labels, err := m.labels(ctx)
	if err != nil {
		return nil, fmt.Errorf("read source labels: %w", err)
	}
	out := make([]UnmatchedGroup, 0, len(groups))
	for _, g := range groups {
		group := UnmatchedGroup{
			ID: g.ID, Source: labels[g.SourceID], DeclaredEventType: g.DeclaredEventType,
			Count: g.Count, FirstSeen: g.FirstSeen, LastSeen: g.LastSeen,
		}
		if len(g.Filter) > 0 && validJSON(g.Filter) {
			if err := json.Unmarshal(g.Filter, &group.Filter); err != nil {
				return nil, fmt.Errorf("filter of group %s: %w", g.ID, err)
			}
		}
		out = append(out, group)
	}
	return out, nil
}

func validJSON(raw []byte) bool {
	value := jsontext.Value(raw)
	return value.IsValid()
}
