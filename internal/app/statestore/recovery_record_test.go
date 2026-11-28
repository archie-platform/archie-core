package statestore

import (
	json "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/deletions"
	"github.com/archie-platform/archie-core/modules/memory"
)

// TestRestoreRefusesAnIncompleteRecord guards the privacy boundary a restore
// crosses: the record outside the database is the only thing that stops a
// snapshot bringing back a note deleted after it was taken, so a restore refuses
// unless that record is there and lists every deletion the data has seen.
func TestRestoreRefusesAnIncompleteRecord(t *testing.T) {
	note := uuid.New()
	other := uuid.New()
	record := filepath.Join("/state", "archie", deletions.File)
	cases := []struct {
		name  string
		facts restoreFacts
		want  string
	}{
		{
			name:  "the record is missing",
			facts: restoreFacts{live: []memory.Witness{{NoteID: note, OrgID: "default"}}},
			want:  "is missing",
		},
		{
			name:  "a fresh target cannot show what was deleted after the snapshot",
			facts: restoreFacts{ledgerExists: true},
			want:  "has not recorded a deletion of its own",
		},
		{
			name: "the record lists fewer deletions than the data has seen",
			facts: restoreFacts{
				ledgerExists: true,
				live:         []memory.Witness{{NoteID: note, OrgID: "default"}},
				unaccounted:  []memory.Witness{{NoteID: other, OrgID: "default"}},
			},
			want: "does not list 1 deletion(s)",
		},
		{
			name: "the record accounts for every deletion",
			facts: restoreFacts{
				ledgerExists: true,
				live:         []memory.Witness{{NoteID: note, OrgID: "default"}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := refuseUnaccounted(tc.facts, "/backups/snapshot.dump", record)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused a complete record: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrUnaccountedDeletions) {
				t.Fatalf("err = %v, want an unaccounted deletion", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want it to say %q", err, tc.want)
			}
		})
	}
}

// TestAcknowledgedRestoreIsRecorded guards the one way past an incomplete
// record: the acknowledgement is written beside the record, naming the snapshot
// it covers and how many deletions went unaccounted, so what was lost can be
// read afterwards.
func TestAcknowledgedRestoreIsRecorded(t *testing.T) {
	dir := t.TempDir()
	snapshot := filepath.Join(dir, "snapshot.dump")
	if err := os.WriteFile(snapshot, []byte("an archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	if err := acknowledge(t.Context(), snapshot, state, 2); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(state, "deletions-acknowledged.jsonl")) //nolint:gosec // the acknowledgement this test just wrote.
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Snapshot             string `json:"snapshot"`
		Digest               string `json:"snapshot_sha256"`
		UnaccountedDeletions int    `json:"unaccounted_deletions"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("the acknowledgement is not one JSON line: %v", err)
	}
	if got.Snapshot != "snapshot.dump" {
		t.Fatalf("snapshot = %q, want the file the restore read", got.Snapshot)
	}
	if got.Digest == "" {
		t.Fatal("the acknowledgement does not name the snapshot's digest")
	}
	if got.UnaccountedDeletions != 2 {
		t.Fatalf("unaccounted deletions = %d, want 2", got.UnaccountedDeletions)
	}
}

// TestRollbackIsProvedFromTheData guards the update transaction's own rollback:
// the snapshot is this host's dump from minutes earlier, so a note it holds and
// the database no longer has was deleted since, and the rollback is safe exactly
// when the record lists every one of those notes. The witness table is not
// consulted, so a migration that emptied it does not make a safe rollback refuse.
func TestRollbackIsProvedFromTheData(t *testing.T) {
	kept, deleted, other := uuid.New(), uuid.New(), uuid.New()
	cases := []struct {
		name  string
		facts rollbackFacts
		want  string
	}{
		{
			name: "nothing was deleted since the snapshot",
			facts: rollbackFacts{
				snapshotHasNotes: true,
				snapshot:         []memory.NoteKey{{OrgID: "default", ID: kept}},
				live:             []memory.NoteKey{{OrgID: "default", ID: kept}},
			},
		},
		{
			name: "the record lists the note the snapshot would bring back",
			facts: rollbackFacts{
				snapshotHasNotes: true,
				snapshot:         []memory.NoteKey{{OrgID: "default", ID: kept}, {OrgID: "default", ID: deleted}},
				live:             []memory.NoteKey{{OrgID: "default", ID: kept}},
				recorded:         []memory.NoteKey{{OrgID: "default", ID: deleted}},
			},
		},
		{
			name: "the record does not list that note",
			facts: rollbackFacts{
				snapshotHasNotes: true,
				snapshot:         []memory.NoteKey{{OrgID: "default", ID: kept}, {OrgID: "default", ID: deleted}},
				live:             []memory.NoteKey{{OrgID: "default", ID: kept}},
			},
			want: "1 note(s) this database no longer has",
		},
		{
			name: "the note is in the record under another organisation",
			facts: rollbackFacts{
				snapshotHasNotes: true,
				snapshot:         []memory.NoteKey{{OrgID: "default", ID: deleted}},
				recorded:         []memory.NoteKey{{OrgID: "other", ID: deleted}},
			},
			want: "does not list",
		},
		{
			name: "a snapshot from before the notes table, onto a database with notes",
			facts: rollbackFacts{
				live: []memory.NoteKey{{OrgID: "default", ID: kept}},
			},
			want: "holds no notes table",
		},
		{
			name:  "a snapshot from before the notes table, onto a database with none",
			facts: rollbackFacts{live: nil},
		},
		{
			name: "a note the database still holds is not a deletion",
			facts: rollbackFacts{
				snapshotHasNotes: true,
				snapshot:         []memory.NoteKey{{OrgID: "default", ID: kept}, {OrgID: "default", ID: other}},
				live:             []memory.NoteKey{{OrgID: "default", ID: kept}, {OrgID: "default", ID: other}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := refuseUnsafeRollback(tc.facts, "/backups/snapshot.dump")
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused a safe rollback: %v", err)
				}
				return
			}
			if !errors.Is(err, deletions.ErrUnsafeRollback) {
				t.Fatalf("err = %v, want an unsafe rollback", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want it to say %q", err, tc.want)
			}
		})
	}
}
