package alerts

import (
	"encoding/json/jsontext"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/alerts/internal/store"
)

// Alert is the API representation of an alert.
type Alert struct {
	ID              uuid.UUID      `json:"id"`
	SourceID        uuid.UUID      `json:"source_id"`
	Key             string         `json:"key"`
	State           string         `json:"state" enum:"open,acknowledged,resolved,suppressed"`
	Severity        string         `json:"severity" enum:"critical,high,medium,low,info"`
	Title           string         `json:"title"`
	Summary         string         `json:"summary,omitzero"`
	TargetKind      string         `json:"target_kind"`
	TargetID        string         `json:"target_id"`
	Labels          jsontext.Value `json:"labels"`
	OpenedEventID   uuid.UUID      `json:"opened_event_id"`
	ResolvedEventID *uuid.UUID     `json:"resolved_event_id,omitzero"`
	// RunID is the run working the alert.
	RunID          *uuid.UUID `json:"run_id,omitzero"`
	OpenedAt       time.Time  `json:"opened_at"`
	AcknowledgedAt *time.Time `json:"acknowledged_at,omitzero"`
	// AcknowledgedByID is the acknowledging identity's ID.
	AcknowledgedByID string     `json:"acknowledged_by_id,omitzero"`
	ResolvedAt       *time.Time `json:"resolved_at,omitzero"`
	SuppressedUntil  *time.Time `json:"suppressed_until,omitzero"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

func viewOf(a store.Alert) Alert {
	v := Alert{
		ID: a.ID, SourceID: a.SourceID, Key: a.Key, State: a.State, Severity: a.Severity, Title: a.Title,
		Summary: a.Summary, TargetKind: a.TargetKind, TargetID: a.TargetID, Labels: a.Labels,
		OpenedEventID: a.OpenedEventID, OpenedAt: a.OpenedAt, AcknowledgedByID: a.AcknowledgedByID.String,
		UpdatedAt: a.UpdatedAt,
	}
	if a.ResolvedEventID.Valid {
		v.ResolvedEventID = &a.ResolvedEventID.UUID
	}
	if a.RunID.Valid {
		v.RunID = &a.RunID.UUID
	}
	if a.AcknowledgedAt.Valid {
		v.AcknowledgedAt = &a.AcknowledgedAt.Time
	}
	if a.ResolvedAt.Valid {
		v.ResolvedAt = &a.ResolvedAt.Time
	}
	if a.SuppressedUntil.Valid {
		v.SuppressedUntil = &a.SuppressedUntil.Time
	}
	return v
}
