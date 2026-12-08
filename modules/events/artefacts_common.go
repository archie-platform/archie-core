package events

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
)

type artefactWriteMeta struct {
	Name            string
	Owner           string
	Purpose         string
	EndCondition    jsontext.Value
	ReviewAt        *time.Time
	Pending         bool
	Active          bool
	ExpectedVersion *int
	// DraftRevision discards the artefact's draft only while it is still at
	// that revision, so a draft written after the caller read it survives.
	DraftRevision *int
	// DiscardDraft discards whatever draft there is, for a caller that decided
	// the draft is superseded.
	DiscardDraft bool
}

func makeWriteMeta(name, owner, purpose string, endCondition jsontext.Value, reviewAt *time.Time, disabled, pending bool, expected, draftRevision *int, discardDraft bool) artefactWriteMeta {
	return artefactWriteMeta{
		Name:            name,
		Owner:           owner,
		Purpose:         purpose,
		EndCondition:    endCondition,
		ReviewAt:        reviewAt,
		Pending:         pending,
		Active:          !disabled && !pending,
		ExpectedVersion: expected,
		DraftRevision:   draftRevision,
		DiscardDraft:    discardDraft,
	}
}

func (m *Module) persistArtefactKind(
	ctx context.Context,
	existing *artefacts.Artefact,
	id uuid.UUID,
	kind string,
	meta artefactWriteMeta,
	body jsontext.Value,
	syncEdges func() error,
	upsert func() error,
) error {
	by := caller(ctx)
	if existing == nil {
		if _, err := m.artefacts.Create(ctx, artefacts.CreateRequest{
			ID: id, OrgID: m.orgID, Kind: kind, Name: meta.Name,
			Owner: meta.Owner, Purpose: meta.Purpose, Active: meta.Active,
			EndCondition: meta.EndCondition, ReviewAt: meta.ReviewAt,
		}); err != nil {
			return err
		}
		if err := syncEdges(); err != nil {
			_ = m.artefacts.Retire(ctx, m.orgID, id)
			return err
		}
		if err := m.finishArtefactKindWrite(ctx, id, body, by, meta, upsert); err != nil {
			_ = m.artefacts.Retire(ctx, m.orgID, id)
			return err
		}
		return nil
	}
	if err := m.updateArtefactKindMeta(ctx, *existing, meta); err != nil {
		return err
	}
	if err := syncEdges(); err != nil {
		return err
	}
	return m.finishArtefactKindWrite(ctx, id, body, by, meta, upsert)
}

func (m *Module) updateArtefactKindMeta(ctx context.Context, cur artefacts.Artefact, meta artefactWriteMeta) error {
	var u artefacts.MetaUpdate
	changed := false
	if meta.Name != cur.Name {
		u.Name, changed = &meta.Name, true
	}
	if meta.Owner != "" && meta.Owner != cur.Owner {
		u.Owner, changed = &meta.Owner, true
	}
	if meta.Purpose != "" && meta.Purpose != cur.Purpose {
		u.Purpose, changed = &meta.Purpose, true
	}
	if len(meta.EndCondition) > 0 {
		ec := meta.EndCondition
		u.EndCondition, changed = &ec, true
	}
	if meta.ReviewAt != nil {
		u.ReviewAt, changed = meta.ReviewAt, true
	}
	if !changed {
		return nil
	}
	_, err := m.artefacts.UpdateMeta(ctx, m.orgID, cur.ID, u)
	return err
}

func (m *Module) finishArtefactKindWrite(
	ctx context.Context,
	id uuid.UUID,
	body jsontext.Value,
	by string,
	meta artefactWriteMeta,
	upsert func() error,
) error {
	if meta.Pending {
		if err := m.putDraftOver(ctx, id, body, by); err != nil {
			return err
		}
		if err := m.artefacts.SetActive(ctx, m.orgID, id, false); err != nil {
			return err
		}
		return upsert()
	}
	active := meta.Active
	if _, err := m.artefacts.Publish(ctx, artefacts.PublishRequest{
		OrgID: m.orgID, ID: id, Body: body, AuthorID: by,
		ExpectedVersion: meta.ExpectedVersion, Owner: meta.Owner, Purpose: meta.Purpose, Active: &active,
		DraftRevision: meta.DraftRevision, DiscardDraft: meta.DiscardDraft,
	}); err != nil {
		return err
	}
	return upsert()
}

func loadArtefactKind[Row any](
	ctx context.Context,
	m *Module,
	kind string,
	id uuid.UUID,
	readRow func(context.Context, string, uuid.UUID) (Row, error),
	fromBody func(string, uuid.UUID, jsontext.Value) (Row, error),
) (artefacts.Artefact, Row, bool, error) {
	var zero Row
	if err := m.requireArtefacts(); err != nil {
		return artefacts.Artefact{}, zero, false, err
	}
	a, err := m.artefacts.Get(ctx, m.orgID, id)
	if err != nil {
		return artefacts.Artefact{}, zero, false, err
	}
	if a.Kind != kind || a.RetiredAt != nil {
		return artefacts.Artefact{}, zero, false, artefacts.ErrNotFound
	}
	draft, derr := m.artefacts.Draft(ctx, m.orgID, id)
	hasDraft := derr == nil
	if derr != nil && !errors.Is(derr, artefacts.ErrNoDraft) {
		return artefacts.Artefact{}, zero, false, derr
	}
	row, err := readRow(ctx, m.orgID, id)
	if errors.Is(err, store.ErrNotFound) && hasDraft {
		row, err = fromBody(m.orgID, id, draft.Body)
	}
	if err != nil {
		return artefacts.Artefact{}, zero, false, err
	}
	return a, row, hasDraft, nil
}

func decodeDraftBody[Body any](d artefacts.Draft, label string) (Body, error) {
	var body Body
	if err := json.Unmarshal(d.Body, &body); err != nil {
		return body, huma.Error500InternalServerError("couldn't decode the "+label+" draft", err)
	}
	return body, nil
}
