package events

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"golang.org/x/net/http/httpguts"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
)

// registerSourceSettings adds the operations that change one setting of a
// source, and the trigger lifecycle. Approving an unsigned source or a
// trigger has its own grant, so a role that may edit them cannot also approve.
func (m *Module) registerSourceSettings(api huma.API) {
	tags := []string{"Events"}
	op := func(id, method, path, summary string) huma.Operation {
		return huma.Operation{OperationID: id, Method: method, Path: path, Summary: summary, Tags: tags}
	}
	admin := httpapi.AdminAuthorized[governance.Action, governance.ResourceKind]
	httpapi.Register(api, admin(governance.ActionUpdate, governance.KindSource), op("set-source-label", http.MethodPut, "/api/sources/{id}/label", "Rename a source"), m.setSourceLabel)
	httpapi.Register(api, admin(governance.ActionUpdate, governance.KindSource), op("set-source-delivery-header", http.MethodPut, "/api/sources/{id}/delivery-header", "Name the header a sender repeats when it retries a delivery"), m.setDeliveryHeader)
	httpapi.Register(api, admin(governance.ActionUpdate, governance.KindSource), op("set-source-capture", http.MethodPut, "/api/sources/{id}/capture", "Keep or stop keeping the headers and payloads a source receives"), m.setCapture)
	httpapi.Register(api, admin(governance.ActionUpdate, governance.KindSource), op("set-source-signing", http.MethodPost, "/api/sources/{id}/signing", "Require an HMAC signature, or ask to take unsigned deliveries"), m.setSigning)
	httpapi.Register(api, admin(governance.ActionApprove, governance.KindSource), op("approve-source-unsigned", http.MethodPost, "/api/sources/{id}/approve-unsigned", "Accept deliveries that carry no signature"), m.approveUnsigned)
	httpapi.Register(api, admin(governance.ActionReadSecret, governance.KindSecret), op("rotate-source-secret", http.MethodPost, "/api/sources/{id}/secret", "Replace a signed source's secret and return it once"), m.rotateSecret)
	httpapi.Register(api, admin(governance.ActionDelete, governance.KindSource), op("delete-source", http.MethodDelete, "/api/sources/{id}", "Delete a source"), m.deleteSource)

	httpapi.Register(api, admin(governance.ActionApprove, governance.KindTrigger), op("approve-trigger", http.MethodPost, "/api/triggers/{id}/approve", "Arm a trigger that waits for approval"), m.approveTrigger)
	httpapi.Register(api, admin(governance.ActionUpdate, governance.KindTrigger), op("pause-trigger", http.MethodPost, "/api/triggers/{id}/pause", "Stop a trigger firing"), m.pauseTrigger)
	httpapi.Register(api, admin(governance.ActionUpdate, governance.KindTrigger), op("resume-trigger", http.MethodPost, "/api/triggers/{id}/resume", "Return a paused trigger to waiting for approval"), m.resumeTrigger)
	httpapi.Register(api, admin(governance.ActionUpdate, governance.KindTrigger), op("revert-trigger", http.MethodPost, "/api/triggers/{id}/revert", "Publish a new trigger version reverted from an earlier version"), m.revertTrigger)
	httpapi.Register(api, admin(governance.ActionDelete, governance.KindTrigger), op("delete-trigger", http.MethodDelete, "/api/triggers/{id}", "Delete a trigger"), m.deleteTrigger)
	httpapi.Register(api, admin(governance.ActionRead, governance.KindTrigger), op("list-trigger-dispatches", http.MethodGet, "/api/triggers/{id}/dispatches", "List the dispatches of a trigger"), m.triggerDispatches)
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
		return nil, huma.Error409Conflict("the source is still in use: " + err.Error())
	case err != nil:
		return nil, huma.Error500InternalServerError("couldn't delete the source", err)
	}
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
	body, err := encodeTriggerBody(rec.row)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't encode the trigger", err)
	}
	if d, derr := m.artefacts.Draft(ctx, m.orgID, rec.artefact.ID); derr == nil {
		body = d.Body
	}
	approvalID := uuid.New()
	active := true
	if _, err := m.artefacts.Publish(ctx, artefacts.PublishRequest{
		OrgID: m.orgID, ID: rec.artefact.ID, Body: body, AuthorID: caller(ctx),
		ApprovalID: &approvalID, Active: &active,
	}); err != nil {
		return nil, triggerArtefactHTTPError(err, rec.artefact.Name)
	}
	row, err := triggerRowFromBody(m.orgID, rec.artefact.ID, body)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't decode the trigger", err)
	}
	if err := m.store.UpsertTrigger(ctx, row); err != nil {
		return nil, huma.Error500InternalServerError("couldn't save the trigger", err)
	}
	return m.triggerReply(ctx, rec.artefact.ID)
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
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, huma.Error404NotFound("no such trigger")
	case err != nil:
		return nil, huma.Error500InternalServerError("couldn't delete the trigger", err)
	}
	return nil, nil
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
