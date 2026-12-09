package runs

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// WorkflowBody is the versioned JSON payload stored in proposals.artefact_versions
// and proposals.artefact_drafts for a workflow artefact.
type WorkflowBody struct {
	Script string      `json:"script"`
	Calls  store.Calls `json:"calls,omitzero"`
}

// WorkflowMeta carries the artefact metadata recorded when creating or
// publishing a workflow.
type WorkflowMeta struct {
	Owner      string
	Purpose    string
	ApprovalID *uuid.UUID
	// DraftRevision discards the workflow's draft only while it is still at
	// that revision, so a draft written after the editor read it is not lost.
	DraftRevision *int
	// DiscardDraft discards whatever draft the workflow has, for a caller that
	// decided the draft is superseded.
	DiscardDraft bool
}

// workflowStore adapts the runs schema's kind table (runs.workflows) together
// with the proposals module's shared artefacts store.
type workflowStore struct {
	*store.Store
	art *artefacts.Store
}

func newWorkflowStore(db *store.Store, art *artefacts.Store) *workflowStore {
	return &workflowStore{Store: db, art: art}
}

func (w *workflowStore) requireArt() error {
	if w == nil || w.art == nil {
		return errors.New("artefacts store is not configured")
	}
	return nil
}

func mapArtefactErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, artefacts.ErrNotFound), errors.Is(err, artefacts.ErrRetired):
		return store.ErrNoWorkflow
	case errors.Is(err, artefacts.ErrNameTaken):
		return store.ErrNameTaken
	case errors.Is(err, artefacts.ErrVersionConflict):
		return store.ErrVersionConflict
	case errors.Is(err, artefacts.ErrDraftConflict):
		return store.ErrDraftConflict
	case errors.Is(err, artefacts.ErrNoDraft):
		return store.ErrNoDraft
	case errors.Is(err, artefacts.ErrDraftExists):
		return ErrDraftExists
	}
	return err
}

func identityOf(a artefacts.Artefact) store.Identity {
	return store.Identity{
		ID:       a.ID,
		Name:     a.Name,
		Owner:    a.Owner,
		Purpose:  a.Purpose,
		Disabled: !a.Active,
		Deleted:  a.RetiredAt != nil,
	}
}

func decodeWorkflowBody(raw []byte) (WorkflowBody, error) {
	var b WorkflowBody
	if len(raw) == 0 {
		return b, nil
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return WorkflowBody{}, fmt.Errorf("decode workflow artefact body: %w", err)
	}
	if b.Calls == nil {
		b.Calls = store.Calls{}
	}
	return b, nil
}

func encodeWorkflowBody(script string, calls store.Calls) ([]byte, error) {
	if calls == nil {
		calls = store.Calls{}
	}
	raw, err := json.Marshal(WorkflowBody{Script: script, Calls: calls})
	if err != nil {
		return nil, fmt.Errorf("encode workflow artefact body: %w", err)
	}
	return raw, nil
}

func (w *workflowStore) CreateWorkflow(ctx context.Context, orgID, name, owner, purpose string) (uuid.UUID, error) {
	if err := w.requireArt(); err != nil {
		return uuid.Nil, err
	}
	id := uuid.New()
	if _, err := w.art.Create(ctx, artefacts.CreateRequest{
		ID:      id,
		OrgID:   orgID,
		Kind:    artefacts.KindWorkflow,
		Name:    name,
		Owner:   owner,
		Purpose: purpose,
		Active:  true,
	}); err != nil {
		return uuid.Nil, mapArtefactErr(err)
	}
	if w.Store != nil {
		if err := w.EnsureWorkflowRow(ctx, orgID, id); err != nil {
			_ = w.art.Retire(ctx, orgID, id)
			return uuid.Nil, err
		}
	}
	return id, nil
}

func (w *workflowStore) EnsureWorkflow(ctx context.Context, orgID string, id uuid.UUID, name, owner, purpose string) error {
	if err := w.requireArt(); err != nil {
		return err
	}
	if _, err := w.art.Ensure(ctx, artefacts.CreateRequest{
		ID:      id,
		OrgID:   orgID,
		Kind:    artefacts.KindWorkflow,
		Name:    name,
		Owner:   owner,
		Purpose: purpose,
		Active:  true,
	}); err != nil {
		return mapArtefactErr(err)
	}
	if w.Store != nil {
		return w.EnsureWorkflowRow(ctx, orgID, id)
	}
	return nil
}

func (w *workflowStore) Rename(ctx context.Context, orgID string, id uuid.UUID, name string) error {
	if err := w.requireArt(); err != nil {
		return err
	}
	return mapArtefactErr(w.art.Rename(ctx, orgID, id, name))
}

func (w *workflowStore) Identity(ctx context.Context, orgID string, id uuid.UUID) (store.Identity, error) {
	if err := w.requireArt(); err != nil {
		return store.Identity{}, err
	}
	a, err := w.art.Get(ctx, orgID, id)
	if err != nil {
		return store.Identity{}, mapArtefactErr(err)
	}
	if a.Kind != artefacts.KindWorkflow {
		return store.Identity{}, store.ErrNoWorkflow
	}
	return identityOf(a), nil
}

func (w *workflowStore) Named(ctx context.Context, orgID, name string) (store.Identity, error) {
	if err := w.requireArt(); err != nil {
		return store.Identity{}, err
	}
	a, err := w.art.ByName(ctx, orgID, artefacts.KindWorkflow, name)
	if err != nil {
		return store.Identity{}, mapArtefactErr(err)
	}
	return identityOf(a), nil
}

func (w *workflowStore) Workflow(ctx context.Context, orgID string, id uuid.UUID, version int) (store.Workflow, error) {
	if err := w.requireArt(); err != nil {
		return store.Workflow{}, err
	}
	a, err := w.art.Get(ctx, orgID, id)
	if err != nil {
		return store.Workflow{}, mapArtefactErr(err)
	}
	if a.Kind != artefacts.KindWorkflow {
		return store.Workflow{}, store.ErrNoWorkflow
	}
	v, err := w.art.Version(ctx, orgID, id, version)
	if err != nil {
		return store.Workflow{}, mapArtefactErr(err)
	}
	body, err := decodeWorkflowBody(v.Body)
	if err != nil {
		return store.Workflow{}, err
	}
	return store.Workflow{
		Identity:  identityOf(a),
		Version:   v.Version,
		Body:      body.Script,
		Calls:     body.Calls,
		CreatedBy: v.AuthorID,
		CreatedAt: v.CreatedAt,
	}, nil
}

func (w *workflowStore) Workflows(ctx context.Context, orgID string) ([]store.Workflow, error) {
	if err := w.requireArt(); err != nil {
		return nil, err
	}
	list, err := w.art.List(ctx, artefacts.ListFilter{OrgID: orgID, Kind: artefacts.KindWorkflow})
	if err != nil {
		return nil, err
	}
	out := make([]store.Workflow, 0, len(list))
	for _, a := range list {
		if a.CurrentVersion == 0 {
			continue
		}
		v, err := w.art.Version(ctx, orgID, a.ID, a.CurrentVersion)
		if errors.Is(err, artefacts.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		body, err := decodeWorkflowBody(v.Body)
		if err != nil {
			return nil, err
		}
		out = append(out, store.Workflow{
			Identity:  identityOf(a),
			Version:   v.Version,
			Body:      body.Script,
			Calls:     body.Calls,
			CreatedBy: v.AuthorID,
			CreatedAt: v.CreatedAt,
		})
	}
	return out, nil
}

func (w *workflowStore) AddWorkflow(ctx context.Context, orgID string, id uuid.UUID, body string, calls store.Calls, by string, expected *int) (store.Workflow, error) {
	return w.AddWorkflowMeta(ctx, orgID, id, body, calls, by, WorkflowMeta{}, expected)
}

func (w *workflowStore) AddWorkflowMeta(ctx context.Context, orgID string, id uuid.UUID, body string, calls store.Calls, by string, meta WorkflowMeta, expected *int) (store.Workflow, error) {
	if err := w.requireArt(); err != nil {
		return store.Workflow{}, err
	}
	raw, err := encodeWorkflowBody(body, calls)
	if err != nil {
		return store.Workflow{}, err
	}
	v, err := w.art.Publish(ctx, artefacts.PublishRequest{
		OrgID:           orgID,
		ID:              id,
		Body:            raw,
		AuthorID:        by,
		ApprovalID:      meta.ApprovalID,
		ExpectedVersion: expected,
		Owner:           meta.Owner,
		Purpose:         meta.Purpose,
		DraftRevision:   meta.DraftRevision,
		DiscardDraft:    meta.DiscardDraft,
	})
	if err != nil {
		return store.Workflow{}, mapArtefactErr(err)
	}
	return w.Workflow(ctx, orgID, id, v.Version)
}

func (w *workflowStore) RevertWorkflow(ctx context.Context, orgID string, id uuid.UUID, targetVersion int, by string, approvalID *uuid.UUID, expected *int) (store.Workflow, error) {
	if err := w.requireArt(); err != nil {
		return store.Workflow{}, err
	}
	v, err := w.art.Revert(ctx, artefacts.RevertRequest{
		OrgID:           orgID,
		ID:              id,
		TargetVersion:   targetVersion,
		AuthorID:        by,
		ApprovalID:      approvalID,
		ExpectedVersion: expected,
	})
	if err != nil {
		return store.Workflow{}, mapArtefactErr(err)
	}
	return w.Workflow(ctx, orgID, id, v.Version)
}

func (w *workflowStore) SetEnabled(ctx context.Context, orgID string, id uuid.UUID, enabled bool) error {
	if err := w.requireArt(); err != nil {
		return err
	}
	return mapArtefactErr(w.art.SetActive(ctx, orgID, id, enabled))
}

func (w *workflowStore) DeleteWorkflow(ctx context.Context, orgID string, id uuid.UUID) error {
	if err := w.requireArt(); err != nil {
		return err
	}
	return mapArtefactErr(w.art.Retire(ctx, orgID, id))
}

func (w *workflowStore) Draft(ctx context.Context, orgID string, id uuid.UUID) (store.Draft, error) {
	if err := w.requireArt(); err != nil {
		return store.Draft{}, err
	}
	d, err := w.art.Draft(ctx, orgID, id)
	if err != nil {
		return store.Draft{}, mapArtefactErr(err)
	}
	body, err := decodeWorkflowBody(d.Body)
	if err != nil {
		return store.Draft{}, err
	}
	return store.Draft{
		WorkflowID:  d.ArtefactID,
		Name:        d.Name,
		Body:        body.Script,
		BaseVersion: d.BaseVersion,
		Revision:    d.Revision,
		UpdatedBy:   d.UpdatedBy,
		UpdatedAt:   d.UpdatedAt,
	}, nil
}

func (w *workflowStore) Drafts(ctx context.Context, orgID string) ([]store.Draft, error) {
	if err := w.requireArt(); err != nil {
		return nil, err
	}
	list, err := w.art.Drafts(ctx, orgID, artefacts.KindWorkflow)
	if err != nil {
		return nil, err
	}
	out := make([]store.Draft, 0, len(list))
	for _, d := range list {
		body, err := decodeWorkflowBody(d.Body)
		if err != nil {
			return nil, err
		}
		out = append(out, store.Draft{
			WorkflowID:  d.ArtefactID,
			Name:        d.Name,
			Body:        body.Script,
			BaseVersion: d.BaseVersion,
			Revision:    d.Revision,
			UpdatedBy:   d.UpdatedBy,
			UpdatedAt:   d.UpdatedAt,
		})
	}
	return out, nil
}

func (w *workflowStore) PutDraft(ctx context.Context, orgID string, id uuid.UUID, body, by string, revision int) (store.Draft, error) {
	if err := w.requireArt(); err != nil {
		return store.Draft{}, err
	}
	raw, err := encodeWorkflowBody(body, nil)
	if err != nil {
		return store.Draft{}, err
	}
	d, err := w.art.PutDraft(ctx, orgID, id, raw, by, revision)
	if err != nil {
		return store.Draft{}, mapArtefactErr(err)
	}
	return store.Draft{
		WorkflowID:  d.ArtefactID,
		Name:        d.Name,
		Body:        body,
		BaseVersion: d.BaseVersion,
		Revision:    d.Revision,
		UpdatedBy:   d.UpdatedBy,
		UpdatedAt:   d.UpdatedAt,
	}, nil
}

func (w *workflowStore) DeleteDraft(ctx context.Context, orgID string, id uuid.UUID) (bool, error) {
	if err := w.requireArt(); err != nil {
		return false, err
	}
	had, err := w.art.DeleteDraft(ctx, orgID, id)
	return had, mapArtefactErr(err)
}

func (w *workflowStore) Stats(ctx context.Context, orgID string) ([]store.Stats, error) {
	if err := w.requireArt(); err != nil {
		return nil, err
	}
	rows, err := w.RunStats(ctx, orgID)
	if err != nil {
		return nil, err
	}
	live, err := w.art.List(ctx, artefacts.ListFilter{OrgID: orgID, Kind: artefacts.KindWorkflow})
	if err != nil {
		return nil, err
	}
	names := make(map[uuid.UUID]string, len(live))
	for _, a := range live {
		names[a.ID] = a.Name
	}
	out := make([]store.Stats, 0, len(rows))
	for _, r := range rows {
		name, ok := names[r.WorkflowID]
		if !ok {
			continue
		}
		r.Workflow = name
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b store.Stats) int { return cmp.Compare(a.Workflow, b.Workflow) })
	return out, nil
}

func (w *workflowStore) WorkflowNames(ctx context.Context, orgID string) (map[uuid.UUID]string, error) {
	if w == nil || w.art == nil {
		return map[uuid.UUID]string{}, nil
	}
	list, err := w.art.List(ctx, artefacts.ListFilter{OrgID: orgID, Kind: artefacts.KindWorkflow, IncludeRetired: true})
	if err != nil {
		return nil, err
	}
	names := make(map[uuid.UUID]string, len(list))
	for _, a := range list {
		names[a.ID] = a.Name
	}
	return names, nil
}

// ActiveRuns delegates to the runs store, returning 0 when no SQL store is
// attached (for pure artefact unit tests).
func (w *workflowStore) ActiveRuns(ctx context.Context, orgID string, id uuid.UUID) (int, error) {
	if w.Store == nil {
		return 0, nil
	}
	return w.Store.ActiveRuns(ctx, orgID, id)
}
