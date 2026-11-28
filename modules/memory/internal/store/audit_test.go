package store

import (
	json "encoding/json/v2"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestNoteAuditRowsNeverHoldNoteText guards erasure: a note's text is erased by
// deleting the note and recording its id in the deletion ledger, so no audit
// row may carry the text, and the row for a deletion names the note by id alone.
func TestNoteAuditRowsNeverHoldNoteText(t *testing.T) {
	const text = "my passport number is on file"
	id := uuid.New()
	note := Note{ID: id, Class: "durable_fact", Scope: "person", State: "published", OwnerID: "person-1", Purpose: "chat", Text: text, Version: 1}
	tests := []struct {
		name  string
		event any
		want  string
	}{
		{"a created or changed note", SnapshotNote(note), `"text_length":29`},
		{"a deleted note", ErasedNote{ID: id}, `{"id":"` + id.String() + `"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := json.Marshal(tt.event)
			if err != nil {
				t.Fatal(err)
			}
			got := string(raw)
			if strings.Contains(got, "passport") {
				t.Fatalf("audit row holds the note text: %s", got)
			}
			if !strings.Contains(got, tt.want) {
				t.Fatalf("audit row = %s, want it to contain %s", got, tt.want)
			}
		})
	}
}
