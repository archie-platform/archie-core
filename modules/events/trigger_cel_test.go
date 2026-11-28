package events

import (
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/runs"
)

// TestEvaluateTriggerAndPreview guards the trigger evaluation contract: CEL
// `when` conditions filter events, CEL `inputs` map event and mapped fields into
// top-level workflow inputs, type mismatches fail safely, and dry-run previews
// mirror live dispatch evaluation.
func TestEvaluateTriggerAndPreview(t *testing.T) {
	sourceID := uuid.New()
	workflowID := uuid.New()
	mappingID := uuid.New()
	now := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)

	mappingRow := &store.Mapping{
		ID:     mappingID,
		Name:   "incident-map",
		Fields: jsontext.Value(`[{"name":"env","path":"meta.env","type":"string","required":true}]`),
	}
	specs := map[string]runs.InputSpec{
		"summary":  {Type: "string", Required: true},
		"priority": {Type: "number"},
	}

	matchingEvent := store.Event{
		ID:                uuid.New(),
		OrgID:             "default",
		SourceID:          uuid.NullUUID{UUID: sourceID, Valid: true},
		DeclaredEventType: "incident.opened",
		Fields:            jsontext.Value(`{"severity":"high","retries":3,"service":"payments"}`),
		Body:              jsontext.Value(`{"meta":{"env":"prod"}}`),
		OccurredAt:        sql.NullTime{Time: now, Valid: true},
		ReceivedAt:        now,
	}
	nonMatchingEvent := store.Event{
		ID:                uuid.New(),
		OrgID:             "default",
		SourceID:          uuid.NullUUID{UUID: sourceID, Valid: true},
		DeclaredEventType: "incident.opened",
		Fields:            jsontext.Value(`{"severity":"low","retries":1,"service":"payments"}`),
		Body:              jsontext.Value(`{"meta":{"env":"staging"}}`),
		OccurredAt:        sql.NullTime{Time: now, Valid: true},
		ReceivedAt:        now,
	}

	t.Run("matching condition evaluates workflow inputs and preview", func(t *testing.T) {
		trig := store.Trigger{
			ID:                uuid.New(),
			OrgID:             "default",
			SourceID:          uuid.NullUUID{UUID: sourceID, Valid: true},
			DeclaredEventType: "incident.opened",
			Filter:            jsontext.Value(`{"service":"payments"}`),
			When:              `event.fields.retries >= 2 && mapped.env == "prod"`,
			Inputs:            jsontext.Value(`{"summary": "mapped.env + ':' + event.fields.service", "priority": "event.fields.retries"}`),
			WorkflowID:        workflowID,
			MappingID:         uuid.NullUUID{UUID: mappingID, Valid: true},
		}

		var m Module
		preview, err := m.previewOverEvents(t.Context(), trig, []store.Event{matchingEvent, nonMatchingEvent}, mappingRow, specs)
		if err != nil {
			t.Fatalf("previewOverEvents: %v", err)
		}
		if preview.Evaluated != 2 || preview.Matched != 1 || len(preview.Events) != 1 {
			t.Fatalf("preview counts = evaluated:%d matched:%d events:%d, want 2/1/1", preview.Evaluated, preview.Matched, len(preview.Events))
		}
		match := preview.Events[0]
		if match.EventID != matchingEvent.ID {
			t.Fatalf("matched event = %s, want %s", match.EventID, matchingEvent.ID)
		}
		if match.Failure != "" {
			t.Fatalf("unexpected match failure: %s", match.Failure)
		}
		var runDoc map[string]any
		if err := json.Unmarshal(match.RunInput, &runDoc); err != nil {
			t.Fatalf("unmarshal run_input: %v", err)
		}
		if got := runDoc["summary"]; got != "prod:payments" {
			t.Fatalf("summary = %#v, want prod:payments", got)
		}
		if _, hasEvent := runDoc["event"]; !hasEvent {
			t.Fatalf("run_input missing event payload")
		}
	})

	t.Run("runtime input type mismatch records input_mapping_failed", func(t *testing.T) {
		trig := store.Trigger{
			ID:                uuid.New(),
			OrgID:             "default",
			SourceID:          uuid.NullUUID{UUID: sourceID, Valid: true},
			DeclaredEventType: "incident.opened",
			Filter:            jsontext.Value(`{}`),
			When:              `event.fields.severity == "high"`,
			Inputs:            jsontext.Value(`{"priority": event.fields.severity}`),
			WorkflowID:        workflowID,
			MappingID:         uuid.NullUUID{UUID: mappingID, Valid: true},
		}
		var m Module
		res := m.evaluateTrigger(t.Context(), matchingEvent, trig, mappingRow, nil, specs)
		if !res.matched || res.why == nil || res.why.Code != reasonInputMappingFailed {
			t.Fatalf("evaluateTrigger = %#v, want failure %s", res.why, reasonInputMappingFailed)
		}
	})

	t.Run("undeclared workflow input is rejected on validation", func(t *testing.T) {
		_, err := validateTriggerExpressions(
			`event.fields.service == "payments"`,
			map[string]string{"unknown_input": `event.fields.service`},
			nil,
			specs,
		)
		var refused *huma.ErrorModel
		if !errors.As(err, &refused) || refused.Status != 400 {
			t.Fatalf("validateTriggerExpressions err = %#v, want 400", err)
		}
	})
}

// TestExtractTargetCandidates verifies deterministic target extraction from
// group filters and sample event fields for owner lookup.
func TestExtractTargetCandidates(t *testing.T) {
	got := ExtractTargetCandidates(
		map[string]string{"service": "billing", "severity": "critical"},
		jsontext.Value(`{"host":"db-01.internal","cmdb_ci":"billing-api"}`),
	)
	want := []TargetCandidate{
		{Kind: "service", ID: "billing"},
		{Kind: "service", ID: "billing-api"},
		{Kind: "host", ID: "db-01.internal"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractTargetCandidates = %#v, want %#v", got, want)
	}
}
