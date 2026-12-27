package events

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/internal/platform/httpjson"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/events/internal/expr"
	"github.com/archie-platform/archie-core/modules/events/internal/mapping"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runs"
)

// Register adds the events API: sources, triggers, groups of unmatched events
// and the events themselves.
func (m *Module) Register(api huma.API) {
	m.registerCapture(api)
	m.registerSourceSettings(api)
	m.registerSchedules(api)
	tags := []string{"Events"}
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindSource), huma.Operation{
		OperationID: "list-sources", Method: http.MethodGet, Path: "/api/sources",
		Summary: "List sources", Tags: tags,
	}, m.sources)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindSource), huma.Operation{
		OperationID: "create-source", Method: http.MethodPost, Path: "/api/sources",
		Summary: "Add a source, owned by the organisation or by the caller", Tags: tags,
	}, m.createSource)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindSource), huma.Operation{
		OperationID: "update-source", Method: http.MethodPut, Path: "/api/sources/{id}",
		Summary: "Change a source's connector, verification scheme and token", Tags: tags,
	}, m.updateSource)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindSource), huma.Operation{
		OperationID: "put-source-key-fields", Method: http.MethodPut, Path: "/api/sources/{id}/key-fields",
		Summary: "Set the fields a source's events are grouped by", Tags: tags,
	}, m.putKeyFields)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindTrigger), huma.Operation{
		OperationID: "list-triggers", Method: http.MethodGet, Path: "/api/triggers",
		Summary: "List triggers", Tags: tags,
	}, m.triggers)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindTrigger), huma.Operation{
		OperationID: "get-trigger", Method: http.MethodGet, Path: "/api/triggers/{id}",
		Summary: "Get a trigger with its CEL condition, input mapping and artefact record", Tags: tags,
	}, m.getTrigger)
	httpapi.Register(api, httpapi.Authorized(governance.ActionCreate, governance.KindTrigger), huma.Operation{
		OperationID: "create-trigger", Method: http.MethodPost, Path: "/api/triggers",
		Summary: "Add a trigger", Tags: tags, DefaultStatus: http.StatusCreated,
	}, m.createTrigger)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindTrigger), huma.Operation{
		OperationID: "put-trigger", Method: http.MethodPut, Path: "/api/triggers/{id}",
		Summary: "Change a trigger, including its name; its dispatches refer to it by id and are unchanged", Tags: tags,
	}, m.putTrigger)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindTrigger), huma.Operation{
		OperationID: "preview-trigger", Method: http.MethodPost, Path: "/api/triggers/preview",
		Summary: "Dry-run a candidate trigger condition and input mapping against stored events", Tags: tags,
	}, m.previewTrigger)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindEventIngest), huma.Operation{
		OperationID: "list-groups", Method: http.MethodGet, Path: "/api/groups",
		Summary: "List groups of unmatched events", Tags: tags,
	}, m.groups)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindEventIngest), huma.Operation{
		OperationID: "list-events", Method: http.MethodGet, Path: "/api/events",
		Summary: "List recent events", Tags: tags,
	}, m.recent)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindEventIngest), huma.Operation{
		OperationID: "get-event", Method: http.MethodGet, Path: "/api/events/{id}",
		Summary: "Get an event with its payload and the runs it started", Tags: tags,
	}, m.event)
}

// SourceSettings are what a source's connector and verification need.
type SourceSettings struct {
	Connector string `json:"connector" doc:"The connector that parses this source's events"`
	// A new source without a scheme uses a bearer token, so existing
	// senders keep working.
	Verification string `json:"verification,omitzero" enum:"token,hmac,none" doc:"How deliveries are verified: a bearer token, an HMAC-SHA256 signature of the body, or no verification"`
	HMACHeader   string `json:"hmac_header,omitzero" doc:"The header that carries the signature (hmac only)"`
	HMACPrefix   string `json:"hmac_prefix,omitzero" doc:"Text before the hex digest in the signature header, such as sha256= (hmac only)" example:"sha256="`
	HMACSecret   string `json:"hmac_secret,omitzero" doc:"The shared signing secret (hmac only). Write-only: it is sealed and never returned. When none is stored or sent, one is generated and returned once"`
}

type createSourceInput struct {
	Body struct {
		Label string `json:"label" minLength:"1" maxLength:"100" doc:"The name people see, unique among the sources of the same owner"`
		Scope string `json:"scope,omitzero" enum:"org,person" doc:"Who owns the source: the organisation (default) or the caller, who alone can see and use it"`
		SourceSettings
	}
}

type sourceCreated struct {
	ID     uuid.UUID `json:"id"`
	Token  string    `json:"token,omitzero" doc:"Returned once for a token source; only its hash is stored"`
	Secret string    `json:"secret,omitzero" doc:"A signing secret generated for an HMAC source, returned once"`
	URL    string    `json:"url" doc:"Where the sender posts its events"`
}

// createSource adds a source. It returns a token only for the token scheme,
// and only its hash is stored. An HMAC secret is sealed and never returned,
// except one generated here.
func (m *Module) createSource(ctx context.Context, in *createSourceInput) (*httpapi.Reply[sourceCreated], error) {
	body := in.Body
	label := strings.TrimSpace(body.Label)
	if label == "" || !validName.MatchString(body.Connector) {
		return nil, huma.Error400BadRequest("a source needs a label and a connector")
	}
	base := store.Source{
		ID: uuid.New(), Scope: store.ScopeOrg, OrgID: m.orgID, Label: label,
	}
	if body.Scope == store.ScopePerson {
		base.Scope, base.PersonID = store.ScopePerson, sql.NullString{String: caller(ctx), Valid: true}
	}
	src, issued, err := m.sourceToSave(ctx, body.SourceSettings, base, nil)
	if err != nil {
		return nil, err
	}
	if err := sourceWriteError(m.store.InsertSource(ctx, src)); err != nil {
		return nil, err
	}
	m.wakeListeners()
	return httpapi.OK(sourceCreated{ID: src.ID, Token: issued.token, Secret: issued.secret, URL: webhookURL(src.ID)}), nil
}

type updateSourceInput struct {
	ID   string `path:"id" format:"uuid"`
	Body SourceSettings
}

// updateSource changes a source's connector and verification. A save that omits
// verification keeps the stored scheme and its credentials. A token is returned
// only when the token scheme is chosen explicitly, and only its hash is stored.
// An HMAC secret is sealed and never returned; a blank secret keeps the sealed
// one.
func (m *Module) updateSource(ctx context.Context, in *updateSourceInput) (*httpapi.Reply[sourceCreated], error) {
	stored, err := m.readSource(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if !validName.MatchString(in.Body.Connector) {
		return nil, huma.Error400BadRequest("a source needs a connector")
	}
	src, issued, err := m.sourceToSave(ctx, in.Body, stored, &stored)
	if err != nil {
		return nil, err
	}
	if err := sourceWriteError(m.store.UpdateSource(ctx, src)); err != nil {
		return nil, err
	}
	m.wakeListeners()
	return httpapi.OK(sourceCreated{ID: src.ID, Token: issued.token, Secret: issued.secret, URL: webhookURL(src.ID)}), nil
}

// issued is a credential generated for a saved source, returned once.
type issued struct{ token, secret string }

// fillDeclared takes a new source's scheme, signature header and prefix from
// the webhook its connector's package declares. An existing source keeps the
// scheme it has unless the save names one.
func (m *Module) fillDeclared(ctx context.Context, set *SourceSettings, stored *store.Source) {
	declared := m.declaredWebhook(ctx, set.Connector)
	if declared == nil {
		return
	}
	if set.Verification == "" && (stored == nil || stored.Verification == "") {
		set.Verification = verificationOf(declared.Scheme)
	}
	if set.Verification != store.HMAC {
		return
	}
	if set.HMACHeader == "" {
		set.HMACHeader = declared.Header
	}
	if set.HMACPrefix == "" {
		set.HMACPrefix = declared.Prefix
	}
}

// declaredKeyFields returns the key fields the connector's package declared,
// or nil when it declared none or its capabilities aren't known.
func (m *Module) declaredKeyFields(ctx context.Context, connector string) []string {
	if m.connectors == nil {
		return nil
	}
	caps, ok, err := m.connectors.Capabilities(ctx, connector)
	if err != nil {
		m.log.WarnContext(ctx, "read the connector's declared key fields", "connector", connector, "error", err)
		return nil
	}
	if !ok || len(caps.KeyFields) == 0 {
		return nil
	}
	return caps.KeyFields
}

// declaredWebhook is the webhook the connector's package declares, or nil when
// it declares none or its capabilities aren't known.
func (m *Module) declaredWebhook(ctx context.Context, connector string) *connectors.Webhook {
	if m.connectors == nil {
		return nil
	}
	caps, ok, err := m.connectors.Capabilities(ctx, connector)
	if err != nil {
		m.log.WarnContext(ctx, "read the connector's declared webhook", "connector", connector, "error", err)
		return nil
	}
	if !ok {
		return nil
	}
	return caps.Webhook
}

// verificationOf maps a package's declared webhook scheme onto a source's.
func verificationOf(scheme string) string {
	switch scheme {
	case connectors.WebhookHMAC:
		return store.HMAC
	case connectors.WebhookBearer:
		return store.Token
	}
	return ""
}

// seedKeyFields copies a connector's declared key fields onto a new source
// when it has none of its own.
func (m *Module) seedKeyFields(ctx context.Context, src, stored *store.Source) {
	if stored != nil || len(src.KeyFields) > 0 {
		return
	}
	fields := m.declaredKeyFields(ctx, src.Connector)
	if len(fields) == 0 {
		return
	}
	if raw, err := json.Marshal(fields); err == nil {
		src.KeyFields = raw
	}
}

// sourceToSave builds the row to store from the request settings, the source's
// fixed attributes in base, and the stored source if there is one. It returns
// the token or secret it generated, if any.
//
// A connector whose package declares its own webhook decides a new source's
// scheme and signature header, so an operator doesn't have to know them and a
// client other than the dashboard gets the settings the deliveries carry. An
// existing source keeps the scheme it has unless the save names one.
func (m *Module) sourceToSave(ctx context.Context, set SourceSettings, base store.Source, stored *store.Source) (store.Source, issued, error) {
	m.fillDeclared(ctx, &set, stored)
	explicit := set.Verification != ""
	// The secret column is NOT NULL, so a source without a secret carries an
	// empty value: the driver writes a nil slice as NULL.
	src := base
	src.Connector, src.Verification, src.HMACSecretSealed = set.Connector, set.Verification, []byte{}
	m.seedKeyFields(ctx, &src, stored)
	switch {
	case !explicit && stored != nil:
		// Omitting the scheme keeps the stored one with its token or secret, so
		// a save cannot downgrade a source.
		src = *stored
		src.Connector = set.Connector
	case !explicit:
		src.Verification = store.Token
	}
	switch src.Verification {
	case store.Token:
		if stored != nil && !explicit {
			return src, issued{}, nil
		}
		token, err := newToken()
		if err != nil {
			return src, issued{}, huma.Error500InternalServerError("couldn't generate a token", err)
		}
		src.TokenSHA256 = httpjson.TokenHash(token)
		return src, issued{token: token}, nil
	case store.None:
		return src, issued{}, nil
	case store.HMAC:
		var secret string
		if explicit {
			var err error
			if secret, err = m.setHMAC(&src, set, stored); err != nil {
				return src, issued{}, err
			}
		}
		if src.HMACHeader == "" || len(src.HMACSecretSealed) == 0 {
			return src, issued{}, huma.Error400BadRequest("an HMAC source needs a signature header")
		}
		return src, issued{secret: secret}, nil
	default:
		return src, issued{}, huma.Error400BadRequest("verification must be token, hmac or none")
	}
}

// setHMAC applies the requested HMAC settings. A blank secret keeps the sealed
// secret a source already has, and a source that has none gets a generated one,
// which is returned so it can be shown once.
func (m *Module) setHMAC(src *store.Source, set SourceSettings, stored *store.Source) (generated string, err error) {
	src.HMACHeader, src.HMACPrefix = set.HMACHeader, set.HMACPrefix
	secret := set.HMACSecret
	switch {
	case secret != "":
	case stored != nil && len(stored.HMACSecretSealed) > 0:
		src.HMACSecretSealed = stored.HMACSecretSealed
		return "", nil
	default:
		if secret, err = newSecret(); err != nil {
			return "", huma.Error500InternalServerError("couldn't generate a secret", err)
		}
		generated = secret
	}
	sealed, err := m.sealer.Seal(secretLabel(m.orgID, src.ID), []byte(secret))
	if err != nil {
		return "", huma.Error500InternalServerError("couldn't seal the secret", err)
	}
	src.HMACSecretSealed = sealed
	return generated, nil
}

// triggerWriteBody is a trigger as the API saves it.
type triggerWriteBody struct {
	Name              string            `json:"name" doc:"Lowercase letters, digits and hyphens, unique among the triggers"`
	Owner             string            `json:"owner,omitzero" doc:"Who owns this trigger; required to publish"`
	Purpose           string            `json:"purpose,omitzero" doc:"One sentence describing why this trigger exists; required to publish"`
	SourceID          string            `json:"source_id" format:"uuid" doc:"The source whose events fire it"`
	DeclaredEventType string            `json:"declared_event_type" doc:"The event kind declared by the connector that fires it"`
	Filter            map[string]string `json:"filter,omitzero" doc:"Event fields that must match exactly"`
	When              string            `json:"when,omitzero" doc:"Optional CEL boolean condition evaluated over the event"`
	Inputs            map[string]string `json:"inputs,omitzero" doc:"Optional CEL expressions mapping event or mapped fields onto workflow inputs"`
	Within            string            `json:"within,omitzero" doc:"Optional event-relative deadline duration (e.g. 15m) bounding runs and approvals started by this trigger" example:"15m"`
	WorkflowID        string            `json:"workflow_id" format:"uuid" doc:"The workflow each match runs"`
	Disabled          bool              `json:"disabled,omitzero"`
	// EventTypeID restricts the trigger to events identified as that event
	// type, and MappingID reads their payload for the run.
	EventTypeID  string         `json:"event_type_id,omitzero" format:"uuid" doc:"Fire only for events identified as this event type of the source"`
	MappingID    string         `json:"mapping_id,omitzero" format:"uuid" doc:"A mapping of the event type that reads the payload into the run's input under mapped"`
	EndCondition jsontext.Value `json:"end_condition,omitzero" doc:"Optional JSON condition that retires this trigger when met"`
	ReviewAt     *time.Time     `json:"review_at,omitzero" doc:"Optional date when this trigger is reviewed"`
	Pending      bool           `json:"pending,omitzero" doc:"Save the trigger waiting for approval; it fires once a person approves it"`
	// Publishing discards the trigger's draft. A draft is somebody's unsaved
	// work, so a save names the revision it means to discard, or refuses.
	DraftRevision   *int `json:"draft_revision,omitzero" minimum:"1" doc:"Publish over the trigger's draft only while it is still at this revision"`
	DiscardDraft    bool `json:"discard_draft,omitzero" doc:"Publish and discard whatever draft the trigger has"`
	ExpectedVersion *int `json:"expected_version,omitzero" minimum:"0" doc:"Latest version edited from, for optimistic concurrency"`
}

type createTriggerInput struct {
	Body triggerWriteBody
}

type putTriggerInput struct {
	ID   string `path:"id" format:"uuid"`
	Body triggerWriteBody
}

// parseWithin reads an event-relative deadline duration; empty means none.
func parseWithin(raw string) (sql.NullInt64, error) {
	if strings.TrimSpace(raw) == "" {
		return sql.NullInt64{}, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d < time.Second || d%time.Second != 0 {
		return sql.NullInt64{}, huma.Error400BadRequest("within must be a whole number of seconds of at least 1s, such as 15m")
	}
	return sql.NullInt64{Int64: int64(d / time.Second), Valid: true}, nil
}

func (m *Module) createTrigger(ctx context.Context, in *createTriggerInput) (*httpapi.Reply[triggerView], error) {
	id := uuid.New()
	return m.saveTrigger(ctx, nil, id, in.Body)
}

// putTrigger changes a trigger, including its name.
func (m *Module) putTrigger(ctx context.Context, in *putTriggerInput) (*httpapi.Reply[triggerView], error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	return m.saveTrigger(ctx, &rec, rec.artefact.ID, in.Body)
}

// saveTrigger writes req over an existing trigger or creates a new one through
// the artefacts store and events.triggers kind table.
func (m *Module) saveTrigger(ctx context.Context, existing *triggerRecord, id uuid.UUID, req triggerWriteBody) (*httpapi.Reply[triggerView], error) {
	if err := m.requireArtefacts(); err != nil {
		return nil, huma.Error500InternalServerError("couldn't save the trigger", err)
	}
	t, compiled, err := m.triggerOf(ctx, id, req)
	if err != nil {
		return nil, err
	}
	body, err := encodeTriggerBody(t)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't encode the trigger", err)
	}
	if err := m.persistTrigger(ctx, existing, t, compiled, body, req); err != nil {
		return nil, triggerArtefactHTTPError(err, req.Name)
	}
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

func (m *Module) persistTrigger(ctx context.Context, existing *triggerRecord, t store.Trigger, compiled []*expr.Program, body jsontext.Value, req triggerWriteBody) error {
	var cur *artefacts.Artefact
	if existing != nil {
		cur = &existing.artefact
	}
	meta := makeWriteMeta(req.Name, req.Owner, req.Purpose, req.EndCondition, req.ReviewAt, req.Disabled, req.Pending, req.ExpectedVersion, req.DraftRevision, req.DiscardDraft)
	return m.persistArtefactKind(ctx, cur, t.ID, artefacts.KindTrigger, meta, body,
		func() error { return m.syncTriggerArtefactEdges(ctx, t, compiled, nil) },
		func() error { return m.store.UpsertTrigger(ctx, t) },
	)
}

func (m *Module) updateTriggerMeta(ctx context.Context, cur artefacts.Artefact, req triggerWriteBody) error {
	return m.updateArtefactKindMeta(ctx, cur, artefactWriteMeta{
		Name: req.Name, Owner: req.Owner, Purpose: req.Purpose,
		EndCondition: req.EndCondition, ReviewAt: req.ReviewAt,
	})
}

// triggerOf checks req and returns the trigger kind row it describes along with
// any compiled CEL expressions.
func (m *Module) triggerOf(ctx context.Context, id uuid.UUID, req triggerWriteBody) (store.Trigger, []*expr.Program, error) {
	within, err := normalizeTriggerRequest(req)
	if err != nil {
		return store.Trigger{}, nil, err
	}
	sourceID, err := m.triggerSource(ctx, req.SourceID)
	if err != nil {
		return store.Trigger{}, nil, err
	}
	workflow, err := uuid.Parse(req.WorkflowID)
	if err != nil {
		return store.Trigger{}, nil, huma.Error400BadRequest("a workflow id is a UUID", &huma.ErrorDetail{Location: "body.workflow_id", Message: "a workflow id is a UUID"})
	}
	typeID, mappingID, mappingFields, specs, err := m.checkTargetsWithInputs(ctx, sourceID, req.DeclaredEventType, workflow, req.EventTypeID, req.MappingID, slices.Collect(maps.Keys(req.Inputs))...)
	if err != nil {
		return store.Trigger{}, nil, err
	}
	compiled, err := validateTriggerExpressions(req.When, req.Inputs, mappingFields, specs)
	if err != nil {
		return store.Trigger{}, nil, err
	}
	filter, inputsRaw, err := marshalTriggerJSON(req.Filter, req.Inputs)
	if err != nil {
		return store.Trigger{}, nil, err
	}
	return store.Trigger{
		ID: id, OrgID: m.orgID, SourceID: sourceID, DeclaredEventType: req.DeclaredEventType,
		Filter: filter, When: strings.TrimSpace(req.When), Inputs: inputsRaw, WorkflowID: workflow,
		WithinSeconds: within, EventTypeID: typeID, MappingID: mappingID,
	}, compiled, nil
}

func normalizeTriggerRequest(req triggerWriteBody) (sql.NullInt64, error) {
	within, err := parseWithin(req.Within)
	if err != nil {
		return sql.NullInt64{}, err
	}
	if len(req.EndCondition) > 0 && !req.EndCondition.IsValid() {
		return sql.NullInt64{}, huma.Error400BadRequest("end_condition must be valid JSON")
	}
	if !validName.MatchString(req.Name) || req.SourceID == "" || (req.DeclaredEventType == "" && req.EventTypeID == "") || req.WorkflowID == "" {
		return sql.NullInt64{}, huma.Error400BadRequest("a trigger needs a lowercase name, a source, an event type and a workflow")
	}
	return within, nil
}

func marshalTriggerJSON(filterMap, inputsMap map[string]string) (filter, inputs jsontext.Value, err error) {
	filter, err = json.Marshal(filterMap)
	if err != nil {
		return nil, nil, huma.Error400BadRequest(err.Error())
	}
	if len(filter) == 0 || string(filter) == "null" {
		filter = jsontext.Value(`{}`)
	}
	inputs, err = json.Marshal(inputsMap)
	if err != nil {
		return nil, nil, huma.Error400BadRequest(err.Error())
	}
	if len(inputs) == 0 || string(inputs) == "null" {
		inputs = jsontext.Value(`{}`)
	}
	return filter, inputs, nil
}

// triggerSource parses the source a trigger names, if any, and refuses one the
// caller can't use.
func (m *Module) triggerSource(ctx context.Context, raw string) (uuid.NullUUID, error) {
	if raw == "" {
		return uuid.NullUUID{}, nil
	}
	refuse := func(message string) error {
		return huma.Error400BadRequest(message, &huma.ErrorDetail{Location: "body.source_id", Message: message})
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.NullUUID{}, refuse("a source id is a UUID")
	}
	usable, err := m.canUse(ctx, id)
	if err != nil {
		return uuid.NullUUID{}, huma.Error500InternalServerError("couldn't read the source", err)
	}
	if !usable {
		return uuid.NullUUID{}, refuse("no such source")
	}
	return uuid.NullUUID{UUID: id, Valid: true}, nil
}

// checkTargetsWithInputs validates target event type, mapping, workflow input
// compatibility and returns resolved IDs, mapping fields and workflow specs.
func (m *Module) checkTargetsWithInputs(ctx context.Context, sourceID uuid.NullUUID, declaredEventType string, workflow uuid.UUID, eventTypeID, mappingID string, supplied ...string) (typeID, mapID uuid.NullUUID, fields []mapping.Field, specs map[string]runs.InputSpec, err error) {
	if typeID, mapID, err = m.checkBinding(ctx, sourceID, eventTypeID, mappingID); err != nil {
		return typeID, mapID, nil, nil, err
	}
	if mapID.Valid {
		fields, err = m.mappingFieldsFor(ctx, mapID)
		if err != nil {
			return typeID, mapID, nil, nil, huma.Error500InternalServerError("couldn't read the mapping", err)
		}
	}
	if err := m.runs.CheckTriggerWithInputs(ctx, m.orgID, workflow, supplied...); err != nil {
		if refused, ok := errors.AsType[*runs.InvalidError](err); ok {
			return typeID, mapID, nil, nil, huma.Error400BadRequest(refused.Problems[0].Message, &huma.ErrorDetail{Location: "body.workflow_id", Message: refused.Problems[0].Message})
		}
		return typeID, mapID, nil, nil, huma.Error500InternalServerError("couldn't check the workflow", err)
	}
	specs, err = m.runs.WorkflowInputs(ctx, m.orgID, workflow)
	if err != nil && !errors.Is(err, runs.ErrNoWorkflow) {
		return typeID, mapID, nil, nil, huma.Error500InternalServerError("couldn't read the workflow inputs", err)
	}
	if declaredEventType != "" {
		err = m.checkEventType(ctx, sourceID, declaredEventType)
	}
	return typeID, mapID, fields, specs, err
}

// checkBinding resolves the event type and mapping a trigger binds to. The
// event type must be the source's, and the mapping the event type's.
func (m *Module) checkBinding(ctx context.Context, sourceID uuid.NullUUID, eventTypeID, mappingID string) (typeID, mapID uuid.NullUUID, err error) {
	refuse := func(location, message string) error {
		return huma.Error400BadRequest(message, &huma.ErrorDetail{Location: location, Message: message})
	}
	if eventTypeID != "" {
		id, err := uuid.Parse(eventTypeID)
		if err != nil {
			return typeID, mapID, refuse("body.event_type_id", "an event type id is a UUID")
		}
		t, err := m.store.EventType(ctx, m.orgID, id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (!sourceID.Valid || t.SourceID != sourceID.UUID)) {
			return typeID, mapID, refuse("body.event_type_id", "the source has no such event type")
		}
		if err != nil {
			return typeID, mapID, huma.Error500InternalServerError("couldn't read the event type", err)
		}
		typeID = uuid.NullUUID{UUID: id, Valid: true}
	}
	if mappingID != "" {
		id, err := uuid.Parse(mappingID)
		if err != nil {
			return typeID, mapID, refuse("body.mapping_id", "a mapping id is a UUID")
		}
		mp, err := m.store.Mapping(ctx, m.orgID, id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (!typeID.Valid || mp.EventTypeID != typeID.UUID)) {
			return typeID, mapID, refuse("body.mapping_id", "the mapping must belong to the trigger's event type")
		}
		if err != nil {
			return typeID, mapID, huma.Error500InternalServerError("couldn't read the mapping", err)
		}
		mapID = uuid.NullUUID{UUID: id, Valid: true}
	}
	return typeID, mapID, nil
}

// checkEventType refuses a trigger on a declared event type that the source's
// connector doesn't declare, so the trigger can't be saved when it could never
// fire, and a trigger on a source the caller can't use. Schedule triggers have
// no source.
func (m *Module) checkEventType(ctx context.Context, sourceID uuid.NullUUID, declaredEventType string) error {
	if !sourceID.Valid {
		return nil
	}
	refuse := func(location, message string) error {
		return huma.Error400BadRequest(message, &huma.ErrorDetail{Location: location, Message: message})
	}
	src, err := m.reader.Source(ctx, m.orgID, sourceID.UUID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !src.VisibleTo(caller(ctx))) {
		return refuse("body.source_id", "no such source")
	}
	if err != nil {
		return huma.Error500InternalServerError("couldn't read the source", err)
	}
	caps, ok, err := m.connectors.Capabilities(ctx, src.Connector)
	if err != nil {
		return huma.Error500InternalServerError("couldn't read what the connector declares", err)
	}
	if !ok {
		return refuse("body.declared_event_type", fmt.Sprintf("connector %q isn't accepted or has never loaded, so its event types aren't known", src.Connector))
	}
	if _, declared := caps.Event(declaredEventType); !declared {
		return refuse("body.declared_event_type", fmt.Sprintf("connector %q declares no event type %q", src.Connector, declaredEventType))
	}
	return nil
}

type putKeyFieldsInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Paths []string `json:"paths,omitzero" doc:"Paths into the event's fields; none uses the connector's default"`
	}
}

type keyFieldsSaved struct {
	KeyFields []string `json:"key_fields"`
}

// putKeyFields sets the fields a source's events are grouped by. It applies to
// events that arrive after it.
func (m *Module) putKeyFields(ctx context.Context, in *putKeyFieldsInput) (*httpapi.Reply[keyFieldsSaved], error) {
	paths := in.Body.Paths
	if paths == nil {
		paths = []string{}
	}
	raw, err := json.Marshal(paths)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	src, err := m.readSource(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	err = m.store.SetKeyFields(ctx, m.orgID, src.ID, raw)
	if errors.Is(err, store.ErrNotFound) {
		return nil, huma.Error404NotFound("no such source")
	}
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't save the key fields", err)
	}
	return httpapi.OK(keyFieldsSaved{KeyFields: paths}), nil
}

// groupView is a group of unmatched events as the API returns it. Proposed is
// the trigger it suggests, with the workflow left for the person to choose.
type groupView struct {
	ID        uuid.UUID       `json:"id"`
	Count     int64           `json:"count"`
	FirstSeen time.Time       `json:"first_seen"`
	LastSeen  time.Time       `json:"last_seen"`
	Proposed  proposedTrigger `json:"proposed"`
}

type proposedTrigger struct {
	SourceID          uuid.UUID      `json:"source_id"`
	Source            string         `json:"source" doc:"The source's label"`
	DeclaredEventType string         `json:"declared_event_type"`
	Filter            jsontext.Value `json:"filter"`
}

func (m *Module) groups(ctx context.Context, _ *struct{}) (*httpapi.Reply[[]groupView], error) {
	groups, err := m.store.Groups(ctx, m.orgID, caller(ctx), 200)
	if err != nil {
		m.log.ErrorContext(ctx, "list groups", "error", err)
		return nil, huma.Error500InternalServerError("couldn't list groups")
	}
	labels, err := m.labels(ctx)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't list groups", err)
	}
	out := make([]groupView, 0, len(groups))
	for _, g := range groups {
		out = append(out, groupView{
			ID: g.ID, Count: g.Count, FirstSeen: g.FirstSeen, LastSeen: g.LastSeen,
			Proposed: proposedTrigger{SourceID: g.SourceID, Source: labels[g.SourceID], DeclaredEventType: g.DeclaredEventType, Filter: g.Filter},
		})
	}
	return httpapi.OK(out), nil
}

// sourceView is a source as the API returns it. The token is returned only
// when it is created or rotated, never here.
type sourceView struct {
	ID uuid.UUID `json:"id"`
	// Scope is org for an organisation's source and person for one only its
	// owner can see and use.
	Scope     string   `json:"scope" enum:"org,person"`
	Label     string   `json:"label"`
	URL       string   `json:"url" doc:"The webhook URL identified by the source UUID"`
	Connector string   `json:"connector"`
	KeyFields []string `json:"key_fields"`
	TokenSet  bool     `json:"token_set"`
	// Verification and the HMAC header and prefix are shown; the secret is
	// only reported as set.
	Verification  string `json:"verification"`
	HMACHeader    string `json:"hmac_header,omitzero"`
	HMACPrefix    string `json:"hmac_prefix,omitzero"`
	HMACSecretSet bool   `json:"hmac_secret_set"`
	// DeliveryHeader names the header a sender repeats on every retry of one
	// delivery.
	DeliveryHeader string `json:"delivery_header,omitzero"`
	// Signing is signed (HMAC), token, unsigned_pending_approval or unsigned.
	Signing string `json:"signing" enum:"signed,token,unsigned_pending_approval,unsigned"`
	// Capture says the source keeps each delivery's headers and payload.
	Capture bool `json:"capture"`
	// Secret is a signing secret the request issued, returned once.
	Secret string `json:"secret,omitzero"`
}

func (m *Module) sources(ctx context.Context, _ *struct{}) (*httpapi.Reply[[]sourceView], error) {
	sources, err := m.store.SourcesFor(ctx, m.orgID, caller(ctx))
	if err != nil {
		m.log.ErrorContext(ctx, "list sources", "error", err)
		return nil, huma.Error500InternalServerError("couldn't list sources")
	}
	out := make([]sourceView, 0, len(sources))
	for _, src := range sources {
		view, err := viewOfSource(src)
		if err != nil {
			m.log.ErrorContext(ctx, "read source key fields", "source", src.ID, "error", err)
			return nil, huma.Error500InternalServerError("couldn't read the key fields of " + src.Label)
		}
		out = append(out, view)
	}
	return httpapi.OK(out), nil
}

func viewOfSource(src store.Source) (sourceView, error) {
	view := sourceView{
		ID: src.ID, Scope: src.Scope, Label: src.Label, URL: webhookURL(src.ID),
		Connector: src.Connector, TokenSet: src.TokenSHA256 != "", KeyFields: []string{},
		Verification: src.Verification, HMACHeader: src.HMACHeader, HMACPrefix: src.HMACPrefix, HMACSecretSet: len(src.HMACSecretSealed) > 0,
		DeliveryHeader: src.DeliveryHeader, Signing: signingOf(src), Capture: src.Capture,
	}
	if len(src.KeyFields) > 0 {
		if err := json.Unmarshal(src.KeyFields, &view.KeyFields); err != nil {
			return view, err
		}
	}
	return view, nil
}

// triggerView is a trigger as the API returns it.
type triggerView struct {
	ID      uuid.UUID `json:"id"`
	Name    string    `json:"name"`
	Owner   string    `json:"owner,omitzero"`
	Purpose string    `json:"purpose,omitzero"`
	Version int       `json:"version,omitzero"`
	// SourceID is empty for a scheduled trigger. Source is the source's label.
	SourceID          string            `json:"source_id,omitempty"`
	Source            string            `json:"source,omitempty"`
	DeclaredEventType string            `json:"declared_event_type"`
	Filter            map[string]string `json:"filter"`
	When              string            `json:"when,omitzero"`
	Inputs            map[string]string `json:"inputs,omitzero"`
	// WorkflowID is the workflow the trigger starts, and Workflow its name.
	WorkflowID uuid.UUID `json:"workflow_id"`
	Workflow   string    `json:"workflow"`
	Enabled    bool      `json:"enabled"`
	Within     string    `json:"within,omitempty"`
	// Status is pending_approval, armed or paused.
	Status       string                 `json:"status" enum:"pending_approval,armed,paused"`
	EventTypeID  string                 `json:"event_type_id,omitempty"`
	MappingID    string                 `json:"mapping_id,omitempty"`
	EndCondition jsontext.Value         `json:"end_condition,omitzero"`
	ReviewAt     *time.Time             `json:"review_at,omitzero"`
	Dependencies []artefacts.Dependency `json:"dependencies,omitzero"`
	// Unsigned marks a trigger whose source takes deliveries with no
	// verification.
	Unsigned bool `json:"unsigned"`
}

// viewOfTrigger is the API's form of a stored trigger record. Unsigned is set
// by the caller, which knows the sources.
func viewOfTrigger(rec triggerRecord) (triggerView, error) {
	t := rec.row
	a := rec.artefact
	view := triggerView{
		ID: a.ID, Name: a.Name, Owner: a.Owner, Purpose: a.Purpose, Version: a.CurrentVersion,
		DeclaredEventType: t.DeclaredEventType, When: t.When, WorkflowID: t.WorkflowID, Enabled: a.Active,
		Filter: map[string]string{}, Status: rec.status(),
		EndCondition: a.EndCondition, ReviewAt: a.ReviewAt,
	}
	if len(t.Filter) > 0 && string(t.Filter) != "null" {
		if err := json.Unmarshal(t.Filter, &view.Filter); err != nil {
			return view, fmt.Errorf("filter of %s: %w", a.Name, err)
		}
	}
	if len(t.Inputs) > 0 && string(t.Inputs) != "null" && string(t.Inputs) != "{}" {
		if err := json.Unmarshal(t.Inputs, &view.Inputs); err != nil {
			return view, fmt.Errorf("inputs of %s: %w", a.Name, err)
		}
	}
	if t.WithinSeconds.Valid {
		view.Within = (time.Duration(t.WithinSeconds.Int64) * time.Second).String()
	}
	if t.SourceID.Valid {
		view.SourceID = t.SourceID.UUID.String()
	}
	if t.EventTypeID.Valid {
		view.EventTypeID = t.EventTypeID.UUID.String()
	}
	if t.MappingID.Valid {
		view.MappingID = t.MappingID.UUID.String()
	}
	return view, nil
}

// viewOfTrigger returns a trigger with whether its source is unsigned.
func (m *Module) viewOfTrigger(ctx context.Context, rec triggerRecord) (triggerView, error) {
	view, err := viewOfTrigger(rec)
	if err != nil {
		return view, err
	}
	if m.runs != nil && rec.row.WorkflowID != uuid.Nil {
		view.Workflow = m.workflowName(ctx, rec.row.WorkflowID)
	}
	if rec.row.SourceID.Valid {
		if src, err := m.store.Source(ctx, m.orgID, rec.row.SourceID.UUID); err == nil {
			view.Source, view.Unsigned = src.Label, src.Verification == store.None
		}
	}
	if m.artefacts != nil {
		if deps, err := m.artefacts.Dependencies(ctx, m.orgID, rec.artefact.ID); err == nil && len(deps) > 0 {
			view.Dependencies = deps
		}
	}
	return view, nil
}

func (m *Module) getTrigger(ctx context.Context, in *triggerInput) (*httpapi.Reply[triggerView], error) {
	rec, err := m.visibleTrigger(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	view, err := m.viewOfTrigger(ctx, rec)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't read the trigger", err)
	}
	return httpapi.OK(view), nil
}

type triggerCatalog struct {
	arts      []artefacts.Artefact
	draftByID map[uuid.UUID]artefacts.Draft
	byID      map[uuid.UUID]store.Trigger
	visible   map[uuid.UUID]store.Source
}

func (m *Module) loadTriggerCatalog(ctx context.Context) (triggerCatalog, error) {
	if err := m.requireArtefacts(); err != nil {
		return triggerCatalog{}, huma.Error500InternalServerError("couldn't list triggers", err)
	}
	arts, err := m.artefacts.List(ctx, artefacts.ListFilter{OrgID: m.orgID, Kind: artefacts.KindTrigger})
	if err != nil {
		m.log.ErrorContext(ctx, "list trigger artefacts", "error", err)
		return triggerCatalog{}, huma.Error500InternalServerError("couldn't list triggers")
	}
	drafts, err := m.artefacts.Drafts(ctx, m.orgID, artefacts.KindTrigger)
	if err != nil {
		m.log.ErrorContext(ctx, "list trigger drafts", "error", err)
		return triggerCatalog{}, huma.Error500InternalServerError("couldn't list triggers")
	}
	rows, err := m.store.AllTriggers(ctx, m.orgID)
	if err != nil {
		m.log.ErrorContext(ctx, "list triggers", "error", err)
		return triggerCatalog{}, huma.Error500InternalServerError("couldn't list triggers")
	}
	sources, err := m.store.SourcesFor(ctx, m.orgID, caller(ctx))
	if err != nil {
		m.log.ErrorContext(ctx, "list sources", "error", err)
		return triggerCatalog{}, huma.Error500InternalServerError("couldn't list triggers")
	}
	cat := triggerCatalog{
		arts:      arts,
		draftByID: make(map[uuid.UUID]artefacts.Draft, len(drafts)),
		byID:      make(map[uuid.UUID]store.Trigger, len(rows)),
		visible:   make(map[uuid.UUID]store.Source, len(sources)),
	}
	for _, d := range drafts {
		cat.draftByID[d.ArtefactID] = d
	}
	for _, r := range rows {
		cat.byID[r.ID] = r
	}
	for _, src := range sources {
		cat.visible[src.ID] = src
	}
	return cat, nil
}

func (m *Module) triggers(ctx context.Context, _ *struct{}) (*httpapi.Reply[[]triggerView], error) {
	cat, err := m.loadTriggerCatalog(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]triggerView, 0, len(cat.arts))
	for _, a := range cat.arts {
		view, include, err := m.triggerListEntry(ctx, a, cat)
		if err != nil {
			return nil, err
		}
		if include {
			out = append(out, view)
		}
	}
	return httpapi.OK(out), nil
}

func (m *Module) triggerListEntry(ctx context.Context, a artefacts.Artefact, cat triggerCatalog) (triggerView, bool, error) {
	draft, hasDraft := cat.draftByID[a.ID]
	t, ok := cat.byID[a.ID]
	if !ok {
		if !hasDraft {
			return triggerView{}, false, nil
		}
		var err error
		if t, err = triggerRowFromBody(m.orgID, a.ID, draft.Body); err != nil {
			m.log.ErrorContext(ctx, "decode trigger draft", "trigger", a.ID, "error", err)
			return triggerView{}, false, huma.Error500InternalServerError("couldn't read trigger draft " + a.Name)
		}
	}
	src, seen := cat.visible[t.SourceID.UUID]
	if t.SourceID.Valid && !seen {
		return triggerView{}, false, nil
	}
	view, err := viewOfTrigger(triggerRecord{artefact: a, row: t, hasDraft: hasDraft})
	if err != nil {
		m.log.ErrorContext(ctx, "read trigger", "trigger", a.ID, "error", err)
		return triggerView{}, false, huma.Error500InternalServerError("couldn't read the filter of " + a.Name)
	}
	view.Source, view.Unsigned = src.Label, src.Verification == store.None
	if m.runs != nil && t.WorkflowID != uuid.Nil {
		view.Workflow = m.workflowName(ctx, t.WorkflowID)
	}
	if deps, derr := m.artefacts.Dependencies(ctx, m.orgID, a.ID); derr == nil && len(deps) > 0 {
		view.Dependencies = deps
	}
	return view, true, nil
}

type recentInput struct {
	Limit             int    `query:"limit" minimum:"1" maximum:"500" default:"50"`
	Offset            int    `query:"offset" minimum:"0" default:"0" doc:"How many of the newest matching events to skip"`
	SourceID          string `query:"source_id" format:"uuid"`
	DeclaredEventType string `query:"declared_event_type"`
	Matched           string `query:"matched" enum:"true,false" doc:"Only events a trigger did or didn't match"`
}

// eventsBody is one page of the event list. More says whether older matching
// events exist beyond it, so a caller can walk back without asking for a count.
type eventsBody struct {
	Events []eventView `json:"events"`
	More   bool        `json:"more" doc:"Whether older events match beyond this page"`
}

func (m *Module) recent(ctx context.Context, in *recentInput) (*httpapi.Reply[eventsBody], error) {
	// One past the page says whether anything older matches, the way the access
	// decision list does it.
	filter := store.EventFilter{DeclaredEventType: in.DeclaredEventType, Limit: in.Limit + 1, Offset: in.Offset}
	if in.SourceID != "" {
		id, err := uuid.Parse(in.SourceID)
		if err != nil {
			return nil, huma.Error400BadRequest("a source id is a UUID")
		}
		filter.SourceID = uuid.NullUUID{UUID: id, Valid: true}
	}
	if in.Matched != "" {
		matched, err := strconv.ParseBool(in.Matched)
		if err != nil {
			return nil, huma.Error400BadRequest("matched is true or false")
		}
		filter.Matched = &matched
	}
	events, err := m.store.Recent(ctx, m.orgID, caller(ctx), filter)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't list events", err)
	}
	labels, err := m.labels(ctx)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't list events", err)
	}
	more := len(events) > in.Limit
	out := make([]eventView, 0, min(len(events), in.Limit))
	for _, e := range events[:min(len(events), in.Limit)] {
		out = append(out, viewOf(e, labels))
	}
	return httpapi.OK(eventsBody{Events: out, More: more}), nil
}

// eventDetail is one event with the payload it arrived in and the runs it
// started.
type eventDetail struct {
	eventView
	Body jsontext.Value `json:"body"`
	Runs []triggerRun   `json:"runs"`
}

// triggerRun is the outcome of a trigger for an event: the run it started,
// or the reason no run started.
type triggerRun struct {
	TriggerID uuid.UUID `json:"trigger_id"`
	// Trigger is the trigger's current name.
	Trigger string         `json:"trigger"`
	RunID   *uuid.UUID     `json:"run_id,omitempty"`
	Outcome string         `json:"outcome" enum:"started,failed,denied,disabled"`
	Reason  jsontext.Value `json:"reason,omitempty"`
}

func runIDOf(id uuid.NullUUID) *uuid.UUID {
	if !id.Valid {
		return nil
	}
	return &id.UUID
}

type eventInput struct {
	ID string `path:"id" format:"uuid"`
}

func (m *Module) event(ctx context.Context, in *eventInput) (*httpapi.Reply[eventDetail], error) {
	id, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, huma.Error400BadRequest("an event id is a UUID")
	}
	e, err := m.store.Event(ctx, m.orgID, caller(ctx), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, huma.Error404NotFound("no such event")
	}
	if err != nil {
		m.log.ErrorContext(ctx, "read event", "event", id, "error", err)
		return nil, huma.Error500InternalServerError("couldn't read the event")
	}
	runs, err := m.store.RunsForEvent(ctx, m.orgID, id)
	if err != nil {
		m.log.ErrorContext(ctx, "read event runs", "event", id, "error", err)
		return nil, huma.Error500InternalServerError("couldn't read the runs of the event")
	}
	labels, err := m.labels(ctx)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't read the event", err)
	}
	view := eventDetail{eventView: viewOf(e, labels), Body: jsontext.Value(e.Body), Runs: make([]triggerRun, 0, len(runs))}
	if len(view.Body) == 0 || !view.Body.IsValid() {
		view.Body = jsontext.Value("null")
	}
	triggerNames := m.triggerNames(ctx)
	for _, run := range runs {
		name := run.Trigger
		if name == "" {
			name = triggerNames[run.TriggerID]
		}
		view.Runs = append(view.Runs, triggerRun{TriggerID: run.TriggerID, Trigger: name, RunID: runIDOf(run.RunID), Outcome: run.Outcome, Reason: jsontext.Value(run.Reason)})
	}
	return httpapi.OK(view), nil
}

// eventView is an event as the API returns it.
type eventView struct {
	ID uuid.UUID `json:"id"`
	// SourceID is empty for a schedule tick and for an event whose source was
	// deleted. Source is the label the source had when the event arrived.
	SourceID *uuid.UUID `json:"source_id,omitempty"`
	Source   string     `json:"source,omitempty"`
	// SourceDeleted marks an event that arrived from a source since deleted,
	// which is what tells it apart from a schedule tick, whose Source is empty
	// and always was.
	SourceDeleted     bool           `json:"source_deleted,omitempty"`
	DeclaredEventType string         `json:"declared_event_type"`
	Fields            jsontext.Value `json:"fields"`
	LinkedTo          *uuid.UUID     `json:"linked_to,omitempty"`
	OccurredAt        *time.Time     `json:"occurred_at,omitempty"`
	ReceivedAt        time.Time      `json:"received_at"`
	Matched           bool           `json:"matched"`
	DispatchedAt      *time.Time     `json:"dispatched_at,omitempty"`
	// DispatchAttempts counts failed dispatches, and DispatchError is why the
	// last one failed. An undispatched event with an error is waiting to retry.
	DispatchAttempts int    `json:"dispatch_attempts,omitempty"`
	DispatchError    string `json:"dispatch_error,omitempty"`
	// Verification is how the delivery was verified: signed, token or unsigned.
	// It is empty for an event a connector streamed.
	Verification string `json:"verification,omitempty"`
}

func viewOf(e store.Event, labels map[uuid.UUID]string) eventView {
	v := eventView{
		Verification: e.Verification,
		// The snapshot outlives the source; the live label is the fallback for a
		// row stored before an event kept one.
		Source: cmp.Or(e.SourceLabel, labels[e.SourceID.UUID]),
		// A label with no source means the source was deleted: a schedule tick
		// has neither.
		SourceDeleted: e.SourceLabel != "" && !e.SourceID.Valid,
		ID:            e.ID, DeclaredEventType: e.DeclaredEventType, Fields: e.Fields, LinkedTo: e.LinkedTo,
		ReceivedAt: e.ReceivedAt, Matched: e.Matched, DispatchAttempts: e.DispatchAttempts, DispatchError: e.DispatchError,
	}
	if e.SourceID.Valid {
		v.SourceID = &e.SourceID.UUID
	}
	if e.OccurredAt.Valid {
		v.OccurredAt = &e.OccurredAt.Time
	}
	if e.DispatchedAt.Valid {
		v.DispatchedAt = &e.DispatchedAt.Time
	}
	return v
}
