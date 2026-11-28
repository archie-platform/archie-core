package connectors

import (
	"strings"
	"testing"
	"time"
)

// TestBlackoutAt guards the Timing guard's input: a window holds changes from
// its start up to, but not at, its end, and an answer that can't be read is an
// error so the guard fails closed instead of letting a change through.
func TestBlackoutAt(t *testing.T) {
	const answer = `{"blackouts":[{"from":"2026-12-01T00:00:00Z","to":"2026-12-02T00:00:00Z","reason":"Month-end freeze"}]}`
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	tests := []struct {
		name    string
		answer  string
		now     string
		held    bool
		wantErr bool
	}{
		{"inside the window", answer, "2026-12-01T09:00:00Z", true, false},
		{"at the start", answer, "2026-12-01T00:00:00Z", true, false},
		{"at the end", answer, "2026-12-02T00:00:00Z", false, false},
		{"before the window", answer, "2026-11-30T23:59:59Z", false, false},
		{"no windows", `{"blackouts":[]}`, "2026-12-01T09:00:00Z", false, false},
		{"unreadable answer", `not json`, "2026-12-01T09:00:00Z", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, held, err := blackoutAt("servicenow", tt.answer, at(tt.now))
			if (err != nil) != tt.wantErr || held != tt.held {
				t.Fatalf("held = %v, err = %v, want held %v, error %v", held, err, tt.held, tt.wantErr)
			}
			if held && !strings.Contains(reason, "Month-end freeze") {
				t.Errorf("reason = %q, want the window's reason", reason)
			}
		})
	}
}
