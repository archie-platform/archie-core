package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/audit"
)

const auditCategory = "memory"

// NoteSnapshot is a note as an audit row stores it. A note's text is personal
// data that a deletion must erase for good, so an audit row holds its length
// and never its text.
type NoteSnapshot struct {
	ID         uuid.UUID `json:"id"`
	Class      string    `json:"class"`
	Scope      string    `json:"scope"`
	State      string    `json:"state"`
	OwnerID    string    `json:"owner_id,omitzero"`
	SharedBy   string    `json:"shared_by,omitzero"`
	Purpose    string    `json:"purpose,omitzero"`
	Version    int       `json:"version"`
	Disabled   bool      `json:"disabled,omitzero"`
	TextLength int       `json:"text_length"`
}

// SnapshotNote returns the audit snapshot of a note.
func SnapshotNote(n Note) NoteSnapshot {
	return NoteSnapshot{
		ID: n.ID, Class: n.Class, Scope: n.Scope, State: n.State, OwnerID: n.OwnerID, SharedBy: n.SharedBy,
		Purpose: n.Purpose, Version: n.Version, Disabled: n.DisabledAt != nil,
		TextLength: utf8.RuneCountInString(n.Text),
	}
}

// ErasedNote is all an audit row keeps of a deleted note: its id. Nothing else
// about it is recorded, so the deletion ledger can erase the note completely.
type ErasedNote struct {
	ID uuid.UUID `json:"id"`
}

// UseAudit records every note change through rec, in the transaction that
// makes it.
func (s *Store) UseAudit(rec audit.TxRecorder) { s.rec = rec }

func (s *Store) noteChange(ctx context.Context, action string, before, after any, id uuid.UUID) audit.Event {
	return audit.ChangeEvent(ctx, auditCategory, action, "note", id.String(), before, after)
}

// lockNote reads one note for update inside tx. The where clause picks the
// note and takes the arguments after the first; ok is false when none matches.
func lockNote(ctx context.Context, tx *sqlx.Tx, where string, args ...any) (Note, bool, error) {
	var out Note
	err := tx.GetContext(ctx, &out, `SELECT `+noteColumns+` FROM memory.notes WHERE `+where+` FOR UPDATE`, args...)
	if errors.Is(err, sql.ErrNoRows) {
		return Note{}, false, nil
	}
	if err != nil {
		return Note{}, false, fmt.Errorf("read note: %w", err)
	}
	return out, true, nil
}

// Note is one remembered item in one memory class.
type Note struct {
	ID          uuid.UUID  `db:"id"`
	Class       string     `db:"class"`
	Scope       string     `db:"scope"`
	State       string     `db:"state"`
	OwnerID     string     `db:"owner_id"`
	SharedBy    string     `db:"shared_by"`
	Purpose     string     `db:"purpose"`
	Text        string     `db:"text"`
	SessionID   *uuid.UUID `db:"session_id"`
	Collection  *string    `db:"collection"`
	DisabledAt  *time.Time `db:"disabled_at"`
	RetainUntil *time.Time `db:"retain_until"`
	Version     int        `db:"version"`
	CreatedAt   time.Time  `db:"created_at"`
	UpdatedAt   time.Time  `db:"updated_at"`
}

// Version is one published version of a shared note.
type Version struct {
	NoteID      uuid.UUID `db:"note_id"`
	Version     int       `db:"version"`
	Text        string    `db:"text"`
	Purpose     string    `db:"purpose"`
	PublisherID string    `db:"publisher_id"`
	PublishedAt time.Time `db:"published_at"`
}

const noteColumns = `id, class, scope, state, owner_id, shared_by, purpose, text,
	session_id, collection, disabled_at, retain_until, version, created_at, updated_at`

// AddNote stores a note and returns it as stored, with the database's clock.
func (s *Store) AddNote(ctx context.Context, orgID string, n Note) (Note, error) {
	var out Note
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		var rows []Note
		if err := tx.SelectContext(ctx, &rows, `
			INSERT INTO memory.notes (id, org_id, class, scope, state, owner_id, shared_by, purpose,
				text, session_id, collection, version, retain_until)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			RETURNING `+noteColumns,
			n.ID, orgID, n.Class, n.Scope, n.State, n.OwnerID, n.SharedBy, n.Purpose,
			n.Text, n.SessionID, n.Collection, n.Version, n.RetainUntil); err != nil {
			return fmt.Errorf("remember note: %w", err)
		}
		if len(rows) == 0 {
			return fmt.Errorf("remember note: nothing was stored for %s", n.ID)
		}
		out = rows[0]
		return b.Record(ctx, tx, s.noteChange(ctx, "create", nil, SnapshotNote(out), out.ID))
	})
	if err != nil {
		return Note{}, err
	}
	return out, nil
}

// Owns reports whether owner has a personal note with this id, which is what a
// deletion checks before recording anything.
func (s *Store) Owns(ctx context.Context, orgID, owner string, id uuid.UUID) (bool, error) {
	var exists bool
	if err := s.db.GetContext(ctx, &exists, `
		SELECT EXISTS (SELECT 1 FROM memory.notes
			WHERE org_id = $1 AND owner_id = $2 AND scope = 'person' AND id = $3)`, orgID, owner, id); err != nil {
		return false, fmt.Errorf("read note: %w", err)
	}
	return exists, nil
}

// SharedExists reports whether the org has a shared note with this id, published
// or proposed.
func (s *Store) SharedExists(ctx context.Context, orgID string, id uuid.UUID) (bool, error) {
	var exists bool
	if err := s.db.GetContext(ctx, &exists, `
		SELECT EXISTS (SELECT 1 FROM memory.notes WHERE org_id = $1 AND scope = 'shared' AND id = $2)`, orgID, id); err != nil {
		return false, fmt.Errorf("read shared note: %w", err)
	}
	return exists, nil
}

// Notes returns the notes of one class that owner may read: their own, and the
// ones published to the org. The filter is in the query, so a reader without a
// scope sees nothing rather than being filtered afterwards.
func (s *Store) Notes(ctx context.Context, orgID, owner, class string, limit int) ([]Note, error) {
	var out []Note
	if err := s.db.SelectContext(ctx, &out, `
		SELECT `+noteColumns+` FROM memory.notes
		WHERE org_id = $1 AND class = $2 AND disabled_at IS NULL
			AND (retain_until IS NULL OR retain_until > now())
			AND ((scope = 'person' AND owner_id = $3) OR (scope = 'shared' AND state = 'published'))
		ORDER BY created_at LIMIT $4`, orgID, class, owner, limit); err != nil {
		return nil, fmt.Errorf("list notes: %w", err)
	}
	return out, nil
}

// Owned returns every note of one class in owner's own scope, including the
// ones they disabled or that have outlived their retention. It is the inspection
// read: a person can see and re-enable what they turned off, while a
// conversation reads only what Notes returns. A zero limit is no limit.
func (s *Store) Owned(ctx context.Context, orgID, owner, class string, limit int) ([]Note, error) {
	var out []Note
	if err := s.db.SelectContext(ctx, &out, `
		SELECT `+noteColumns+` FROM memory.notes
		WHERE org_id = $1 AND owner_id = $2 AND class = $3 AND scope = 'person'
		ORDER BY created_at LIMIT NULLIF($4, 0)`, orgID, owner, class, limit); err != nil {
		return nil, fmt.Errorf("list own notes: %w", err)
	}
	return out, nil
}

// Correct replaces the text of one of owner's own notes and returns it.
func (s *Store) Correct(ctx context.Context, orgID, owner string, id uuid.UUID, text string) (Note, bool, error) {
	var out Note
	found := false
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		before, ok, err := lockNote(ctx, tx, `org_id = $1 AND owner_id = $2 AND scope = 'person' AND id = $3`, orgID, owner, id)
		if err != nil || !ok {
			return err
		}
		if err := tx.GetContext(ctx, &out, `
			UPDATE memory.notes SET text = $2, updated_at = now() WHERE id = $1
			RETURNING `+noteColumns, id, text); err != nil {
			return fmt.Errorf("correct note: %w", err)
		}
		found = true
		return b.Record(ctx, tx, s.noteChange(ctx, "update", SnapshotNote(before), SnapshotNote(out), id))
	})
	if err != nil || !found {
		return Note{}, false, err
	}
	return out, true, nil
}

// SetDisabled keeps one of owner's own notes but stops reading it, or resumes.
func (s *Store) SetDisabled(ctx context.Context, orgID, owner string, id uuid.UUID, disabled bool) (bool, error) {
	found := false
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		before, ok, err := lockNote(ctx, tx, `org_id = $1 AND owner_id = $2 AND scope = 'person' AND id = $3`, orgID, owner, id)
		if err != nil || !ok {
			return err
		}
		var after Note
		if err := tx.GetContext(ctx, &after, `
			UPDATE memory.notes SET disabled_at = CASE WHEN $2 THEN now() ELSE NULL END, updated_at = now()
			WHERE id = $1 RETURNING `+noteColumns, id, disabled); err != nil {
			return fmt.Errorf("disable note: %w", err)
		}
		found = true
		action := "enable"
		if disabled {
			action = "disable"
		}
		return b.Record(ctx, tx, s.noteChange(ctx, action, SnapshotNote(before), SnapshotNote(after), id))
	})
	return found, err
}

// CommitDeletion removes one of owner's own notes and witnesses the deletion in
// the same transaction. A deletion and its witness commit together, so the record
// outside the database can never be asked to account for a deletion that did not
// happen, or miss one that did.
func (s *Store) CommitDeletion(ctx context.Context, orgID, owner string, id uuid.UUID) (bool, error) {
	return s.commitDeletion(ctx, `
		DELETE FROM memory.notes WHERE org_id = $1 AND owner_id = $3 AND scope = 'person' AND id = $2`,
		orgID, id, owner)
}

// Pending returns the shared notes waiting for an administrator to publish them.
func (s *Store) Pending(ctx context.Context, orgID string, limit int) ([]Note, error) {
	var out []Note
	if err := s.db.SelectContext(ctx, &out, `
		SELECT `+noteColumns+` FROM memory.notes
		WHERE org_id = $1 AND scope = 'shared' AND state = 'pending'
		ORDER BY created_at LIMIT $2`, orgID, limit); err != nil {
		return nil, fmt.Errorf("list pending notes: %w", err)
	}
	return out, nil
}

// Shared returns the notes published to the org.
func (s *Store) Shared(ctx context.Context, orgID, class string, limit int) ([]Note, error) {
	var out []Note
	if err := s.db.SelectContext(ctx, &out, `
		SELECT `+noteColumns+` FROM memory.notes
		WHERE org_id = $1 AND class = $2 AND scope = 'shared' AND state = 'published'
		ORDER BY created_at LIMIT NULLIF($3, 0)`, orgID, class, limit); err != nil {
		return nil, fmt.Errorf("list shared notes: %w", err)
	}
	return out, nil
}

// Publish makes a pending shared note readable to everyone, recording its first
// published version.
func (s *Store) Publish(ctx context.Context, orgID string, id uuid.UUID, publisher string) (Note, bool, error) {
	var out Note
	found := false
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		before, ok, err := lockNote(ctx, tx, `org_id = $1 AND id = $2 AND scope = 'shared' AND state = 'pending'`, orgID, id)
		if err != nil || !ok {
			return err
		}
		if err := tx.GetContext(ctx, &out, `
			UPDATE memory.notes SET state = 'published', version = 1, updated_at = now()
			WHERE id = $1 RETURNING `+noteColumns, id); err != nil {
			return fmt.Errorf("publish note: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO memory.note_versions (note_id, version, text, purpose, publisher_id)
			VALUES ($1, $2, $3, $4, $5)`, out.ID, out.Version, out.Text, out.Purpose, publisher); err != nil {
			return fmt.Errorf("record published version: %w", err)
		}
		found = true
		return b.Record(ctx, tx, s.noteChange(ctx, "publish", SnapshotNote(before), SnapshotNote(out), id))
	})
	if err != nil || !found {
		return Note{}, false, err
	}
	return out, true, nil
}

// Versions returns a shared note's published versions, newest first. The note's
// own row is what says which organisation it belongs to, so the read joins it:
// a note id from another organisation then answers nothing.
func (s *Store) Versions(ctx context.Context, orgID string, noteID uuid.UUID) ([]Version, error) {
	var out []Version
	if err := s.db.SelectContext(ctx, &out, `
		SELECT v.note_id, v.version, v.text, v.purpose, v.publisher_id, v.published_at
		FROM memory.note_versions v JOIN memory.notes n ON n.id = v.note_id
		WHERE v.note_id = $1 AND n.org_id = $2 ORDER BY v.version DESC`, noteID, orgID); err != nil {
		return nil, fmt.Errorf("list note versions: %w", err)
	}
	return out, nil
}

// Rollback republishes the text of an earlier version as a new version.
func (s *Store) Rollback(ctx context.Context, orgID string, id uuid.UUID, version int, publisher string) (Note, bool, error) {
	var out Note
	found := false
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		var old []Version
		if err := tx.SelectContext(ctx, &old, `
			SELECT note_id, version, text, purpose, publisher_id, published_at
			FROM memory.note_versions WHERE note_id = $1 AND version = $2`, id, version); err != nil {
			return fmt.Errorf("read note version: %w", err)
		}
		if len(old) == 0 {
			return nil
		}
		before, ok, err := lockNote(ctx, tx, `org_id = $1 AND id = $2 AND scope = 'shared' AND state = 'published'`, orgID, id)
		if err != nil || !ok {
			return err
		}
		if err := tx.GetContext(ctx, &out, `
			UPDATE memory.notes SET text = $2, purpose = $3, version = version + 1, updated_at = now()
			WHERE id = $1 RETURNING `+noteColumns, id, old[0].Text, old[0].Purpose); err != nil {
			return fmt.Errorf("roll back note: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO memory.note_versions (note_id, version, text, purpose, publisher_id)
			VALUES ($1, $2, $3, $4, $5)`, out.ID, out.Version, out.Text, out.Purpose, publisher); err != nil {
			return fmt.Errorf("record rolled back version: %w", err)
		}
		found = true
		return b.Record(ctx, tx, s.noteChange(ctx, "rollback", SnapshotNote(before), SnapshotNote(out), id))
	})
	if err != nil || !found {
		return Note{}, false, err
	}
	return out, true, nil
}

// CommitSharedDeletion removes a note from the shared scope, published or
// pending, and witnesses it, for the reason CommitDeletion does.
func (s *Store) CommitSharedDeletion(ctx context.Context, orgID string, id uuid.UUID) (bool, error) {
	return s.commitDeletion(ctx, `
		DELETE FROM memory.notes WHERE org_id = $1 AND id = $2 AND scope = 'shared'`, orgID, id, "")
}

// commitDeletion runs one delete with its witness and audit row in a single
// transaction. A delete that matches no row writes neither. The audit row
// names the note by id alone: the deletion ledger exists so an erased note
// stays erased, and its content must not live on in the audit trail.
func (s *Store) commitDeletion(ctx context.Context, deleteSQL, orgID string, id uuid.UUID, owner string) (bool, error) {
	deleted := false
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		args := []any{orgID, id}
		if owner != "" {
			args = append(args, owner)
		}
		res, err := tx.ExecContext(ctx, deleteSQL, args...)
		if err != nil {
			return fmt.Errorf("delete note: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("delete note: %w", err)
		}
		if n == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO memory.deletion_witness (note_id, org_id) VALUES ($1, $2)
			ON CONFLICT (note_id) DO NOTHING`, id, orgID); err != nil {
			return fmt.Errorf("witness deletion: %w", err)
		}
		deleted = true
		return b.Record(ctx, tx, s.noteChange(ctx, "delete", ErasedNote{ID: id}, nil, id))
	})
	return deleted, err
}

// Witness is one committed deletion the record has to account for.
type Witness struct {
	NoteID uuid.UUID `db:"note_id"`
	OrgID  string    `db:"org_id"`
}

// Witnesses returns every committed deletion, oldest first.
func (s *Store) Witnesses(ctx context.Context) ([]Witness, error) {
	var out []Witness
	if err := s.db.SelectContext(ctx, &out, `
		SELECT note_id, org_id FROM memory.deletion_witness ORDER BY at, note_id`); err != nil {
		return nil, fmt.Errorf("read deletion witnesses: %w", err)
	}
	return out, nil
}

// DeleteNotes removes the notes with these ids from one org, and witnesses each
// deletion in the same transaction. It is how a deletion recorded outside the
// database is applied again after a restore, so it takes no owner: the record
// already says which org the note belonged to. Witnessing matters here for the
// next restore: the snapshot being replaced predates these deletions, so without
// it nothing in the database would say they happened.
func (s *Store) DeleteNotes(ctx context.Context, orgID string, ids []uuid.UUID) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("reapply deletions: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	removed := 0
	for _, id := range ids {
		res, err := tx.ExecContext(ctx, `DELETE FROM memory.notes WHERE org_id = $1 AND id = $2`, orgID, id)
		if err != nil {
			return 0, fmt.Errorf("reapply deletion of note %s: %w", id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("reapply deletion of note %s: %w", id, err)
		}
		removed += int(n)
		// The witness is restored with the deletion it witnesses: the snapshot this
		// is applied to was taken before the deletion, so nothing else in the
		// database records that it happened.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO memory.deletion_witness (note_id, org_id) VALUES ($1, $2)
			ON CONFLICT (note_id) DO NOTHING`, id, orgID); err != nil {
			return 0, fmt.Errorf("witness the replayed deletion of note %s: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("reapply deletions: %w", err)
	}
	return removed, nil
}
