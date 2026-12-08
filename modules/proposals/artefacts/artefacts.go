// Package artefacts is the proposals module's shared store API for every
// artefact Archie writes (workflows, triggers, schedules, monitors, script
// steps, sandboxed scripts, deciders, and any new kind). Every kind keeps its
// own kind table in its owning module's schema sharing the artefact's id, and
// delegates identity, versions, drafts, diffing, publishing rules, retirement,
// dependencies and consumers to this store.
package artefacts

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/proposals/internal/store"
)

// Built-in artefact kinds. The base accepts any non-empty kind string, so a
// new kind needs only its own kind table without changing the base.
const (
	KindWorkflow        = "workflow"
	KindTrigger         = "trigger"
	KindSchedule        = "schedule"
	KindMonitor         = "monitor"
	KindScriptStep      = "script_step"
	KindSandboxedScript = "sandboxed_script"
	KindDecider         = "decider"
)

// Scopes an artefact belongs to.
const (
	ScopeInstance = "instance"
	ScopeOrg      = "org"
	ScopePerson   = "person"
)

var (
	// ErrNotFound means no artefact or version matches the lookup.
	ErrNotFound = store.ErrArtefactNotFound
	// ErrNameTaken means another live artefact of the same kind uses the name.
	ErrNameTaken = store.ErrArtefactNameTaken
	// ErrVersionConflict means the artefact's current version differs from the
	// caller's expected version.
	ErrVersionConflict = store.ErrArtefactVersionConflict
	// ErrDraftConflict means the stored draft changed since the caller read it.
	ErrDraftConflict = store.ErrArtefactDraftConflict
	// ErrNoDraft means the artefact has no draft.
	ErrNoDraft = store.ErrArtefactNoDraft
	// ErrDraftExists means the artefact has a draft the publish would discard,
	// and the request named no revision to discard. The error names the revision
	// the draft is at.
	ErrDraftExists = store.ErrArtefactDraftExists
	// ErrRetired means the artefact has been retired and cannot be modified.
	ErrRetired = store.ErrArtefactRetired
	// ErrOwnerRequired means publishing was attempted without an owner.
	ErrOwnerRequired = errors.New("an owner is required to publish an artefact")
	// ErrPurposeRequired means publishing was attempted without a purpose.
	ErrPurposeRequired = errors.New("a purpose is required to publish an artefact")
	// ErrPublishRefused means judgement refused publishing this version.
	ErrPublishRefused = errors.New("judgement refused publishing the artefact")
	// ErrApprovalRequired means judgement requires an approval to publish.
	ErrApprovalRequired = fmt.Errorf("%w: approval required", ErrPublishRefused)
	// ErrInvalid means the request is structurally invalid.
	ErrInvalid = errors.New("invalid artefact")
)

// Artefact is the base record shared by every artefact kind (R52).
type Artefact struct {
	ID               uuid.UUID      `json:"id"`
	OrgID            string         `json:"org_id"`
	Scope            string         `json:"scope"`
	Kind             string         `json:"kind"`
	Name             string         `json:"name"`
	Owner            string         `json:"owner"`
	Purpose          string         `json:"purpose"`
	Active           bool           `json:"active"`
	RetiredAt        *time.Time     `json:"retired_at,omitzero"`
	EndCondition     jsontext.Value `json:"end_condition,omitzero"`
	ReviewAt         *time.Time     `json:"review_at,omitzero"`
	OriginRunID      *uuid.UUID     `json:"origin_run_id,omitzero"`
	OriginDecisionID *uuid.UUID     `json:"origin_decision_id,omitzero"`
	OriginApprovalID *uuid.UUID     `json:"origin_approval_id,omitzero"`
	PackageID        *uuid.UUID     `json:"package_id,omitzero"`
	CurrentVersion   int            `json:"current_version"`
	CreatedAt        time.Time      `json:"created_at"`
	UpdatedAt        time.Time      `json:"updated_at"`
}

// Version is one published immutable version of an artefact.
type Version struct {
	ArtefactID   uuid.UUID      `json:"artefact_id"`
	Version      int            `json:"version"`
	Body         jsontext.Value `json:"body"`
	Digest       []byte         `json:"digest"`
	AuthorID     string         `json:"author_id"`
	ApprovalID   *uuid.UUID     `json:"approval_id,omitzero"`
	RevertedFrom *int           `json:"reverted_from,omitzero"`
	CreatedAt    time.Time      `json:"created_at"`
}

// Draft is the unpublished edit of an artefact.
type Draft struct {
	ArtefactID  uuid.UUID      `json:"artefact_id"`
	Kind        string         `json:"kind"`
	Name        string         `json:"name"`
	Body        jsontext.Value `json:"body"`
	BaseVersion int            `json:"base_version"`
	Revision    int            `json:"revision"`
	UpdatedBy   string         `json:"updated_by"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

// Dependency is something an artefact relies on staying true (R58).
type Dependency struct {
	Kind        string `json:"kind"`
	Ref         string `json:"ref"`
	Environment string `json:"environment,omitzero"`
	Owner       string `json:"owner,omitzero"`
}

// Consumer is a workflow or decider an artefact's output reaches, with the
// action classes it can take (R57).
type Consumer struct {
	ConsumerID    uuid.UUID `json:"consumer_id"`
	ActionClasses []string  `json:"action_classes"`
}

// ListFilter narrows List.
type ListFilter struct {
	OrgID          string
	Kind           string
	Active         *bool
	IncludeRetired bool
}

// CreateRequest registers a new artefact base row.
type CreateRequest struct {
	ID               uuid.UUID
	OrgID            string
	Scope            string
	Kind             string
	Name             string
	Owner            string
	Purpose          string
	Active           bool
	EndCondition     jsontext.Value
	ReviewAt         *time.Time
	OriginRunID      *uuid.UUID
	OriginDecisionID *uuid.UUID
	OriginApprovalID *uuid.UUID
	PackageID        *uuid.UUID
}

// MetaUpdate changes mutable metadata on a live artefact.
type MetaUpdate struct {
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

// PublishRequest publishes a new version of an artefact. Owner and Purpose are
// optional when the artefact already carries them; publishing is refused when
// either effective value is blank.
type PublishRequest struct {
	OrgID           string
	ID              uuid.UUID
	Body            jsontext.Value
	AuthorID        string
	ApprovalID      *uuid.UUID
	RevertedFrom    *int
	ExpectedVersion *int
	Owner           string
	Purpose         string
	Active          *bool
	// DraftRevision discards the artefact's draft only while it is still at
	// that revision, so a draft written after the caller read it is not lost.
	DraftRevision *int
	// DiscardDraft discards whatever draft there is. It is for a caller that
	// decided the draft is superseded, never a default.
	DiscardDraft bool
}

// RevertRequest publishes a new version whose body matches TargetVersion.
type RevertRequest struct {
	OrgID           string
	ID              uuid.UUID
	TargetVersion   int
	AuthorID        string
	ApprovalID      *uuid.UUID
	ExpectedVersion *int
}

// PublishCheck is the concrete action handed to PublishJudge before a version
// is stored.
type PublishCheck struct {
	Artefact   Artefact
	Body       jsontext.Value
	Digest     []byte
	AuthorID   string
	ApprovalID *uuid.UUID
	Consumers  []Consumer
}

// PublishVerdict is the judge's decision on publishing an artefact version.
type PublishVerdict struct {
	DecisionID uuid.UUID
	Level      judgement.Level
	Reason     string
}

// PublishJudge evaluates whether an artefact version may be published (R57).
type PublishJudge interface {
	JudgePublish(ctx context.Context, req PublishCheck) (PublishVerdict, error)
}

type baseRepo interface {
	CreateArtefact(ctx context.Context, a store.Artefact) (store.Artefact, error)
	EnsureArtefact(ctx context.Context, a store.Artefact) (store.Artefact, error)
	Artefact(ctx context.Context, orgID string, id uuid.UUID) (store.Artefact, error)
	ArtefactByName(ctx context.Context, orgID, kind, name string) (store.Artefact, error)
	ListArtefacts(ctx context.Context, f store.ArtefactFilter) ([]store.Artefact, error)
	UpdateArtefactMeta(ctx context.Context, orgID string, id uuid.UUID, patch store.ArtefactMetaPatch) (store.Artefact, error)
	SetArtefactActive(ctx context.Context, orgID string, id uuid.UUID, active bool) error
	RetireArtefact(ctx context.Context, orgID string, id uuid.UUID) error
}

type versionRepo interface {
	PublishArtefactVersion(ctx context.Context, orgID string, id uuid.UUID, v store.ArtefactVersion, expected *int, owner, purpose string, active *bool, draft store.DraftDisposition) (store.ArtefactVersion, error)
	ArtefactVersion(ctx context.Context, orgID string, id uuid.UUID, version int) (store.ArtefactVersion, error)
	ArtefactVersions(ctx context.Context, orgID string, id uuid.UUID) ([]store.ArtefactVersion, error)
	ArtefactDraft(ctx context.Context, orgID string, id uuid.UUID) (store.ArtefactDraft, error)
	ListArtefactDrafts(ctx context.Context, orgID, kind string) ([]store.ArtefactDraft, error)
	PutArtefactDraft(ctx context.Context, orgID string, id uuid.UUID, body jsontext.Value, updatedBy string, revision int) (store.ArtefactDraft, error)
	DeleteArtefactDraft(ctx context.Context, orgID string, id uuid.UUID) (bool, error)
}

type edgeRepo interface {
	SetArtefactDependencies(ctx context.Context, orgID string, id uuid.UUID, deps []store.ArtefactDependency) error
	ArtefactDependencies(ctx context.Context, orgID string, id uuid.UUID) ([]store.ArtefactDependency, error)
	SetArtefactConsumers(ctx context.Context, orgID string, id uuid.UUID, consumers []store.ArtefactConsumer) error
	ArtefactConsumers(ctx context.Context, orgID string, id uuid.UUID) ([]store.ArtefactConsumer, error)
}

// Store is the proposals module's shared artefact store API (R52, R57, R58,
// R66). Every module reaches proposals.artefacts through it.
type Store struct {
	base     baseRepo
	versions versionRepo
	edges    edgeRepo
	auditor  func(audit.TxRecorder)
	judge    PublishJudge
}

// New returns an artefact store backed by db.
func New(db *sqlx.DB) *Store {
	return NewWithStore(store.New(db))
}

// NewWithStore returns an artefact store sharing an existing proposals store.
func NewWithStore(s *store.Store) *Store {
	return &Store{base: s, versions: s, edges: s, auditor: s.UseAudit}
}

// newWithRepos builds a Store over injected repository implementations (used by
// tests).
func newWithRepos(b baseRepo, v versionRepo, e edgeRepo) *Store {
	return &Store{base: b, versions: v, edges: e}
}

// UseAudit records every artefact write through rec inside its transaction.
func (s *Store) UseAudit(rec audit.TxRecorder) {
	if s.auditor != nil {
		s.auditor(rec)
	}
}

// UseJudge attaches the judgement gate evaluated before every publish.
func (s *Store) UseJudge(j PublishJudge) { s.judge = j }

// Create registers a new artefact base row.
func (s *Store) Create(ctx context.Context, req CreateRequest) (Artefact, error) {
	row, err := toStoreArtefact(req)
	if err != nil {
		return Artefact{}, err
	}
	created, err := s.base.CreateArtefact(ctx, row)
	if err != nil {
		return Artefact{}, err
	}
	return fromStoreArtefact(created), nil
}

// Ensure registers an artefact under req.ID if none exists, or returns the
// existing row (retired or live).
func (s *Store) Ensure(ctx context.Context, req CreateRequest) (Artefact, error) {
	if req.ID == uuid.Nil {
		return Artefact{}, fmt.Errorf("%w: ensure requires an id", ErrInvalid)
	}
	row, err := toStoreArtefact(req)
	if err != nil {
		return Artefact{}, err
	}
	stored, err := s.base.EnsureArtefact(ctx, row)
	if err != nil {
		return Artefact{}, err
	}
	return fromStoreArtefact(stored), nil
}

// Get returns one artefact by id, retired or not.
func (s *Store) Get(ctx context.Context, orgID string, id uuid.UUID) (Artefact, error) {
	row, err := s.base.Artefact(ctx, orgID, id)
	if err != nil {
		return Artefact{}, err
	}
	return fromStoreArtefact(row), nil
}

// ByName returns the live artefact of kind with name.
func (s *Store) ByName(ctx context.Context, orgID, kind, name string) (Artefact, error) {
	row, err := s.base.ArtefactByName(ctx, orgID, kind, name)
	if err != nil {
		return Artefact{}, err
	}
	return fromStoreArtefact(row), nil
}

// List returns artefacts matching filter, ordered by kind and name.
func (s *Store) List(ctx context.Context, filter ListFilter) ([]Artefact, error) {
	rows, err := s.base.ListArtefacts(ctx, store.ArtefactFilter{
		OrgID: filter.OrgID, Kind: filter.Kind, Active: filter.Active, IncludeRetired: filter.IncludeRetired,
	})
	if err != nil {
		return nil, err
	}
	out := make([]Artefact, 0, len(rows))
	for _, r := range rows {
		out = append(out, fromStoreArtefact(r))
	}
	return out, nil
}

// UpdateMeta updates mutable metadata fields on a live artefact.
func (s *Store) UpdateMeta(ctx context.Context, orgID string, id uuid.UUID, u MetaUpdate) (Artefact, error) {
	if u.Name != nil && strings.TrimSpace(*u.Name) == "" {
		return Artefact{}, fmt.Errorf("%w: name cannot be empty", ErrInvalid)
	}
	if u.EndCondition != nil && len(*u.EndCondition) > 0 && !u.EndCondition.IsValid() {
		return Artefact{}, fmt.Errorf("%w: end_condition must be valid JSON", ErrInvalid)
	}
	row, err := s.base.UpdateArtefactMeta(ctx, orgID, id, store.ArtefactMetaPatch{
		Name: u.Name, Owner: u.Owner, Purpose: u.Purpose,
		EndCondition: u.EndCondition, ClearEnd: u.ClearEnd,
		ReviewAt: u.ReviewAt, ClearReviewAt: u.ClearReviewAt,
		OriginRunID: u.OriginRunID, OriginDecisionID: u.OriginDecisionID, OriginApprovalID: u.OriginApprovalID,
	})
	if err != nil {
		return Artefact{}, err
	}
	return fromStoreArtefact(row), nil
}

// Rename changes a live artefact's name.
func (s *Store) Rename(ctx context.Context, orgID string, id uuid.UUID, name string) error {
	_, err := s.UpdateMeta(ctx, orgID, id, MetaUpdate{Name: &name})
	return err
}

// SetActive enables or pauses a live artefact.
func (s *Store) SetActive(ctx context.Context, orgID string, id uuid.UUID, active bool) error {
	return s.base.SetArtefactActive(ctx, orgID, id, active)
}

// Retire unpublishes a live artefact, discards its draft, and keeps its record
// and version history.
func (s *Store) Retire(ctx context.Context, orgID string, id uuid.UUID) error {
	return s.base.RetireArtefact(ctx, orgID, id)
}

// Publish validates base rules (owner, purpose, judgement), computes the
// version digest, stores the next version, and discards any draft.
func (s *Store) Publish(ctx context.Context, req PublishRequest) (Version, error) {
	if len(req.Body) == 0 || !req.Body.IsValid() {
		return Version{}, fmt.Errorf("%w: body must be valid JSON", ErrInvalid)
	}
	a, err := s.Get(ctx, req.OrgID, req.ID)
	if err != nil {
		return Version{}, err
	}
	if a.RetiredAt != nil {
		return Version{}, ErrRetired
	}
	owner := firstNonEmpty(req.Owner, a.Owner)
	if owner == "" {
		return Version{}, ErrOwnerRequired
	}
	purpose := firstNonEmpty(req.Purpose, a.Purpose)
	if purpose == "" {
		return Version{}, ErrPurposeRequired
	}
	if req.DraftRevision != nil && req.DiscardDraft {
		return Version{}, fmt.Errorf("%w: name the draft revision or discard whatever draft there is, not both", ErrInvalid)
	}
	canonical, digest, err := canonicalDigest(req.Body)
	if err != nil {
		return Version{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	a.Owner, a.Purpose = owner, purpose
	if err := s.checkPublishJudgement(ctx, a, canonical, digest, req); err != nil {
		return Version{}, err
	}
	stored, err := s.versions.PublishArtefactVersion(ctx, req.OrgID, req.ID, store.ArtefactVersion{
		ArtefactID:   req.ID,
		Body:         canonical,
		Digest:       digest,
		AuthorID:     req.AuthorID,
		ApprovalID:   nullUUIDPtr(req.ApprovalID),
		RevertedFrom: nullInt32Ptr(req.RevertedFrom),
	}, req.ExpectedVersion, owner, purpose, req.Active, store.DraftDisposition{
		Revision: req.DraftRevision,
		Discard:  req.DiscardDraft,
	})
	if err != nil {
		return Version{}, err
	}
	return fromStoreVersion(stored), nil
}

func (s *Store) checkPublishJudgement(ctx context.Context, a Artefact, body jsontext.Value, digest []byte, req PublishRequest) error {
	if s.judge == nil {
		return nil
	}
	consumers, err := s.Consumers(ctx, req.OrgID, req.ID)
	if err != nil {
		return fmt.Errorf("read artefact consumers: %w", err)
	}
	verdict, err := s.judge.JudgePublish(ctx, PublishCheck{
		Artefact:   a,
		Body:       body,
		Digest:     digest,
		AuthorID:   req.AuthorID,
		ApprovalID: req.ApprovalID,
		Consumers:  consumers,
	})
	if err != nil {
		return fmt.Errorf("judge artefact publish: %w", err)
	}
	switch {
	case verdict.Level == judgement.Never:
		if verdict.Reason != "" {
			return fmt.Errorf("%w: %s", ErrPublishRefused, verdict.Reason)
		}
		return ErrPublishRefused
	case verdict.Level >= judgement.ProposeAndWait && req.ApprovalID == nil:
		if verdict.Reason != "" {
			return fmt.Errorf("%w: %s", ErrApprovalRequired, verdict.Reason)
		}
		return ErrApprovalRequired
	}
	return nil
}

// Revert publishes a new version carrying the body of TargetVersion and
// recording reverted_from = TargetVersion.
func (s *Store) Revert(ctx context.Context, req RevertRequest) (Version, error) {
	if req.TargetVersion <= 0 {
		return Version{}, fmt.Errorf("%w: target version must be positive", ErrInvalid)
	}
	target, err := s.Version(ctx, req.OrgID, req.ID, req.TargetVersion)
	if err != nil {
		return Version{}, err
	}
	revertedFrom := req.TargetVersion
	return s.Publish(ctx, PublishRequest{
		OrgID:           req.OrgID,
		ID:              req.ID,
		Body:            target.Body,
		AuthorID:        req.AuthorID,
		ApprovalID:      req.ApprovalID,
		RevertedFrom:    &revertedFrom,
		ExpectedVersion: req.ExpectedVersion,
	})
}

// Version returns one published version of an artefact, or the latest when
// version is 0.
func (s *Store) Version(ctx context.Context, orgID string, id uuid.UUID, version int) (Version, error) {
	row, err := s.versions.ArtefactVersion(ctx, orgID, id, version)
	if err != nil {
		return Version{}, err
	}
	return fromStoreVersion(row), nil
}

// Versions returns every published version of an artefact, newest first.
func (s *Store) Versions(ctx context.Context, orgID string, id uuid.UUID) ([]Version, error) {
	rows, err := s.versions.ArtefactVersions(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	out := make([]Version, 0, len(rows))
	for _, r := range rows {
		out = append(out, fromStoreVersion(r))
	}
	return out, nil
}

// Draft returns a live artefact's unpublished draft.
func (s *Store) Draft(ctx context.Context, orgID string, id uuid.UUID) (Draft, error) {
	row, err := s.versions.ArtefactDraft(ctx, orgID, id)
	if err != nil {
		return Draft{}, err
	}
	return fromStoreDraft(row), nil
}

// Drafts returns every live draft of orgID, optionally filtered by kind.
func (s *Store) Drafts(ctx context.Context, orgID, kind string) ([]Draft, error) {
	rows, err := s.versions.ListArtefactDrafts(ctx, orgID, kind)
	if err != nil {
		return nil, err
	}
	out := make([]Draft, 0, len(rows))
	for _, r := range rows {
		out = append(out, fromStoreDraft(r))
	}
	return out, nil
}

// PutDraft stores or updates an artefact's draft with optimistic concurrency on
// revision (0 when no draft exists yet).
func (s *Store) PutDraft(ctx context.Context, orgID string, id uuid.UUID, body jsontext.Value, updatedBy string, revision int) (Draft, error) {
	if len(body) == 0 || !body.IsValid() {
		return Draft{}, fmt.Errorf("%w: draft body must be valid JSON", ErrInvalid)
	}
	row, err := s.versions.PutArtefactDraft(ctx, orgID, id, body, updatedBy, revision)
	if err != nil {
		return Draft{}, err
	}
	return fromStoreDraft(row), nil
}

// DeleteDraft discards an artefact's draft and reports whether one existed.
func (s *Store) DeleteDraft(ctx context.Context, orgID string, id uuid.UUID) (bool, error) {
	return s.versions.DeleteArtefactDraft(ctx, orgID, id)
}

// SetDependencies replaces the declared dependencies of a live artefact (R58).
func (s *Store) SetDependencies(ctx context.Context, orgID string, id uuid.UUID, deps []Dependency) error {
	rows := make([]store.ArtefactDependency, 0, len(deps))
	for _, d := range deps {
		if strings.TrimSpace(d.Kind) == "" || strings.TrimSpace(d.Ref) == "" {
			return fmt.Errorf("%w: dependency requires kind and ref", ErrInvalid)
		}
		rows = append(rows, store.ArtefactDependency{
			ArtefactID:  id,
			Kind:        strings.TrimSpace(d.Kind),
			Ref:         strings.TrimSpace(d.Ref),
			Environment: nullString(d.Environment),
			Owner:       nullString(d.Owner),
		})
	}
	return s.edges.SetArtefactDependencies(ctx, orgID, id, rows)
}

// Dependencies returns an artefact's declared dependencies.
func (s *Store) Dependencies(ctx context.Context, orgID string, id uuid.UUID) ([]Dependency, error) {
	rows, err := s.edges.ArtefactDependencies(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	out := make([]Dependency, 0, len(rows))
	for _, r := range rows {
		out = append(out, Dependency{
			Kind:        r.Kind,
			Ref:         r.Ref,
			Environment: r.Environment.String,
			Owner:       r.Owner.String,
		})
	}
	return out, nil
}

// SetConsumers replaces the declared consumers of a live artefact (R57).
func (s *Store) SetConsumers(ctx context.Context, orgID string, id uuid.UUID, consumers []Consumer) error {
	rows := make([]store.ArtefactConsumer, 0, len(consumers))
	for _, c := range consumers {
		if c.ConsumerID == uuid.Nil {
			return fmt.Errorf("%w: consumer requires consumer_id", ErrInvalid)
		}
		classes, err := store.MarshalStringSlice(c.ActionClasses)
		if err != nil {
			return err
		}
		rows = append(rows, store.ArtefactConsumer{
			ArtefactID:    id,
			ConsumerID:    c.ConsumerID,
			ActionClasses: classes,
		})
	}
	return s.edges.SetArtefactConsumers(ctx, orgID, id, rows)
}

// Consumers returns an artefact's declared consumers.
func (s *Store) Consumers(ctx context.Context, orgID string, id uuid.UUID) ([]Consumer, error) {
	rows, err := s.edges.ArtefactConsumers(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	out := make([]Consumer, 0, len(rows))
	for _, r := range rows {
		var classes []string
		if len(r.ActionClasses) > 0 {
			if err := json.Unmarshal(r.ActionClasses, &classes); err != nil {
				return nil, fmt.Errorf("decode consumer action classes: %w", err)
			}
		}
		if classes == nil {
			classes = []string{}
		}
		out = append(out, Consumer{ConsumerID: r.ConsumerID, ActionClasses: classes})
	}
	return out, nil
}

func toStoreArtefact(req CreateRequest) (store.Artefact, error) {
	kind := strings.TrimSpace(req.Kind)
	name := strings.TrimSpace(req.Name)
	if req.OrgID == "" || kind == "" || name == "" {
		return store.Artefact{}, fmt.Errorf("%w: org_id, kind and name are required", ErrInvalid)
	}
	scope := req.Scope
	if scope == "" {
		scope = ScopeOrg
	}
	switch scope {
	case ScopeInstance, ScopeOrg, ScopePerson:
	default:
		return store.Artefact{}, fmt.Errorf("%w: invalid scope %q", ErrInvalid, scope)
	}
	if len(req.EndCondition) > 0 && !req.EndCondition.IsValid() {
		return store.Artefact{}, fmt.Errorf("%w: end_condition must be valid JSON", ErrInvalid)
	}
	id := req.ID
	if id == uuid.Nil {
		id = uuid.New()
	}
	return store.Artefact{
		ID:               id,
		OrgID:            req.OrgID,
		Scope:            scope,
		Kind:             kind,
		Name:             name,
		Owner:            strings.TrimSpace(req.Owner),
		Purpose:          strings.TrimSpace(req.Purpose),
		Active:           req.Active,
		EndCondition:     []byte(req.EndCondition),
		ReviewAt:         nullTimePtr(req.ReviewAt),
		OriginRunID:      nullUUIDPtr(req.OriginRunID),
		OriginDecisionID: nullUUIDPtr(req.OriginDecisionID),
		OriginApprovalID: nullUUIDPtr(req.OriginApprovalID),
		PackageID:        nullUUIDPtr(req.PackageID),
	}, nil
}

func fromStoreArtefact(r store.Artefact) Artefact {
	out := Artefact{
		ID:               r.ID,
		OrgID:            r.OrgID,
		Scope:            r.Scope,
		Kind:             r.Kind,
		Name:             r.Name,
		Owner:            r.Owner,
		Purpose:          r.Purpose,
		Active:           r.Active,
		RetiredAt:        timePtr(r.RetiredAt),
		ReviewAt:         timePtr(r.ReviewAt),
		OriginRunID:      uuidPtr(r.OriginRunID),
		OriginDecisionID: uuidPtr(r.OriginDecisionID),
		OriginApprovalID: uuidPtr(r.OriginApprovalID),
		PackageID:        uuidPtr(r.PackageID),
		CurrentVersion:   int(r.CurrentVersion.Int32),
		CreatedAt:        r.CreatedAt,
		UpdatedAt:        r.UpdatedAt,
	}
	if len(r.EndCondition) > 0 {
		out.EndCondition = jsontext.Value(r.EndCondition)
	}
	return out
}

func fromStoreVersion(r store.ArtefactVersion) Version {
	out := Version{
		ArtefactID: r.ArtefactID,
		Version:    r.Version,
		Body:       r.Body,
		Digest:     r.Digest,
		AuthorID:   r.AuthorID,
		ApprovalID: uuidPtr(r.ApprovalID),
		CreatedAt:  r.CreatedAt,
	}
	if r.RevertedFrom.Valid {
		v := int(r.RevertedFrom.Int32)
		out.RevertedFrom = &v
	}
	return out
}

func fromStoreDraft(r store.ArtefactDraft) Draft {
	return Draft{
		ArtefactID:  r.ArtefactID,
		Kind:        r.Kind,
		Name:        r.Name,
		Body:        r.Body,
		BaseVersion: int(r.BaseVersion.Int32),
		Revision:    r.Revision,
		UpdatedBy:   r.UpdatedBy,
		UpdatedAt:   r.UpdatedAt,
	}
}

func firstNonEmpty(a, b string) string {
	if s := strings.TrimSpace(a); s != "" {
		return s
	}
	return strings.TrimSpace(b)
}

func nullUUIDPtr(p *uuid.UUID) uuid.NullUUID {
	if p == nil || *p == uuid.Nil {
		return uuid.NullUUID{}
	}
	return uuid.NullUUID{UUID: *p, Valid: true}
}

func uuidPtr(n uuid.NullUUID) *uuid.UUID {
	if !n.Valid {
		return nil
	}
	id := n.UUID
	return &id
}

func nullTimePtr(p *time.Time) sql.NullTime {
	if p == nil || p.IsZero() {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *p, Valid: true}
}

func timePtr(n sql.NullTime) *time.Time {
	if !n.Valid {
		return nil
	}
	t := n.Time
	return &t
}

func nullInt32Ptr(p *int) sql.NullInt32 {
	if p == nil {
		return sql.NullInt32{}
	}
	return sql.NullInt32{Int32: int32(*p), Valid: true}
}

func nullString(s string) sql.NullString {
	s = strings.TrimSpace(s)
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}
