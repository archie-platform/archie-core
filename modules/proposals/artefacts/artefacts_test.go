package artefacts

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/proposals/internal/store"
)

// memRepo is an in-memory implementation of the proposals artefact tables
// enforcing the same unique, optimistic-concurrency and retirement semantics as
// Postgres.
type memRepo struct {
	mu           sync.Mutex
	artefacts    map[uuid.UUID]store.Artefact
	versions     map[uuid.UUID][]store.ArtefactVersion
	drafts       map[uuid.UUID]store.ArtefactDraft
	dependencies map[uuid.UUID][]store.ArtefactDependency
	consumers    map[uuid.UUID][]store.ArtefactConsumer
}

func newMemRepo() *memRepo {
	return &memRepo{
		artefacts:    make(map[uuid.UUID]store.Artefact),
		versions:     make(map[uuid.UUID][]store.ArtefactVersion),
		drafts:       make(map[uuid.UUID]store.ArtefactDraft),
		dependencies: make(map[uuid.UUID][]store.ArtefactDependency),
		consumers:    make(map[uuid.UUID][]store.ArtefactConsumer),
	}
}

func (m *memRepo) liveNameTaken(orgID, kind, name string, exclude uuid.UUID) bool {
	for _, a := range m.artefacts {
		if a.ID != exclude && a.OrgID == orgID && a.Kind == kind && a.Name == name && !a.RetiredAt.Valid {
			return true
		}
	}
	return false
}

func (m *memRepo) CreateArtefact(_ context.Context, a store.Artefact) (store.Artefact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.liveNameTaken(a.OrgID, a.Kind, a.Name, uuid.Nil) {
		return store.Artefact{}, store.ErrArtefactNameTaken
	}
	now := time.Now().UTC()
	a.CreatedAt, a.UpdatedAt = now, now
	m.artefacts[a.ID] = a
	return a, nil
}

func (m *memRepo) EnsureArtefact(_ context.Context, a store.Artefact) (store.Artefact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.artefacts[a.ID]; ok {
		return cur, nil
	}
	if m.liveNameTaken(a.OrgID, a.Kind, a.Name, uuid.Nil) {
		return store.Artefact{}, store.ErrArtefactNameTaken
	}
	now := time.Now().UTC()
	a.CreatedAt, a.UpdatedAt = now, now
	m.artefacts[a.ID] = a
	return a, nil
}

func (m *memRepo) Artefact(_ context.Context, orgID string, id uuid.UUID) (store.Artefact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return store.Artefact{}, store.ErrArtefactNotFound
	}
	return a, nil
}

func (m *memRepo) ArtefactByName(_ context.Context, orgID, kind, name string) (store.Artefact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.artefacts {
		if a.OrgID == orgID && a.Kind == kind && a.Name == name && !a.RetiredAt.Valid {
			return a, nil
		}
	}
	return store.Artefact{}, store.ErrArtefactNotFound
}

func (m *memRepo) ListArtefacts(_ context.Context, f store.ArtefactFilter) ([]store.Artefact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Artefact
	for _, a := range m.artefacts {
		if a.OrgID != f.OrgID {
			continue
		}
		if f.Kind != "" && a.Kind != f.Kind {
			continue
		}
		if f.Active != nil && a.Active != *f.Active {
			continue
		}
		if !f.IncludeRetired && a.RetiredAt.Valid {
			continue
		}
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b store.Artefact) int {
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

func (m *memRepo) UpdateArtefactMeta(_ context.Context, orgID string, id uuid.UUID, p store.ArtefactMetaPatch) (store.Artefact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return store.Artefact{}, store.ErrArtefactNotFound
	}
	if a.RetiredAt.Valid {
		return store.Artefact{}, store.ErrArtefactRetired
	}
	if p.Name != nil && m.liveNameTaken(orgID, a.Kind, *p.Name, id) {
		return store.Artefact{}, store.ErrArtefactNameTaken
	}
	if p.Name != nil {
		a.Name = *p.Name
	}
	if p.Owner != nil {
		a.Owner = *p.Owner
	}
	if p.Purpose != nil {
		a.Purpose = *p.Purpose
	}
	a.UpdatedAt = time.Now().UTC()
	m.artefacts[id] = a
	return a, nil
}

func (m *memRepo) SetArtefactActive(_ context.Context, orgID string, id uuid.UUID, active bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return store.ErrArtefactNotFound
	}
	if a.RetiredAt.Valid {
		return store.ErrArtefactRetired
	}
	a.Active = active
	a.UpdatedAt = time.Now().UTC()
	m.artefacts[id] = a
	return nil
}

func (m *memRepo) RetireArtefact(_ context.Context, orgID string, id uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return store.ErrArtefactNotFound
	}
	if a.RetiredAt.Valid {
		return store.ErrArtefactRetired
	}
	now := time.Now().UTC()
	a.Active = false
	a.RetiredAt = sql.NullTime{Time: now, Valid: true}
	a.UpdatedAt = now
	m.artefacts[id] = a
	delete(m.drafts, id)
	return nil
}

func (m *memRepo) PublishArtefactVersion(_ context.Context, orgID string, id uuid.UUID, v store.ArtefactVersion, expected *int, owner, purpose string, active *bool, draft store.DraftDisposition) (store.ArtefactVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return store.ArtefactVersion{}, store.ErrArtefactNotFound
	}
	if a.RetiredAt.Valid {
		return store.ArtefactVersion{}, store.ErrArtefactRetired
	}
	cur := int(a.CurrentVersion.Int32)
	if expected != nil && cur != *expected {
		return store.ArtefactVersion{}, store.ErrArtefactVersionConflict
	}
	if err := m.discardDraft(id, draft); err != nil {
		return store.ArtefactVersion{}, err
	}
	next := cur + 1
	v.Version = next
	v.CreatedAt = time.Now().UTC()
	m.versions[id] = append(m.versions[id], v)
	a.CurrentVersion = sql.NullInt32{Int32: int32(next), Valid: true}
	if owner != "" {
		a.Owner = owner
	}
	if purpose != "" {
		a.Purpose = purpose
	}
	if active != nil {
		a.Active = *active
	}
	if v.ApprovalID.Valid {
		a.OriginApprovalID = v.ApprovalID
	}
	a.UpdatedAt = v.CreatedAt
	m.artefacts[id] = a
	delete(m.drafts, id)
	return v, nil
}

func (m *memRepo) ArtefactVersion(_ context.Context, orgID string, id uuid.UUID, version int) (store.ArtefactVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return store.ArtefactVersion{}, store.ErrArtefactNotFound
	}
	list := m.versions[id]
	if len(list) == 0 {
		return store.ArtefactVersion{}, store.ErrArtefactNotFound
	}
	if version == 0 {
		return list[len(list)-1], nil
	}
	for _, v := range list {
		if v.Version == version {
			return v, nil
		}
	}
	return store.ArtefactVersion{}, store.ErrArtefactNotFound
}

func (m *memRepo) ArtefactVersions(_ context.Context, orgID string, id uuid.UUID) ([]store.ArtefactVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return nil, nil
	}
	list := slices.Clone(m.versions[id])
	slices.Reverse(list)
	return list, nil
}

// discardDraft applies a publish's draft disposition the way the store's
// transaction does, so the contract the API promises is the one a test sees.
func (m *memRepo) discardDraft(id uuid.UUID, draft store.DraftDisposition) error {
	cur, exists := m.drafts[id]
	if !exists {
		return nil
	}
	switch {
	case draft.Discard && draft.Revision != nil:
		return store.ErrArtefactDraftAmbiguous
	case draft.Discard:
		delete(m.drafts, id)
		return nil
	case draft.Revision == nil:
		return fmt.Errorf("%w at revision %d", store.ErrArtefactDraftExists, cur.Revision)
	case *draft.Revision != cur.Revision:
		return store.ErrArtefactDraftConflict
	}
	delete(m.drafts, id)
	return nil
}

func (m *memRepo) ArtefactDraft(_ context.Context, orgID string, id uuid.UUID) (store.ArtefactDraft, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID || a.RetiredAt.Valid {
		return store.ArtefactDraft{}, store.ErrArtefactNoDraft
	}
	d, ok := m.drafts[id]
	if !ok {
		return store.ArtefactDraft{}, store.ErrArtefactNoDraft
	}
	d.Kind, d.Name = a.Kind, a.Name
	return d, nil
}

func (m *memRepo) ListArtefactDrafts(_ context.Context, orgID, kind string) ([]store.ArtefactDraft, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.ArtefactDraft
	for id, d := range m.drafts {
		a := m.artefacts[id]
		if a.OrgID != orgID || a.RetiredAt.Valid {
			continue
		}
		if kind != "" && a.Kind != kind {
			continue
		}
		d.Kind, d.Name = a.Kind, a.Name
		out = append(out, d)
	}
	return out, nil
}

func (m *memRepo) PutArtefactDraft(_ context.Context, orgID string, id uuid.UUID, body jsontext.Value, updatedBy string, revision int) (store.ArtefactDraft, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return store.ArtefactDraft{}, store.ErrArtefactNotFound
	}
	if a.RetiredAt.Valid {
		return store.ArtefactDraft{}, store.ErrArtefactRetired
	}
	cur, exists := m.drafts[id]
	if revision == 0 {
		if exists {
			return store.ArtefactDraft{}, store.ErrArtefactDraftConflict
		}
		cur = store.ArtefactDraft{
			ArtefactID: id, Kind: a.Kind, Name: a.Name, Body: body,
			BaseVersion: a.CurrentVersion, Revision: 1, UpdatedBy: updatedBy, UpdatedAt: time.Now().UTC(),
		}
	} else {
		if !exists || cur.Revision != revision {
			return store.ArtefactDraft{}, store.ErrArtefactDraftConflict
		}
		cur.Body, cur.Revision, cur.UpdatedBy, cur.UpdatedAt = body, cur.Revision+1, updatedBy, time.Now().UTC()
		cur.Kind, cur.Name = a.Kind, a.Name
	}
	m.drafts[id] = cur
	return cur, nil
}

func (m *memRepo) DeleteArtefactDraft(_ context.Context, orgID string, id uuid.UUID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID || a.RetiredAt.Valid {
		return false, nil
	}
	if _, exists := m.drafts[id]; !exists {
		return false, nil
	}
	delete(m.drafts, id)
	return true, nil
}

func (m *memRepo) SetArtefactDependencies(_ context.Context, orgID string, id uuid.UUID, deps []store.ArtefactDependency) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return store.ErrArtefactNotFound
	}
	if a.RetiredAt.Valid {
		return store.ErrArtefactRetired
	}
	m.dependencies[id] = slices.Clone(deps)
	return nil
}

func (m *memRepo) ArtefactDependencies(_ context.Context, orgID string, id uuid.UUID) ([]store.ArtefactDependency, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return nil, nil
	}
	return slices.Clone(m.dependencies[id]), nil
}

func (m *memRepo) SetArtefactConsumers(_ context.Context, orgID string, id uuid.UUID, consumers []store.ArtefactConsumer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return store.ErrArtefactNotFound
	}
	if a.RetiredAt.Valid {
		return store.ErrArtefactRetired
	}
	m.consumers[id] = slices.Clone(consumers)
	return nil
}

func (m *memRepo) ArtefactConsumers(_ context.Context, orgID string, id uuid.UUID) ([]store.ArtefactConsumer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.artefacts[id]
	if !ok || a.OrgID != orgID {
		return nil, nil
	}
	return slices.Clone(m.consumers[id]), nil
}

type fakeHardRule struct {
	forbidKind string
	reason     string
}

func (f fakeHardRule) Refuses(_ context.Context, a judgement.Action) (by, reason string, refused bool) {
	if f.forbidKind != "" && a.Target.Kind == f.forbidKind {
		return "forbid-kind", f.reason, true
	}
	return "", "", false
}

// TestPublishRequiresOwnerPurposeAndJudgement guards the base rules applied to
// every artefact kind: publishing without an owner or purpose is refused,
// publishing refused by a hard rule is blocked, and an artefact whose consumer
// can run a consequential action requires an approval (R52, R57).
func TestPublishRequiresOwnerPurposeAndJudgement(t *testing.T) {
	approvalID := uuid.New()
	consumerID := uuid.New()

	tests := []struct {
		name      string
		kind      string
		owner     string
		purpose   string
		consumers []Consumer
		approval  *uuid.UUID
		forbid    string
		wantErr   error
	}{
		{name: "missing owner is refused", kind: KindWorkflow, purpose: "triage alerts", wantErr: ErrOwnerRequired},
		{name: "missing purpose is refused", kind: KindTrigger, owner: "alice", wantErr: ErrPurposeRequired},
		{name: "hard rule refuses publish", kind: KindTrigger, owner: "alice", purpose: "match alerts", forbid: KindTrigger, approval: &approvalID, wantErr: ErrPublishRefused},
		{
			name: "consequential consumer without approval is refused",
			kind: KindTrigger, owner: "alice", purpose: "match disk alerts",
			consumers: []Consumer{{ConsumerID: consumerID, ActionClasses: []string{"ssh:reboot:host:prod"}}},
			wantErr:   ErrApprovalRequired,
		},
		{
			name: "consequential consumer with approval succeeds",
			kind: KindTrigger, owner: "alice", purpose: "match disk alerts",
			consumers: []Consumer{{ConsumerID: consumerID, ActionClasses: []string{"ssh:reboot:host:prod"}}},
			approval:  &approvalID,
		},
		{name: "valid owner and purpose succeeds", kind: KindWorkflow, owner: "alice", purpose: "triage disk alerts"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newMemRepo()
			s := newWithRepos(repo, repo, repo)
			s.UseJudge(&PolicyJudge{
				HardRules: []judgement.HardRule{fakeHardRule{forbidKind: tt.forbid, reason: "blocked by policy"}},
				Ceiling: func(_ context.Context, class string) (judgement.Level, bool, error) {
					if class == "ssh:reboot:host:prod" {
						return judgement.ProposeAndWait, true, nil
					}
					return judgement.ActQuietly, true, nil
				},
			})

			created, err := s.Create(t.Context(), CreateRequest{
				OrgID: "default", Kind: tt.kind, Name: "item-" + uuid.NewString()[:6],
				Owner: tt.owner, Purpose: tt.purpose, Active: true,
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if len(tt.consumers) > 0 {
				if err := s.SetConsumers(t.Context(), "default", created.ID, tt.consumers); err != nil {
					t.Fatalf("SetConsumers: %v", err)
				}
			}

			v, err := s.Publish(t.Context(), PublishRequest{
				OrgID: "default", ID: created.ID, Body: jsontext.Value(`{"step":"check"}`),
				AuthorID: "alice", ApprovalID: tt.approval,
			})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Publish err = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil {
				if v.Version != 1 || len(v.Digest) != 32 {
					t.Fatalf("published version = %+v, want v1 with sha256 digest", v)
				}
			}
		})
	}
}

// widgetRow is a throwaway kind table sharing only the artefact's id.
type widgetRow struct {
	ID        uuid.UUID
	Threshold int
}

// widgetKind demonstrates a new artefact kind that owns only its kind table and
// delegates drafts, versions, diffs, reverts and retirement to the base without
// modifying the base.
type widgetKind struct {
	base *Store
	rows map[uuid.UUID]widgetRow
}

func (w *widgetKind) create(ctx context.Context, name, owner, purpose string, threshold int) (uuid.UUID, error) {
	a, err := w.base.Create(ctx, CreateRequest{
		OrgID: "default", Kind: "widget", Name: name, Owner: owner, Purpose: purpose, Active: true,
	})
	if err != nil {
		return uuid.Nil, err
	}
	w.rows[a.ID] = widgetRow{ID: a.ID, Threshold: threshold}
	return a.ID, nil
}

// TestPublishDiscardsOnlyTheDraftItNames guards the loss a publish could cause:
// a draft is somebody's unsaved work, so a publish that names no draft revision
// is refused and the draft survives, a publish that names a stale revision is
// refused, and only a matching revision, or an explicit discard, removes it.
func TestPublishDiscardsOnlyTheDraftItNames(t *testing.T) {
	revision := 2
	stale := 1
	tests := []struct {
		name       string
		request    *int
		discard    bool
		wantErr    error
		wantDraft  bool
		wantStored bool
	}{
		{name: "a draft nobody named", wantErr: ErrDraftExists, wantDraft: true},
		{name: "a draft that changed since it was read", request: &stale, wantErr: ErrDraftConflict, wantDraft: true},
		{name: "the draft it read", request: &revision, wantStored: true},
		{name: "a draft it chose to discard", discard: true, wantStored: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newMemRepo()
			base := newWithRepos(repo, repo, repo)
			id := uuid.New()
			if _, err := base.Ensure(t.Context(), CreateRequest{
				ID: id, OrgID: "default", Kind: KindTrigger, Name: "disk", Owner: "alice", Purpose: "watch the disk", Active: true,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := base.PutDraft(t.Context(), "default", id, jsontext.Value(`{"when":"disk > 80"}`), "alice", 0); err != nil {
				t.Fatal(err)
			}
			if _, err := base.PutDraft(t.Context(), "default", id, jsontext.Value(`{"when":"disk > 90"}`), "bob", 1); err != nil {
				t.Fatal(err)
			}
			_, err := base.Publish(t.Context(), PublishRequest{
				OrgID: "default", ID: id, Body: jsontext.Value(`{"when":"disk > 95"}`), AuthorID: "alice",
				DraftRevision: tt.request, DiscardDraft: tt.discard,
			})
			if tt.request != nil && tt.discard {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("error = %v, want ErrInvalid for naming a draft and discarding whatever there is", err)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			_, draftErr := base.Draft(t.Context(), "default", id)
			if kept := draftErr == nil; kept != tt.wantDraft {
				t.Fatalf("draft kept = %v, want %v", kept, tt.wantDraft)
			}
			if stored := len(repo.versions[id]) == 1; stored != tt.wantStored {
				t.Fatalf("versions stored = %d, want %v", len(repo.versions[id]), tt.wantStored)
			}
		})
	}
}

// TestThrowawayKindGetsVersionsDraftsDiffAndRevertWithoutTouchingBase proves
// that a new kind with only its own kind table gets drafts (with optimistic
// concurrency), publishing, diffing, reverting, dependencies and retirement
// directly from the base store.
func TestThrowawayKindGetsVersionsDraftsDiffAndRevertWithoutTouchingBase(t *testing.T) {
	repo := newMemRepo()
	base := newWithRepos(repo, repo, repo)
	widgets := &widgetKind{base: base, rows: map[uuid.UUID]widgetRow{}}

	id, err := widgets.create(t.Context(), "disk-threshold", "alice", "Watch root volume usage", 80)
	if err != nil {
		t.Fatalf("create widget: %v", err)
	}

	// Draft with optimistic concurrency.
	d1, err := base.PutDraft(t.Context(), "default", id, jsontext.Value(`{"threshold":80}`), "alice", 0)
	if err != nil || d1.Revision != 1 || d1.BaseVersion != 0 {
		t.Fatalf("PutDraft rev 1 = %+v, err=%v", d1, err)
	}
	if _, err := base.PutDraft(t.Context(), "default", id, jsontext.Value(`{"threshold":85}`), "bob", 0); !errors.Is(err, ErrDraftConflict) {
		t.Fatalf("stale PutDraft err = %v, want ErrDraftConflict", err)
	}
	d2, err := base.PutDraft(t.Context(), "default", id, jsontext.Value(`{"threshold":85}`), "alice", 1)
	if err != nil || d2.Revision != 2 {
		t.Fatalf("PutDraft rev 2 = %+v, err=%v", d2, err)
	}

	// Publish v1, naming the draft it publishes (which consumes it), then publish v2.
	v1, err := base.Publish(t.Context(), PublishRequest{
		OrgID: "default", ID: id, Body: d2.Body, AuthorID: "alice", DraftRevision: &d2.Revision,
	})
	if err != nil || v1.Version != 1 {
		t.Fatalf("Publish v1 = %+v, err=%v", v1, err)
	}
	if _, err := base.Draft(t.Context(), "default", id); !errors.Is(err, ErrNoDraft) {
		t.Fatalf("draft after publish err = %v, want ErrNoDraft", err)
	}
	v2, err := base.Publish(t.Context(), PublishRequest{
		OrgID: "default", ID: id, Body: jsontext.Value(`{"threshold":95,"window":"5m"}`), AuthorID: "alice",
	})
	if err != nil || v2.Version != 2 {
		t.Fatalf("Publish v2 = %+v, err=%v", v2, err)
	}

	// Diff v1 -> v2.
	diff, err := base.Diff(t.Context(), "default", id, 1, 2)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if len(diff.Changes) != 2 {
		t.Fatalf("diff changes = %+v, want 2 changes (threshold changed, window added)", diff.Changes)
	}

	// Revert v2 -> v1 produces v3 recording reverted_from = 1 and carrying v1's body.
	v3, err := base.Revert(t.Context(), RevertRequest{
		OrgID: "default", ID: id, TargetVersion: 1, AuthorID: "alice",
	})
	if err != nil {
		t.Fatalf("Revert: %v", err)
	}
	if v3.Version != 3 || v3.RevertedFrom == nil || *v3.RevertedFrom != 1 {
		t.Fatalf("reverted version = %+v, want v3 reverted_from=1", v3)
	}
	var body struct {
		Threshold int `json:"threshold"`
	}
	if err := json.Unmarshal(v3.Body, &body); err != nil || body.Threshold != 85 {
		t.Fatalf("reverted body = %s, want threshold 85", v3.Body)
	}

	// Dependencies round-trip (R58 storage).
	deps := []Dependency{{Kind: "target", Ref: "host-01", Environment: "prod", Owner: "alice"}}
	if err := base.SetDependencies(t.Context(), "default", id, deps); err != nil {
		t.Fatalf("SetDependencies: %v", err)
	}
	gotDeps, err := base.Dependencies(t.Context(), "default", id)
	if err != nil || !slices.Equal(gotDeps, deps) {
		t.Fatalf("Dependencies = %+v, err=%v, want %+v", gotDeps, err, deps)
	}

	// Retire keeps version history while freeing the name for a new widget.
	if err := base.Retire(t.Context(), "default", id); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if _, err := base.Version(t.Context(), "default", id, 3); err != nil {
		t.Fatalf("reading version of retired artefact failed: %v", err)
	}
	if _, err := widgets.create(t.Context(), "disk-threshold", "bob", "Replacement", 90); err != nil {
		t.Fatalf("reusing retired artefact name failed: %v", err)
	}
}
