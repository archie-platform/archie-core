package store

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/audit"
)

var (
	// ErrArtefactNotFound means no artefact has that id or name, or it has no
	// such version.
	ErrArtefactNotFound = errors.New("no such artefact")
	// ErrArtefactNameTaken means another live artefact of the same kind already
	// uses the name.
	ErrArtefactNameTaken = errors.New("another artefact of this kind has that name")
	// ErrArtefactVersionConflict means the artefact's current version is not
	// the one the caller expected.
	ErrArtefactVersionConflict = errors.New("the artefact has another version than expected")
	// ErrArtefactDraftConflict means the stored draft is not at the revision
	// the caller last saw.
	ErrArtefactDraftConflict = errors.New("the draft changed since it was read")
	// ErrArtefactNoDraft means the artefact has no draft.
	ErrArtefactNoDraft = errors.New("no such draft")
	// ErrArtefactDraftExists means the artefact has a draft the publish would
	// discard, and the caller didn't say which draft it means. The error names
	// the revision, so a caller can re-read it and decide.
	ErrArtefactDraftExists = errors.New("the artefact has an unsaved draft")
	// ErrArtefactDraftAmbiguous means a publish both named a draft revision and
	// asked for whatever draft there is, so the two disagree.
	ErrArtefactDraftAmbiguous = errors.New("a publish names a draft revision or discards whatever draft there is, not both")
	// ErrArtefactRetired means the artefact has been retired and cannot be
	// modified.
	ErrArtefactRetired = errors.New("the artefact has been retired")
)

// Artefact is one stored row in proposals.artefacts.
type Artefact struct {
	ID               uuid.UUID     `db:"id"`
	OrgID            string        `db:"org_id"`
	Scope            string        `db:"scope"`
	Kind             string        `db:"kind"`
	Name             string        `db:"name"`
	Owner            string        `db:"owner"`
	Purpose          string        `db:"purpose"`
	Active           bool          `db:"active"`
	RetiredAt        sql.NullTime  `db:"retired_at"`
	EndCondition     []byte        `db:"end_condition"`
	ReviewAt         sql.NullTime  `db:"review_at"`
	OriginRunID      uuid.NullUUID `db:"origin_run_id"`
	OriginDecisionID uuid.NullUUID `db:"origin_decision_id"`
	OriginApprovalID uuid.NullUUID `db:"origin_approval_id"`
	PackageID        uuid.NullUUID `db:"package_id"`
	CurrentVersion   sql.NullInt32 `db:"current_version"`
	CreatedAt        time.Time     `db:"created_at"`
	UpdatedAt        time.Time     `db:"updated_at"`
}

// ArtefactVersion is one stored row in proposals.artefact_versions.
type ArtefactVersion struct {
	ArtefactID   uuid.UUID      `db:"artefact_id"`
	Version      int            `db:"version"`
	Body         jsontext.Value `db:"body"`
	Digest       []byte         `db:"digest"`
	AuthorID     string         `db:"author_id"`
	ApprovalID   uuid.NullUUID  `db:"approval_id"`
	RevertedFrom sql.NullInt32  `db:"reverted_from"`
	CreatedAt    time.Time      `db:"created_at"`
}

// ArtefactDraft is one stored row in proposals.artefact_drafts joined with its
// base artefact's name and kind.
type ArtefactDraft struct {
	ArtefactID  uuid.UUID      `db:"artefact_id"`
	Kind        string         `db:"kind"`
	Name        string         `db:"name"`
	Body        jsontext.Value `db:"body"`
	BaseVersion sql.NullInt32  `db:"base_version"`
	Revision    int            `db:"revision"`
	UpdatedBy   string         `db:"updated_by"`
	UpdatedAt   time.Time      `db:"updated_at"`
}

// ArtefactDependency is one stored row in proposals.artefact_dependencies.
type ArtefactDependency struct {
	ArtefactID  uuid.UUID      `db:"artefact_id"`
	Kind        string         `db:"kind"`
	Ref         string         `db:"ref"`
	Environment sql.NullString `db:"environment"`
	Owner       sql.NullString `db:"owner"`
}

// ArtefactConsumer is one stored row in proposals.artefact_consumers.
type ArtefactConsumer struct {
	ArtefactID    uuid.UUID      `db:"artefact_id"`
	ConsumerID    uuid.UUID      `db:"consumer_id"`
	ActionClasses jsontext.Value `db:"action_classes"`
}

// ArtefactFilter narrows ListArtefacts.
type ArtefactFilter struct {
	OrgID          string
	Kind           string
	Active         *bool
	IncludeRetired bool
}

// ArtefactMetaPatch holds optional metadata changes for UpdateArtefactMeta.
type ArtefactMetaPatch struct {
	Name             *string
	Owner            *string
	Purpose          *string
	EndCondition     *jsontext.Value
	ClearEnd         bool
	ReviewAt         *time.Time
	ClearReviewAt    bool
	OriginRunID      *uuid.UUID
	OriginDecisionID *uuid.UUID
	OriginApprovalID *uuid.UUID
}

const artefactColumns = `id, org_id, scope, kind, name, owner, purpose, active, retired_at,
	end_condition, review_at, origin_run_id, origin_decision_id, origin_approval_id,
	package_id, current_version, created_at, updated_at`

const versionColumns = `artefact_id, version, body, digest, author_id, approval_id, reverted_from, created_at`

const draftSelect = `
	SELECT d.artefact_id, a.kind, a.name, d.body, d.base_version, d.revision, d.updated_by, d.updated_at
	FROM proposals.artefact_drafts d
	JOIN proposals.artefacts a ON a.id = d.artefact_id
	WHERE a.org_id = $1 AND a.retired_at IS NULL`

type artefactSnapshot struct {
	ID             uuid.UUID `json:"id"`
	Scope          string    `json:"scope"`
	Kind           string    `json:"kind"`
	Name           string    `json:"name"`
	Owner          string    `json:"owner,omitzero"`
	Purpose        string    `json:"purpose,omitzero"`
	Active         bool      `json:"active"`
	Retired        bool      `json:"retired,omitzero"`
	CurrentVersion int32     `json:"current_version,omitzero"`
}

func snapshotArtefact(a Artefact) artefactSnapshot {
	return artefactSnapshot{
		ID: a.ID, Scope: a.Scope, Kind: a.Kind, Name: a.Name,
		Owner: a.Owner, Purpose: a.Purpose, Active: a.Active,
		Retired: a.RetiredAt.Valid, CurrentVersion: a.CurrentVersion.Int32,
	}
}

// CreateArtefact inserts a new artefact base row.
func (s *Store) CreateArtefact(ctx context.Context, a Artefact) (Artefact, error) {
	var out Artefact
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		if err := tx.GetContext(ctx, &out, `
			INSERT INTO proposals.artefacts (id, org_id, scope, kind, name, owner, purpose, active,
				end_condition, review_at, origin_run_id, origin_decision_id, origin_approval_id, package_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			RETURNING `+artefactColumns,
			a.ID, a.OrgID, a.Scope, a.Kind, a.Name, a.Owner, a.Purpose, a.Active,
			nullableBytes(a.EndCondition), a.ReviewAt, a.OriginRunID, a.OriginDecisionID, a.OriginApprovalID, a.PackageID); err != nil {
			return err
		}
		return b.Record(ctx, tx, audit.ChangeEvent(ctx, auditCategory, "create", "artefact", out.ID.String(), nil, snapshotArtefact(out)))
	})
	if isUnique(err) {
		return Artefact{}, ErrArtefactNameTaken
	}
	if err != nil {
		return Artefact{}, fmt.Errorf("create artefact: %w", err)
	}
	return out, nil
}

// EnsureArtefact inserts an artefact under a.ID unless one already exists with
// that ID (retired or not), and returns the stored row.
func (s *Store) EnsureArtefact(ctx context.Context, a Artefact) (Artefact, error) {
	var out Artefact
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO proposals.artefacts (id, org_id, scope, kind, name, owner, purpose, active,
				end_condition, review_at, origin_run_id, origin_decision_id, origin_approval_id, package_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			ON CONFLICT (id) DO NOTHING`,
			a.ID, a.OrgID, a.Scope, a.Kind, a.Name, a.Owner, a.Purpose, a.Active,
			nullableBytes(a.EndCondition), a.ReviewAt, a.OriginRunID, a.OriginDecisionID, a.OriginApprovalID, a.PackageID)
		if err != nil {
			return err
		}
		if err := tx.GetContext(ctx, &out, `SELECT `+artefactColumns+` FROM proposals.artefacts WHERE org_id = $1 AND id = $2`, a.OrgID, a.ID); err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return b.Record(ctx, tx, audit.ChangeEvent(ctx, auditCategory, "create", "artefact", out.ID.String(), nil, snapshotArtefact(out)))
	})
	if isUnique(err) {
		return Artefact{}, ErrArtefactNameTaken
	}
	if err != nil {
		return Artefact{}, fmt.Errorf("ensure artefact: %w", err)
	}
	return out, nil
}

// Artefact returns one artefact by id, retired or not.
func (s *Store) Artefact(ctx context.Context, orgID string, id uuid.UUID) (Artefact, error) {
	var a Artefact
	err := s.db.GetContext(ctx, &a, `SELECT `+artefactColumns+` FROM proposals.artefacts WHERE org_id = $1 AND id = $2`, orgID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Artefact{}, ErrArtefactNotFound
	}
	if err != nil {
		return Artefact{}, fmt.Errorf("read artefact: %w", err)
	}
	return a, nil
}

// ArtefactByName returns the live artefact of kind with the given name.
func (s *Store) ArtefactByName(ctx context.Context, orgID, kind, name string) (Artefact, error) {
	var a Artefact
	err := s.db.GetContext(ctx, &a, `
		SELECT `+artefactColumns+` FROM proposals.artefacts
		WHERE org_id = $1 AND kind = $2 AND name = $3 AND retired_at IS NULL`, orgID, kind, name)
	if errors.Is(err, sql.ErrNoRows) {
		return Artefact{}, ErrArtefactNotFound
	}
	if err != nil {
		return Artefact{}, fmt.Errorf("read artefact by name: %w", err)
	}
	return a, nil
}

// ListArtefacts returns artefacts matching f, ordered by kind and name.
func (s *Store) ListArtefacts(ctx context.Context, f ArtefactFilter) ([]Artefact, error) {
	var out []Artefact
	var active sql.NullBool
	if f.Active != nil {
		active = sql.NullBool{Bool: *f.Active, Valid: true}
	}
	if err := s.db.SelectContext(ctx, &out, `
		SELECT `+artefactColumns+` FROM proposals.artefacts
		WHERE org_id = $1
		  AND ($2 = '' OR kind = $2)
		  AND ($3::boolean IS NULL OR active = $3)
		  AND ($4::boolean OR retired_at IS NULL)
		ORDER BY kind, name`, f.OrgID, f.Kind, active, f.IncludeRetired); err != nil {
		return nil, fmt.Errorf("list artefacts: %w", err)
	}
	return out, nil
}

// UpdateArtefactMeta updates mutable metadata fields on a live artefact.
func (s *Store) UpdateArtefactMeta(ctx context.Context, orgID string, id uuid.UUID, patch ArtefactMetaPatch) (Artefact, error) {
	var out Artefact
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		before, err := lockLiveArtefact(ctx, tx, orgID, id)
		if err != nil {
			return err
		}
		after := applyMetaPatch(before, patch)
		if err := tx.GetContext(ctx, &out, `
			UPDATE proposals.artefacts
			SET name = $3, owner = $4, purpose = $5, end_condition = $6, review_at = $7,
			    origin_run_id = $8, origin_decision_id = $9, origin_approval_id = $10, updated_at = now()
			WHERE org_id = $1 AND id = $2 AND retired_at IS NULL
			RETURNING `+artefactColumns,
			orgID, id, after.Name, after.Owner, after.Purpose, nullableBytes(after.EndCondition),
			after.ReviewAt, after.OriginRunID, after.OriginDecisionID, after.OriginApprovalID); err != nil {
			return err
		}
		return b.Record(ctx, tx, audit.ChangeEvent(ctx, auditCategory, "update", "artefact", id.String(), snapshotArtefact(before), snapshotArtefact(out)))
	})
	switch {
	case errors.Is(err, ErrArtefactNotFound), errors.Is(err, ErrArtefactRetired):
		return Artefact{}, err
	case isUnique(err):
		return Artefact{}, ErrArtefactNameTaken
	case err != nil:
		return Artefact{}, fmt.Errorf("update artefact: %w", err)
	}
	return out, nil
}

func applyMetaPatch(a Artefact, p ArtefactMetaPatch) Artefact {
	if p.Name != nil {
		a.Name = *p.Name
	}
	if p.Owner != nil {
		a.Owner = *p.Owner
	}
	if p.Purpose != nil {
		a.Purpose = *p.Purpose
	}
	if p.ClearEnd {
		a.EndCondition = nil
	} else if p.EndCondition != nil {
		a.EndCondition = []byte(*p.EndCondition)
	}
	if p.ClearReviewAt {
		a.ReviewAt = sql.NullTime{}
	} else if p.ReviewAt != nil {
		a.ReviewAt = sql.NullTime{Time: *p.ReviewAt, Valid: true}
	}
	if p.OriginRunID != nil {
		a.OriginRunID = uuid.NullUUID{UUID: *p.OriginRunID, Valid: *p.OriginRunID != uuid.Nil}
	}
	if p.OriginDecisionID != nil {
		a.OriginDecisionID = uuid.NullUUID{UUID: *p.OriginDecisionID, Valid: *p.OriginDecisionID != uuid.Nil}
	}
	if p.OriginApprovalID != nil {
		a.OriginApprovalID = uuid.NullUUID{UUID: *p.OriginApprovalID, Valid: *p.OriginApprovalID != uuid.Nil}
	}
	return a
}

// SetArtefactActive enables or pauses a live artefact.
func (s *Store) SetArtefactActive(ctx context.Context, orgID string, id uuid.UUID, active bool) error {
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		before, err := lockLiveArtefact(ctx, tx, orgID, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE proposals.artefacts SET active = $3, updated_at = now() WHERE org_id = $1 AND id = $2`, orgID, id, active); err != nil {
			return err
		}
		after := before
		after.Active = active
		action := "enable"
		if !active {
			action = "disable"
		}
		return b.Record(ctx, tx, audit.ChangeEvent(ctx, auditCategory, action, "artefact", id.String(), snapshotArtefact(before), snapshotArtefact(after)))
	})
	if errors.Is(err, ErrArtefactNotFound) || errors.Is(err, ErrArtefactRetired) {
		return err
	}
	if err != nil {
		return fmt.Errorf("set artefact active: %w", err)
	}
	return nil
}

// RetireArtefact retires a live artefact, keeping its record and version
// history, discarding its draft, and freeing its name for future artefacts.
func (s *Store) RetireArtefact(ctx context.Context, orgID string, id uuid.UUID) error {
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		before, err := lockLiveArtefact(ctx, tx, orgID, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE proposals.artefacts SET active = false, retired_at = now(), updated_at = now()
			WHERE org_id = $1 AND id = $2`, orgID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM proposals.artefact_drafts WHERE artefact_id = $1`, id); err != nil {
			return fmt.Errorf("delete artefact draft: %w", err)
		}
		return b.Record(ctx, tx, audit.ChangeEvent(ctx, auditCategory, "retire", "artefact", id.String(), snapshotArtefact(before), nil))
	})
	if errors.Is(err, ErrArtefactNotFound) || errors.Is(err, ErrArtefactRetired) {
		return err
	}
	if err != nil {
		return fmt.Errorf("retire artefact: %w", err)
	}
	return nil
}

// DraftDisposition says what a publish does with a stored draft. A draft is
// somebody's unsaved work, so a publish that doesn't name one is refused rather
// than discarding it.
type DraftDisposition struct {
	// Revision discards the draft only while it is still at that revision, so a
	// draft written after the caller read it survives.
	Revision *int
	// Discard discards whatever draft there is, for a caller that decided the
	// draft is superseded.
	Discard bool
}

// PublishArtefactVersion stores v as the next published version of artefact id,
// updating current_version (and owner/purpose when given) and applying draft.
// When expected is non-nil, the current version must equal it. The draft is read
// and discarded inside this transaction, so the revision it decides on is the
// revision it discards.
func (s *Store) PublishArtefactVersion(ctx context.Context, orgID string, id uuid.UUID, v ArtefactVersion, expected *int, owner, purpose string, active *bool, draft DraftDisposition) (ArtefactVersion, error) {
	var out ArtefactVersion
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		before, err := lockLiveArtefact(ctx, tx, orgID, id)
		if err != nil {
			return err
		}
		cur := int(before.CurrentVersion.Int32)
		if expected != nil && cur != *expected {
			return ErrArtefactVersionConflict
		}
		if err := discardDraft(ctx, tx, id, draft); err != nil {
			return err
		}
		next := cur + 1
		if err := tx.GetContext(ctx, &out, `
			INSERT INTO proposals.artefact_versions (artefact_id, version, body, digest, author_id, approval_id, reverted_from)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			RETURNING `+versionColumns,
			id, next, []byte(v.Body), v.Digest, v.AuthorID, v.ApprovalID, v.RevertedFrom); err != nil {
			return fmt.Errorf("insert artefact version: %w", err)
		}
		newOwner := before.Owner
		if owner != "" {
			newOwner = owner
		}
		newPurpose := before.Purpose
		if purpose != "" {
			newPurpose = purpose
		}
		newActive := before.Active
		if active != nil {
			newActive = *active
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE proposals.artefacts
			SET current_version = $3, owner = $4, purpose = $5, active = $6,
			    origin_approval_id = COALESCE($7, origin_approval_id), updated_at = now()
			WHERE org_id = $1 AND id = $2`,
			orgID, id, next, newOwner, newPurpose, newActive, v.ApprovalID); err != nil {
			return fmt.Errorf("update artefact current version: %w", err)
		}
		after := before
		after.CurrentVersion = sql.NullInt32{Int32: int32(next), Valid: true}
		after.Owner, after.Purpose, after.Active = newOwner, newPurpose, newActive
		return b.Record(ctx, tx, audit.ChangeEvent(ctx, auditCategory, "publish", "artefact", id.String(), snapshotArtefact(before), snapshotArtefact(after)))
	})
	if err != nil {
		return ArtefactVersion{}, err
	}
	return out, nil
}

// discardDraft applies a publish's draft disposition inside its transaction.
func discardDraft(ctx context.Context, tx *sqlx.Tx, id uuid.UUID, draft DraftDisposition) error {
	var revision int
	switch err := tx.GetContext(ctx, &revision, `SELECT revision FROM proposals.artefact_drafts WHERE artefact_id = $1 FOR UPDATE`, id); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("read artefact draft: %w", err)
	}
	switch {
	case draft.Discard && draft.Revision != nil:
		return ErrArtefactDraftAmbiguous
	case draft.Discard:
		if _, err := tx.ExecContext(ctx, `DELETE FROM proposals.artefact_drafts WHERE artefact_id = $1`, id); err != nil {
			return fmt.Errorf("discard artefact draft: %w", err)
		}
		return nil
	case draft.Revision == nil:
		return fmt.Errorf("%w at revision %d", ErrArtefactDraftExists, revision)
	case *draft.Revision != revision:
		return ErrArtefactDraftConflict
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM proposals.artefact_drafts WHERE artefact_id = $1 AND revision = $2`, id, revision)
	if err != nil {
		return fmt.Errorf("discard artefact draft: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrArtefactDraftConflict
	}
	return nil
}

// ArtefactVersion returns one published version of an artefact, or its latest
// version when version == 0. It reads retired artefacts too so historical runs
// and dispatches can inspect what ran.
func (s *Store) ArtefactVersion(ctx context.Context, orgID string, id uuid.UUID, version int) (ArtefactVersion, error) {
	var out ArtefactVersion
	err := s.db.GetContext(ctx, &out, `
		SELECT v.artefact_id, v.version, v.body, v.digest, v.author_id, v.approval_id, v.reverted_from, v.created_at
		FROM proposals.artefact_versions v
		JOIN proposals.artefacts a ON a.id = v.artefact_id
		WHERE a.org_id = $1 AND v.artefact_id = $2 AND ($3 = 0 OR v.version = $3)
		ORDER BY v.version DESC LIMIT 1`, orgID, id, version)
	if errors.Is(err, sql.ErrNoRows) {
		return ArtefactVersion{}, ErrArtefactNotFound
	}
	if err != nil {
		return ArtefactVersion{}, fmt.Errorf("read artefact version: %w", err)
	}
	return out, nil
}

// ArtefactVersions returns every published version of an artefact, newest first.
func (s *Store) ArtefactVersions(ctx context.Context, orgID string, id uuid.UUID) ([]ArtefactVersion, error) {
	var out []ArtefactVersion
	if err := s.db.SelectContext(ctx, &out, `
		SELECT v.artefact_id, v.version, v.body, v.digest, v.author_id, v.approval_id, v.reverted_from, v.created_at
		FROM proposals.artefact_versions v
		JOIN proposals.artefacts a ON a.id = v.artefact_id
		WHERE a.org_id = $1 AND v.artefact_id = $2
		ORDER BY v.version DESC`, orgID, id); err != nil {
		return nil, fmt.Errorf("list artefact versions: %w", err)
	}
	return out, nil
}

// ArtefactDraft returns a live artefact's unpublished draft.
func (s *Store) ArtefactDraft(ctx context.Context, orgID string, id uuid.UUID) (ArtefactDraft, error) {
	var d ArtefactDraft
	err := s.db.GetContext(ctx, &d, draftSelect+` AND d.artefact_id = $2`, orgID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ArtefactDraft{}, ErrArtefactNoDraft
	}
	if err != nil {
		return ArtefactDraft{}, fmt.Errorf("read artefact draft: %w", err)
	}
	return d, nil
}

// ListArtefactDrafts returns every live draft of an organisation, optionally
// filtered by kind.
func (s *Store) ListArtefactDrafts(ctx context.Context, orgID, kind string) ([]ArtefactDraft, error) {
	var out []ArtefactDraft
	if err := s.db.SelectContext(ctx, &out, draftSelect+` AND ($2 = '' OR a.kind = $2) ORDER BY a.kind, a.name`, orgID, kind); err != nil {
		return nil, fmt.Errorf("list artefact drafts: %w", err)
	}
	return out, nil
}

// PutArtefactDraft saves or updates an artefact's draft with optimistic
// concurrency on revision (0 when no draft exists yet).
func (s *Store) PutArtefactDraft(ctx context.Context, orgID string, id uuid.UUID, body jsontext.Value, updatedBy string, revision int) (ArtefactDraft, error) {
	var out ArtefactDraft
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		a, err := lockLiveArtefact(ctx, tx, orgID, id)
		if err != nil {
			return err
		}
		var before ArtefactDraft
		beforeErr := tx.GetContext(ctx, &before, draftSelect+` AND d.artefact_id = $2 FOR UPDATE OF d`, orgID, id)
		if beforeErr != nil && !errors.Is(beforeErr, sql.ErrNoRows) {
			return fmt.Errorf("read artefact draft: %w", beforeErr)
		}
		var res sql.Result
		if revision == 0 {
			res, err = tx.ExecContext(ctx, `
				INSERT INTO proposals.artefact_drafts (artefact_id, body, base_version, updated_by)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (artefact_id) DO NOTHING`, id, []byte(body), a.CurrentVersion, updatedBy)
		} else {
			res, err = tx.ExecContext(ctx, `
				UPDATE proposals.artefact_drafts
				SET body = $2, revision = revision + 1, updated_by = $3, updated_at = now()
				WHERE artefact_id = $1 AND revision = $4`, id, []byte(body), updatedBy, revision)
		}
		if err != nil {
			return fmt.Errorf("write artefact draft: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrArtefactDraftConflict
		}
		if err := tx.GetContext(ctx, &out, draftSelect+` AND d.artefact_id = $2`, orgID, id); err != nil {
			return fmt.Errorf("read artefact draft: %w", err)
		}
		if beforeErr != nil {
			return b.Record(ctx, tx, audit.ChangeEvent(ctx, auditCategory, "create", "artefact_draft", id.String(), nil, out))
		}
		return b.Record(ctx, tx, audit.ChangeEvent(ctx, auditCategory, "update", "artefact_draft", id.String(), before, out))
	})
	if err != nil {
		return ArtefactDraft{}, err
	}
	return out, nil
}

// DeleteArtefactDraft discards an artefact's draft and reports whether one
// existed.
func (s *Store) DeleteArtefactDraft(ctx context.Context, orgID string, id uuid.UUID) (bool, error) {
	had := false
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		var before ArtefactDraft
		if err := tx.GetContext(ctx, &before, draftSelect+` AND d.artefact_id = $2 FOR UPDATE OF d`, orgID, id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("read artefact draft: %w", err)
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM proposals.artefact_drafts WHERE artefact_id = $1`, id)
		if err != nil {
			return fmt.Errorf("delete artefact draft: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		had = true
		return b.Record(ctx, tx, audit.ChangeEvent(ctx, auditCategory, "delete", "artefact_draft", id.String(), before, nil))
	})
	return had, err
}

// SetArtefactDependencies replaces the declared dependencies of a live artefact.
func (s *Store) SetArtefactDependencies(ctx context.Context, orgID string, id uuid.UUID, deps []ArtefactDependency) error {
	return audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, _ *audit.Batch) error {
		if _, err := lockLiveArtefact(ctx, tx, orgID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM proposals.artefact_dependencies WHERE artefact_id = $1`, id); err != nil {
			return fmt.Errorf("clear artefact dependencies: %w", err)
		}
		for _, d := range deps {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO proposals.artefact_dependencies (artefact_id, kind, ref, environment, owner)
				VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (artefact_id, kind, ref) DO UPDATE SET environment = EXCLUDED.environment, owner = EXCLUDED.owner`,
				id, d.Kind, d.Ref, d.Environment, d.Owner); err != nil {
				return fmt.Errorf("save artefact dependency: %w", err)
			}
		}
		return nil
	})
}

// ArtefactDependencies returns the dependencies declared by artefact id.
func (s *Store) ArtefactDependencies(ctx context.Context, orgID string, id uuid.UUID) ([]ArtefactDependency, error) {
	var out []ArtefactDependency
	if err := s.db.SelectContext(ctx, &out, `
		SELECT d.artefact_id, d.kind, d.ref, d.environment, d.owner
		FROM proposals.artefact_dependencies d
		JOIN proposals.artefacts a ON a.id = d.artefact_id
		WHERE a.org_id = $1 AND d.artefact_id = $2
		ORDER BY d.kind, d.ref`, orgID, id); err != nil {
		return nil, fmt.Errorf("list artefact dependencies: %w", err)
	}
	return out, nil
}

// SetArtefactConsumers replaces the declared consumers of a live artefact.
func (s *Store) SetArtefactConsumers(ctx context.Context, orgID string, id uuid.UUID, consumers []ArtefactConsumer) error {
	return audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, _ *audit.Batch) error {
		if _, err := lockLiveArtefact(ctx, tx, orgID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM proposals.artefact_consumers WHERE artefact_id = $1`, id); err != nil {
			return fmt.Errorf("clear artefact consumers: %w", err)
		}
		for _, c := range consumers {
			classes := c.ActionClasses
			if len(classes) == 0 {
				classes = jsontext.Value(`[]`)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO proposals.artefact_consumers (artefact_id, consumer_id, action_classes)
				VALUES ($1, $2, ARRAY(SELECT jsonb_array_elements_text($3::jsonb)))
				ON CONFLICT (artefact_id, consumer_id) DO UPDATE SET action_classes = EXCLUDED.action_classes`,
				id, c.ConsumerID, string(classes)); err != nil {
				return fmt.Errorf("save artefact consumer: %w", err)
			}
		}
		return nil
	})
}

// ArtefactConsumers returns the consumers declared for artefact id.
func (s *Store) ArtefactConsumers(ctx context.Context, orgID string, id uuid.UUID) ([]ArtefactConsumer, error) {
	var out []ArtefactConsumer
	if err := s.db.SelectContext(ctx, &out, `
		SELECT c.artefact_id, c.consumer_id, to_jsonb(c.action_classes) AS action_classes
		FROM proposals.artefact_consumers c
		JOIN proposals.artefacts a ON a.id = c.artefact_id
		WHERE a.org_id = $1 AND c.artefact_id = $2
		ORDER BY c.consumer_id`, orgID, id); err != nil {
		return nil, fmt.Errorf("list artefact consumers: %w", err)
	}
	return out, nil
}

func lockLiveArtefact(ctx context.Context, tx *sqlx.Tx, orgID string, id uuid.UUID) (Artefact, error) {
	var a Artefact
	err := tx.GetContext(ctx, &a, `
		SELECT `+artefactColumns+` FROM proposals.artefacts
		WHERE org_id = $1 AND id = $2 FOR UPDATE`, orgID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Artefact{}, ErrArtefactNotFound
	}
	if err != nil {
		return Artefact{}, fmt.Errorf("lock artefact: %w", err)
	}
	if a.RetiredAt.Valid {
		return Artefact{}, ErrArtefactRetired
	}
	return a, nil
}

func nullableBytes(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

// MarshalStringSlice encodes a string slice as a JSON array.
func MarshalStringSlice(s []string) (jsontext.Value, error) {
	if s == nil {
		s = []string{}
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("encode string list: %w", err)
	}
	return raw, nil
}
