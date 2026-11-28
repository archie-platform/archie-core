package store

import (
	json "encoding/json/v2"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestConversationAuditRowsNeverHoldWhatWasSaid guards erasure by reference: a
// message, its reply and a title that quotes them are stored once, in the
// conversation, so an audit row holds ids, states and lengths only.
func TestConversationAuditRowsNeverHoldWhatWasSaid(t *testing.T) {
	turn := Turn{
		ID: uuid.New(), SessionID: uuid.New(), State: "succeeded", Page: "/runs",
		Text: "reset my bank password", Reply: "your bank password is reset", Reasoning: "the bank password",
	}
	session := Session{ID: uuid.New(), Owner: "person-1", Title: "bank password"}
	tests := []struct {
		name  string
		event any
		want  string
	}{
		{"a turn", SnapshotTurn(turn), `"text_length":22`},
		{"a conversation", SnapshotSession(session), `"title_length":13`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := json.Marshal(tt.event)
			if err != nil {
				t.Fatal(err)
			}
			got := string(raw)
			if strings.Contains(got, "bank") {
				t.Fatalf("audit row holds conversation text: %s", got)
			}
			if !strings.Contains(got, tt.want) {
				t.Fatalf("audit row = %s, want it to contain %s", got, tt.want)
			}
		})
	}
}
