package events

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/events/internal/match"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
)

// defaultKeyFields name the fields that identify what an event is about, for
// a source that lists none. An object stands for its scalar members, so
// "labels" covers every label.
var defaultKeyFields = []string{"alertname", "name", "labels", "severity", "service", "host", "instance"}

// keyValues returns the values at the source's key fields; none means the
// default list.
func keyValues(fields jsontext.Value, keyFields []string) map[string]string {
	if len(keyFields) == 0 {
		keyFields = defaultKeyFields
	}
	return match.Pick(fields, keyFields)
}

// keyHash digests the parts of one identity, so identities made of the same
// parts hash the same and a stored key stays short.
func keyHash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// valueText renders picked values in path order.
func valueText(values map[string]string) string {
	var b strings.Builder
	for _, p := range slices.Sorted(maps.Keys(values)) {
		b.WriteString("\x00" + p + "=" + values[p])
	}
	return b.String()
}

// groupKey is the identity events of one kind share: source, declared event
// type and the values at the key fields.
func groupKey(sourceID uuid.UUID, declaredEventType string, values map[string]string) string {
	return keyHash(sourceID.String(), declaredEventType, valueText(values))
}

// subjectKey is what an event is about, whatever its declared event type, so an
// event that withdraws the subject finds the work the subject started. A
// source's key fields name the subject; when they pick nothing there is no
// subject key, so no withdrawal acts on a guess.
func subjectKey(sourceID uuid.UUID, values map[string]string) string {
	if len(values) == 0 {
		return ""
	}
	return keyHash(sourceID.String(), valueText(values))
}

// keyPaths returns the source's key fields; none means the default list.
func keyPaths(src store.Source) []string {
	var paths []string
	if len(src.KeyFields) > 0 {
		// Only a list that encodes is stored, so a failure reads as none.
		_ = json.Unmarshal(src.KeyFields, &paths)
	}
	return paths
}

// newRow returns the row stored for an event a source delivered. An echo of a
// delivery Archie sent (own) is recorded with the run that sent it and gets no
// group key, so it can never form or join a group. Any other event's keys are
// fixed here, once, from the source's key fields.
func newRow(orgID string, src store.Source, e connectors.Event, body []byte, own bool, runID uuid.UUID) store.Event {
	row := store.Event{
		ID: uuid.New(), OrgID: orgID, SourceID: uuid.NullUUID{UUID: src.ID, Valid: true}, SourceLabel: src.Label,
		DeclaredEventType: e.Type, SourceEventID: e.SourceEventID, Fields: e.Fields, Body: body, Own: own,
	}
	row.LinkKey.String, row.LinkKey.Valid = e.LinkKey, e.LinkKey != ""
	row.OccurredAt.Time, row.OccurredAt.Valid = e.OccurredAt, !e.OccurredAt.IsZero()
	if own {
		row.OriginRunID = uuid.NullUUID{UUID: runID, Valid: runID != uuid.Nil}
		return row
	}
	values := keyValues(e.Fields, keyPaths(src))
	// A map of strings always encodes.
	raw, _ := json.Marshal(values)
	row.GroupKey = sql.NullString{String: groupKey(src.ID, e.Type, values), Valid: true}
	row.GroupFilter = raw
	row.SubjectKey = subjectKey(src.ID, values)
	return row
}
