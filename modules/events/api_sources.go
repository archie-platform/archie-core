package events

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"golang.org/x/net/http/httpguts"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/events/internal/expr"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runs"
)

// registerSourceSettings adds the operations that change one setting of a
// source, and the trigger lifecycle. Approving an unsigned source or a
// trigger has its own grant, so a role that may edit them cannot also approve.
func (m *Module) registerSourceSettings(api huma.API) {
	tags := []string{"Events"}
	op := func(id, method, path, summary string) huma.Operation {
		return huma.Operation{OperationID: id, Method: method, Path: path, Summary: summary, Tags: tags}
	}
	guarded := httpapi.Authorized[governance.Action, governance.ResourceKind]
	httpapi.Register(api, guarded(governance.ActionUpdate, governance.KindSource), op("set-source-label", http.MethodPut, "/api/sources/{id}/label", "Rename a source"), m.setSourceLabel)
	httpapi.Register(api, guarded(governance.ActionUpdate, governance.KindSource), op("set-source-delivery-header", http.MethodPut, "/api/sources/{id}/delivery-header", "Name the header a sender repeats when it retries a delivery"), m.setDeliveryHeader)
	httpapi.Register(api, guarded(governance.ActionUpdate, governance.KindSource), op("set-source-capture", http.MethodPut, "/api/sources/{id}/capture", "Keep or stop keeping the headers and payloads a source receives"), m.setCapture)
	httpapi.Register(api, guarded(governance.ActionUpdate, governance.KindSource), op("set-source-signing", http.MethodPost, "/api/sources/{id}/signing", "Require an HMAC signature, or ask to take unsigned deliveries"), m.setSigning)
	httpapi.Register(api, guarded(governance.ActionApprove, governance.KindSource), op("approve-source-unsigned", http.MethodPost, "/api/sources/{id}/approve-unsigned", "Accept deliveries that carry no signature"), m.approveUnsigned)
	httpapi.Register(api, guarded(governance.ActionReadSecret, governance.KindSecret), op("rotate-source-secret", http.MethodPost, "/api/sources/{id}/secret", "Replace a signed source's secret and return it once"), m.rotateSecret)
	httpapi.Register(api, guarded(governance.ActionDelete, governance.KindSource), op("delete-source", http.MethodDelete, "/api/sources/{id}", "Delete a source"), m.deleteSource)

	httpapi.Register(api, guarded(governance.ActionApprove, governance.KindTrigger), op("approve-trigger", http.MethodPost, "/api/triggers/{id}/approve", "Arm a trigger that waits for approval"), m.approveTrigger)
	httpapi.Register(api, guarded(governance.ActionRead, governance.KindTrigger), op("get-trigger-draft", http.MethodGet, "/api/triggers/{id}/draft", "Get a trigger's unpublished draft"), m.getTriggerDraft)
	httpapi.Register(api, guarded(governance.ActionUpdate, governance.KindTrigger), op("put-trigger-draft", http.MethodPut, "/api/triggers/{id}/draft", "Save a trigger's unpublished draft"), m.putTriggerDraft)
	httpapi.Register(api, guarded(governance.ActionUpdate, governance.KindTrigger), huma.Operation{
		OperationID: "discard-trigger-draft", Method: http.MethodDelete, Path: "/api/triggers/{id}/draft",
		Summary: "Discard a trigger's unpublished draft", Tags: tags, DefaultStatus: http.StatusNoContent,
	}, m.discardTriggerDraft)
	httpapi.Register(api, guarded(governance.ActionRead, governance.KindTrigger), op("dry-run-trigger", http.MethodPost, "/api/triggers/{id}/dry-run", "Dry-run a trigger or its draft against stored events"), m.dryRunTrigger)
	httpapi.Register(api, guarded(governance.ActionUpdate, governance.KindTrigger), op("pause-trigger", http.MethodPost, "/api/triggers/{id}/pause", "Stop a trigger firing"), m.pauseTrigger)
	httpapi.Register(api, guarded(governance.ActionUpdate, governance.KindTrigger), op("resume-trigger", http.MethodPost, "/api/triggers/{id}/resume", "Return a paused trigger to waiting for approval"), m.resumeTrigger)
	httpapi.Register(api, guarded(governance.ActionUpdate, governance.KindTrigger), op("revert-trigger", http.MethodPost, "/api/triggers/{id}/revert", "Publish a new trigger version reverted from an earlier version"), m.revertTrigger)
	httpapi.Register(api, guarded(governance.ActionDelete, governance.KindTrigger), op("delete-trigger", http.MethodDelete, "/api/triggers/{id}", "Delete a trigger"), m.deleteTrigger)
	httpapi.Register(api, guarded(governance.ActionRead, governance.KindTrigger), op("list-trigger-dispatches", http.MethodGet, "/api/triggers/{id}/dispatches", "List the dispatches of a trigger"), m.triggerDispatches)
}

type sourceInput struct {
	ID string `path:"id" format:"uuid"`
}

// sourceID parses the id of a source in a request.
func sourceID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, huma.Error400BadRequest("a source id is a UUID")
	}
	return id, nil
}

// Signing states a source reports: an HMAC signature, a bearer token, or no
// verification, which waits for approval before it takes deliveries.
const (
	signingSigned   = "signed"
	signingToken    = "token"
	signingPending  = "unsigned_pending_approval"
	signingUnsigned = "unsigned"
)

func signingOf(src store.Source) string {
	switch {
	case src.Verification == store.HMAC:
		return signingSigned
	case src.Verification == store.Token:
		return signingToken
	case src.UnsignedApproved:
		return signingUnsigned
	}
	return signingPending
}

// readSource loads a source for a request. A person's source that belongs to
// someone else reads as missing, so its existence isn't disclosed.
func (m *Module) readSource(ctx context.Context, rawID string) (store.Source, error) {
	id, err := sourceID(rawID)
	if err != nil {
		return store.Source{}, err
	}
	src, err := m.reader.Source(ctx, m.orgID, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !src.VisibleTo(caller(ctx))) {
		return src, huma.Error404NotFound("no such source")
	}
	if err != nil {
		return src, huma.Error500InternalServerError("couldn't read the source", err)
	}
	return src, nil
}

// sourceReply reads a source back after a change. secret is a signing secret
// issued by the change, returned once.
func (m *Module) sourceReply(ctx context.Context, id, secret string) (*httpapi.Reply[sourceView], error) {
	src, err := m.readSource(ctx, id)
	if err != nil {
		return nil, err
	}
	view, err := viewOfSource(src)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't read the key fields of "+src.Label, err)
	}
	view.Secret = secret
	return httpapi.OK(view), nil
}

type sourceLabelInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Label string `json:"label" minLength:"1" maxLength:"100" doc:"The name people see, unique among the sources of the same owner"`
	}
}

func (m *Module) setSourceLabel(ctx context.Context, in *sourceLabelInput) (*httpapi.Reply[sourceView], error) {
	src, err := m.readSource(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	label := strings.TrimSpace(in.Body.Label)
	if label == "" {
		return nil, huma.Error400BadRequest("a source needs a label")
	}
	if err := sourceWriteError(m.store.SetLabel(ctx, m.orgID, src.ID, label)); err != nil {
		return nil, err
	}
	return m.sourceReply(ctx, in.ID, "")
}

type deliveryHeaderInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Header string `json:"header" doc:"A header name; empty stops de-duplicating retries by header"`
	}
}

func (m *Module) setDeliveryHeader(ctx context.Context, in *deliveryHeaderInput) (*httpapi.Reply[sourceView], error) {
	header := strings.TrimSpace(in.Body.Header)
	if header != "" {
		if len(header) > 128 || !httpguts.ValidHeaderFieldName(header) {
			return nil, huma.Error400BadRequest("the delivery header must be an HTTP header name")
		}
		header = textproto.CanonicalMIMEHeaderKey(header)
	}
	src, err := m.readSource(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if err := sourceWriteError(m.store.SetDeliveryHeader(ctx, m.orgID, src.ID, header)); err != nil {
		return nil, err
	}
	return m.sourceReply(ctx, in.ID, "")
}

type captureInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Capture bool `json:"capture"`
	}
}

// setCapture turns the keeping of a source's payloads on or off. A trigger
// that maps the source's payload needs the stored payload, so it blocks
// turning capture off.
func (m *Module) setCapture(ctx context.Context, in *captureInput) (*httpapi.Reply[sourceView], error) {
	src, err := m.readSource(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if !in.Body.Capture {
		n, err := m.store.MappedTriggers(ctx, m.orgID, src.ID)
		if err != nil {
			return nil, huma.Error500InternalServerError("couldn't check the triggers of the source", err)
		}
		if n > 0 {
			return nil, huma.Error409Conflict(fmt.Sprintf("%d trigger(s) of this source read its payload through a mapping, which needs it kept", n))
		}
	}
	if err := sourceWriteError(m.store.SetCapture(ctx, m.orgID, src.ID, in.Body.Capture)); err != nil {
		return nil, err
	}
	return m.sourceReply(ctx, in.ID, "")
}

type signingInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Signed bool `json:"signed" doc:"True requires an HMAC signature; false asks to take deliveries without one, which a person must approve"`
	}
}

func (m *Module) setSigning(ctx context.Context, in *signingInput) (*httpapi.Reply[sourceView], error) {
	src, err := m.readSource(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	secret := ""
	if in.Body.Signed {
		if src.HMACHeader == "" {
			return nil, huma.Error409Conflict("set the signature header first: edit the source and choose HMAC signature")
		}
		if len(src.HMACSecretSealed) == 0 {
			if secret, err = m.issueSecret(ctx, src); err != nil {
				return nil, err
			}
		}
	}
	if err := sourceWriteError(m.store.SetSigning(ctx, m.orgID, src.ID, in.Body.Signed)); err != nil {
		return nil, err
	}
	return m.sourceReply(ctx, in.ID, secret)
}

// approveUnsigned accepts that a source takes deliveries with no verification.
func (m *Module) approveUnsigned(ctx context.Context, in *sourceInput) (*httpapi.Reply[sourceView], error) {
	src, err := m.readSource(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	approved, err := m.store.ApproveUnsigned(ctx, m.orgID, src.ID)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't approve the source", err)
	}
	if !approved {
		return nil, huma.Error409Conflict("the source isn't waiting for approval of unsigned deliveries")
	}
	return m.sourceReply(ctx, in.ID, "")
}

func (m *Module) rotateSecret(ctx context.Context, in *sourceInput) (*httpapi.Reply[sourceView], error) {
	src, err := m.readSource(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if src.HMACHeader == "" {
		return nil, huma.Error409Conflict("only a source with an HMAC signature header has a secret")
	}
	secret, err := m.issueSecret(ctx, src)
	if err != nil {
		return nil, err
	}
	return m.sourceReply(ctx, in.ID, secret)
}

// issueSecret generates a signing secret, stores it sealed and returns it.
func (m *Module) issueSecret(ctx context.Context, src store.Source) (string, error) {
	secret, err := newSecret()
	if err != nil {
		return "", huma.Error500InternalServerError("couldn't generate a secret", err)
	}
	sealed, err := m.sealer.Seal(secretLabel(m.orgID, src.ID), []byte(secret))
	if err != nil {
		return "", huma.Error500InternalServerError("couldn't seal the secret", err)
	}
	if err := m.store.SetSecret(ctx, m.orgID, src.ID, sealed); err != nil {
		return "", huma.Error500InternalServerError("couldn't save the secret", err)
	}
	return secret, nil
}

// newSecret returns a 256-bit signing secret in hex.
func newSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate secret: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func sourceWriteError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrNotFound):
		return huma.Error404NotFound("no such source")
	case errors.Is(err, store.ErrLabelTaken):
		return huma.Error409Conflict(err.Error())
	}
	return huma.Error500InternalServerError("couldn't save the source", err)
}

// deleteSource removes a source. A trigger that names it blocks the delete;
// its event types go with it, and the events it stored stay.
func (m *Module) deleteSource(ctx context.Context, in *sourceInput) (*struct{}, error) {
	src, err := m.readSource(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	err = m.store.DeleteSource(ctx, m.orgID, src.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, huma.Error404NotFound("no such source")
	case errors.Is(err, store.ErrInUse):
		return nil, huma.Error409Conflict("the source is still in use: " + strings.TrimPrefix(err.Error(), store.ErrInUse.Error()+": "))
	case err != nil:
		return nil, huma.Error500InternalServerError("couldn't delete the source", err)
	}
	m.wakeListeners()
	return nil, nil
}

type triggerInput struct {
	ID string `path:"id" format:"uuid"`
}

func (m *Module) approveTrigger(ctx context.Context, in *triggerInput) (*httpapi.Reply[triggerView], error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if rec.status() != "pending_approval" {
		return nil, huma.Error409Conflict("the trigger isn't waiting for approval")
	}
	row, body, compiled, groupID, draftRevision, err := m.prepareTriggerApproval(ctx, rec)
	if err != nil {
		return nil, err
	}
	if err := m.syncTriggerArtefactEdges(ctx, row, compiled, groupID); err != nil {
		return nil, huma.Error500InternalServerError("couldn't update trigger dependencies", err)
	}
	approvalID := uuid.New()
	active := true
	if _, err := m.artefacts.Publish(ctx, artefacts.PublishRequest{
		OrgID: m.orgID, ID: rec.artefact.ID, Body: body, AuthorID: caller(ctx),
		ApprovalID: &approvalID, Active: &active,
		// The approver read this draft; a draft written since then is refused
		// rather than published in its place.
		DraftRevision: draftRevision,
	}); err != nil {
		return nil, triggerArtefactHTTPError(err, rec.artefact.Name)
	}
	if err := m.store.UpsertTrigger(ctx, row); err != nil {
		return nil, huma.Error500InternalServerError("couldn't save the trigger", err)
	}
	return m.triggerReply(ctx, rec.artefact.ID)
}

func (m *Module) prepareTriggerApproval(ctx context.Context, rec triggerRecord) (row store.Trigger, body jsontext.Value, compiled []*expr.Program, groupID *uuid.UUID, draftRevision *int, err error) {
	body, err = encodeTriggerBody(rec.row)
	if err != nil {
		return store.Trigger{}, nil, nil, nil, nil, huma.Error500InternalServerError("couldn't encode the trigger", err)
	}
	if d, derr := m.artefacts.Draft(ctx, m.orgID, rec.artefact.ID); derr == nil {
		body, draftRevision = d.Body, &d.Revision
		var tb TriggerBody
		if json.Unmarshal(body, &tb) == nil {
			groupID = tb.GroupID
		}
	}
	row, err = triggerRowFromBody(m.orgID, rec.artefact.ID, body)
	if err != nil {
		return store.Trigger{}, nil, nil, nil, nil, huma.Error500InternalServerError("couldn't decode the trigger", err)
	}
	fields, err := m.mappingFieldsFor(ctx, row.MappingID)
	if err != nil {
		return store.Trigger{}, nil, nil, nil, nil, huma.Error500InternalServerError("couldn't read the mapping", err)
	}
	var specs map[string]runs.InputSpec
	if m.runs != nil && row.WorkflowID != uuid.Nil {
		specs, _ = m.runs.WorkflowInputs(ctx, m.orgID, row.WorkflowID)
	}
	var inputMap map[string]string
	if len(row.Inputs) > 0 && string(row.Inputs) != "null" {
		_ = json.Unmarshal(row.Inputs, &inputMap)
	}
	compiled, err = validateTriggerExpressions(row.When, inputMap, fields, specs)
	if err != nil {
		return store.Trigger{}, nil, nil, nil, nil, err
	}
	return row, body, compiled, groupID, draftRevision, nil
}

func (m *Module) pauseTrigger(ctx context.Context, in *triggerInput) (*httpapi.Reply[triggerView], error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if rec.status() != "armed" {
		return nil, huma.Error409Conflict("only an armed trigger can be paused")
	}
	if err := m.artefacts.SetActive(ctx, m.orgID, rec.artefact.ID, false); err != nil {
		return nil, triggerArtefactHTTPError(err, rec.artefact.Name)
	}
	return m.triggerReply(ctx, rec.artefact.ID)
}

// resumeTrigger returns a paused trigger to waiting for approval, so a person
// approves it again before it fires.
func (m *Module) resumeTrigger(ctx context.Context, in *triggerInput) (*httpapi.Reply[triggerView], error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if rec.status() != "paused" {
		return nil, huma.Error409Conflict("only a paused trigger can be resumed")
	}
	body, err := encodeTriggerBody(rec.row)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't encode the trigger", err)
	}
	if err := m.putDraftOver(ctx, rec.artefact.ID, body, caller(ctx)); err != nil {
		return nil, triggerArtefactHTTPError(err, rec.artefact.Name)
	}
	return m.triggerReply(ctx, rec.artefact.ID)
}

type revertTriggerInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Version         int  `json:"version" minimum:"1" doc:"The past version whose body to publish as the next version"`
		ExpectedVersion *int `json:"expected_version,omitzero" minimum:"1"`
	}
}

func (m *Module) revertTrigger(ctx context.Context, in *revertTriggerInput) (*httpapi.Reply[triggerView], error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	reverted, err := m.RevertTrigger(ctx, rec.artefact.ID, in.Body.Version, caller(ctx), nil, in.Body.ExpectedVersion)
	if err != nil {
		return nil, triggerArtefactHTTPError(err, rec.artefact.Name)
	}
	view, err := m.viewOfTrigger(ctx, reverted)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't read the trigger", err)
	}
	return httpapi.OK(view), nil
}

func (m *Module) triggerReply(ctx context.Context, id uuid.UUID) (*httpapi.Reply[triggerView], error) {
	rec, err := m.loadTriggerRecord(ctx, id)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't read the trigger", err)
	}
	view, err := m.viewOfTrigger(ctx, rec)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't read the trigger", err)
	}
	return httpapi.OK(view), nil
}

// deleteTrigger retires a trigger. It cascades to nothing: the runs it already
// started continue, and the dispatch records that link them to their events
// still name the trigger. Its name is free for a new trigger.
func (m *Module) deleteTrigger(ctx context.Context, in *triggerInput) (*struct{}, error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if err := m.artefacts.Retire(ctx, m.orgID, rec.artefact.ID); err != nil {
		return nil, triggerArtefactHTTPError(err, rec.artefact.Name)
	}
	err = m.store.ClearTriggerRefs(ctx, m.orgID, rec.artefact.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, huma.Error500InternalServerError("couldn't delete the trigger", err)
	}
	return nil, nil
}

type triggerDraftView struct {
	ArtefactID  uuid.UUID   `json:"artefact_id"`
	Name        string      `json:"name"`
	Body        TriggerBody `json:"body"`
	BaseVersion int         `json:"base_version"`
	Revision    int         `json:"revision"`
	UpdatedBy   string      `json:"updated_by"`
	UpdatedAt   time.Time   `json:"updated_at"`
}

func (m *Module) getTriggerDraft(ctx context.Context, in *triggerInput) (*httpapi.Reply[triggerDraftView], error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	d, err := m.artefacts.Draft(ctx, m.orgID, rec.artefact.ID)
	if err != nil {
		return nil, triggerArtefactHTTPError(err, rec.artefact.Name)
	}
	tb, err := decodeDraftBody[TriggerBody](d, "trigger")
	if err != nil {
		return nil, err
	}
	return httpapi.OK(triggerDraftView{
		ArtefactID: d.ArtefactID, Name: d.Name, Body: tb,
		BaseVersion: d.BaseVersion, Revision: d.Revision, UpdatedBy: d.UpdatedBy, UpdatedAt: d.UpdatedAt,
	}), nil
}

type putTriggerDraftInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Revision          int               `json:"revision" minimum:"0" doc:"Latest draft revision seen, 0 when creating a new draft"`
		Owner             string            `json:"owner,omitzero"`
		Purpose           string            `json:"purpose,omitzero"`
		SourceID          string            `json:"source_id,omitzero" format:"uuid"`
		DeclaredEventType string            `json:"declared_event_type,omitzero"`
		Filter            map[string]string `json:"filter,omitzero"`
		When              string            `json:"when,omitzero"`
		Inputs            map[string]string `json:"inputs,omitzero"`
		Within            string            `json:"within,omitzero"`
		WorkflowID        string            `json:"workflow_id" format:"uuid"`
		EventTypeID       string            `json:"event_type_id,omitzero" format:"uuid"`
		MappingID         string            `json:"mapping_id,omitzero" format:"uuid"`
		EndCondition      jsontext.Value    `json:"end_condition,omitzero"`
		ReviewAt          *time.Time        `json:"review_at,omitzero"`
	}
}

func (m *Module) putTriggerDraft(ctx context.Context, in *putTriggerDraftInput) (*httpapi.Reply[triggerDraftView], error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	req := triggerWriteBody{
		Name: rec.artefact.Name, Owner: in.Body.Owner, Purpose: in.Body.Purpose,
		SourceID: in.Body.SourceID, DeclaredEventType: in.Body.DeclaredEventType,
		Filter: in.Body.Filter, When: in.Body.When, Inputs: in.Body.Inputs, Within: in.Body.Within,
		WorkflowID: in.Body.WorkflowID, EventTypeID: in.Body.EventTypeID, MappingID: in.Body.MappingID,
		EndCondition: in.Body.EndCondition, ReviewAt: in.Body.ReviewAt,
	}
	t, compiled, err := m.triggerOf(ctx, rec.artefact.ID, req)
	if err != nil {
		return nil, err
	}
	if err := m.updateTriggerMeta(ctx, rec.artefact, req); err != nil {
		return nil, triggerArtefactHTTPError(err, rec.artefact.Name)
	}
	if err := m.syncTriggerArtefactEdges(ctx, t, compiled, nil); err != nil {
		return nil, huma.Error500InternalServerError("couldn't update trigger dependencies", err)
	}
	raw, err := encodeTriggerBody(t)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't encode the trigger draft", err)
	}
	d, err := m.artefacts.PutDraft(ctx, m.orgID, rec.artefact.ID, raw, caller(ctx), in.Body.Revision)
	if err != nil {
		return nil, triggerArtefactHTTPError(err, rec.artefact.Name)
	}
	tb, err := decodeDraftBody[TriggerBody](d, "trigger")
	if err != nil {
		return nil, err
	}
	return httpapi.OK(triggerDraftView{
		ArtefactID: d.ArtefactID, Name: d.Name, Body: tb,
		BaseVersion: d.BaseVersion, Revision: d.Revision, UpdatedBy: d.UpdatedBy, UpdatedAt: d.UpdatedAt,
	}), nil
}

func (m *Module) discardTriggerDraft(ctx context.Context, in *triggerInput) (*struct{}, error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	had, err := m.artefacts.DeleteDraft(ctx, m.orgID, rec.artefact.ID)
	if err != nil {
		return nil, triggerArtefactHTTPError(err, rec.artefact.Name)
	}
	if !had {
		return nil, huma.Error404NotFound("the trigger has no draft")
	}
	return &struct{}{}, nil
}

type dryRunOverrideBody struct {
	When   *string           `json:"when,omitzero"`
	Filter map[string]string `json:"filter,omitzero"`
	Inputs map[string]string `json:"inputs,omitzero"`
	Limit  int               `query:"-" json:"limit,omitzero" minimum:"1" maximum:"500"`
}

type dryRunTriggerInput struct {
	ID   string `path:"id" format:"uuid"`
	Body *dryRunOverrideBody
}

type previewTriggerInput struct {
	Body struct {
		SourceID          string            `json:"source_id,omitzero" format:"uuid"`
		DeclaredEventType string            `json:"declared_event_type,omitzero"`
		EventTypeID       string            `json:"event_type_id,omitzero" format:"uuid"`
		MappingID         string            `json:"mapping_id,omitzero" format:"uuid"`
		WorkflowID        string            `json:"workflow_id,omitzero" format:"uuid"`
		Filter            map[string]string `json:"filter,omitzero"`
		When              string            `json:"when,omitzero"`
		Inputs            map[string]string `json:"inputs,omitzero"`
		Limit             int               `json:"limit,omitzero" minimum:"1" maximum:"500"`
	}
}

func (m *Module) dryRunTrigger(ctx context.Context, in *dryRunTriggerInput) (*httpapi.Reply[DryRunPreview], error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	row := rec.row
	if rec.hasDraft {
		if d, derr := m.artefacts.Draft(ctx, m.orgID, rec.artefact.ID); derr == nil {
			if draftRow, rerr := triggerRowFromBody(m.orgID, rec.artefact.ID, d.Body); rerr == nil {
				row = draftRow
			}
		}
	}
	limit := 50
	row, limit, err = applyDryRunOverrides(row, in.Body, limit)
	if err != nil {
		return nil, err
	}
	preview, err := m.dryRunRow(ctx, row, limit)
	if err != nil {
		return nil, err
	}
	return httpapi.OK(preview), nil
}

func applyDryRunOverrides(row store.Trigger, body *dryRunOverrideBody, defaultLimit int) (store.Trigger, int, error) {
	if body == nil {
		return row, defaultLimit, nil
	}
	if body.When != nil {
		row.When = *body.When
	}
	if body.Filter != nil {
		rawFilter, err := json.Marshal(body.Filter)
		if err != nil {
			return row, defaultLimit, huma.Error400BadRequest(err.Error())
		}
		row.Filter = rawFilter
	}
	if body.Inputs != nil {
		rawInputs, err := json.Marshal(body.Inputs)
		if err != nil {
			return row, defaultLimit, huma.Error400BadRequest(err.Error())
		}
		row.Inputs = rawInputs
	}
	if body.Limit > 0 {
		defaultLimit = body.Limit
	}
	return row, defaultLimit, nil
}

func (m *Module) previewTrigger(ctx context.Context, in *previewTriggerInput) (*httpapi.Reply[DryRunPreview], error) {
	b := in.Body
	sourceID, err := m.previewSource(ctx, b.SourceID)
	if err != nil {
		return nil, err
	}
	typeID, mappingID, err := m.checkBinding(ctx, sourceID, b.EventTypeID, b.MappingID)
	if err != nil {
		return nil, err
	}
	workflowID, err := m.previewWorkflow(ctx, b.WorkflowID, b.Inputs)
	if err != nil {
		return nil, err
	}
	filter, inputs, err := marshalTriggerJSON(b.Filter, b.Inputs)
	if err != nil {
		return nil, err
	}
	preview, err := m.dryRunRow(ctx, store.Trigger{
		OrgID: m.orgID, SourceID: sourceID, DeclaredEventType: b.DeclaredEventType,
		Filter: filter, When: strings.TrimSpace(b.When), Inputs: inputs,
		WorkflowID: workflowID, EventTypeID: typeID, MappingID: mappingID,
	}, b.Limit)
	if err != nil {
		return nil, err
	}
	return httpapi.OK(preview), nil
}

func (m *Module) previewSource(ctx context.Context, raw string) (uuid.NullUUID, error) {
	if raw == "" {
		return uuid.NullUUID{}, nil
	}
	return m.triggerSource(ctx, raw)
}

func (m *Module) previewWorkflow(ctx context.Context, raw string, inputs map[string]string) (uuid.UUID, error) {
	if raw == "" {
		return uuid.Nil, nil
	}
	workflowID, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, huma.Error400BadRequest("a workflow id is a UUID")
	}
	if m.runs == nil {
		return workflowID, nil
	}
	err = m.runs.CheckTriggerWithInputs(ctx, m.orgID, workflowID, slices.Collect(maps.Keys(inputs))...)
	if refused, ok := errors.AsType[*runs.InvalidError](err); ok {
		return uuid.Nil, huma.Error400BadRequest(refused.Problems[0].Message, &huma.ErrorDetail{Location: "body.workflow_id", Message: refused.Problems[0].Message})
	}
	if err != nil {
		return uuid.Nil, huma.Error500InternalServerError("couldn't check the workflow", err)
	}
	return workflowID, nil
}

type triggerDispatchesInput struct {
	ID    string `path:"id" format:"uuid"`
	Limit int    `query:"limit" minimum:"1" maximum:"200" default:"50"`
}

func (m *Module) triggerDispatches(ctx context.Context, in *triggerDispatchesInput) (*httpapi.Reply[[]dispatchView], error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	rows, err := m.store.DispatchesOf(ctx, m.orgID, rec.artefact.ID, in.Limit)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't list the runs of the trigger", err)
	}
	out := make([]dispatchView, 0, len(rows))
	for _, r := range rows {
		out = append(out, dispatchView{EventID: r.EventID, RunID: runIDOf(r.RunID), Outcome: r.Outcome, Reason: r.Reason, TriggerID: rec.artefact.ID, Trigger: rec.artefact.Name, CreatedAt: r.CreatedAt})
	}
	return httpapi.OK(out), nil
}
