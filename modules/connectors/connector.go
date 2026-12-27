package connectors

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
)

var (
	// ErrDigestMismatch means the connector ran something other than the
	// judged action. It is a finding and tightens the action type.
	ErrDigestMismatch = errors.New("connector executed a different action than the one judged")
	// ErrOutcomeUnknown means the connector can't confirm what its effect did.
	ErrOutcomeUnknown = errors.New("connector can't confirm the outcome")
	// ErrPending means the connector started the action and it is still
	// running; a task.finished event for its idempotency key will report the
	// final result.
	ErrPending = errors.New("action is still running")
	// ErrNotIdempotent refuses an action whose accepted declaration does not
	// promise to honour idempotency keys.
	ErrNotIdempotent = errors.New("action doesn't declare idempotency")
	// ErrUnknownName names an action, lookup or event type the connector
	// never declared.
	ErrUnknownName = errors.New("not declared by the connector")
	// ErrRejected means a delivery was rejected permanently, so retrying it
	// cannot succeed: the package refused the call for good, or the input did
	// not match the declared schema.
	ErrRejected = errors.New("delivery permanently rejected")
)

// Reversibility says whether and how an action can be undone.
type Reversibility int

// Reversibility values, in the order of decreasing autonomy they allow.
const (
	ReversibilityUnspecified Reversibility = iota
	UndoneAutomatically
	Recoverable
	Irreversible
)

// PrivilegedEffects is what a tool states about the effects that chat never
// performs. Declared separates a tool that states it has none from one that
// never said, so a tool that is silent is not read as harmless.
type PrivilegedEffects struct {
	Declared bool `json:"declared"`
	// PrivilegeChange grants roles, changes identities or policies, or changes
	// control-plane settings.
	PrivilegeChange bool `json:"privilege_change,omitzero"`
	// SecretAccess reads, exports or reveals a secret.
	SecretAccess bool `json:"secret_access,omitzero"`
}

// ProhibitedInChat reports whether a chat turn may neither be offered nor run
// the tool: it has a privileged effect, or it never declared whether it does.
func (p PrivilegedEffects) ProhibitedInChat() bool {
	return !p.Declared || p.PrivilegeChange || p.SecretAccess
}

// Effect describes what one action does.
type Effect struct {
	ReadOnly         bool
	TargetDisposable bool
	Reversibility    Reversibility
	Summary          string
	Privileged       PrivilegedEffects
}

// Target is what an action acts on. Connector, action, kind and environment
// together are the action type.
type Target struct {
	Kind        string
	ID          string
	Environment string
	Disposable  bool
}

// Resolution is an action's target and the effect it would have there.
type Resolution struct {
	Target Target
	Effect Effect
}

// Event is one typed event a connector parsed from a verified payload.
type Event struct {
	Type          string
	SourceEventID string
	Fields        jsontext.Value
	LinkKey       string
	OccurredAt    time.Time
}

// Invocation is one judged action to run.
type Invocation struct {
	Action         string
	Input          jsontext.Value
	IdempotencyKey string
	// Digest is the digest of the action as judged. When set, Invoke refuses an
	// action and input that hash to another digest.
	Digest string
}

type action struct {
	effect      Effect
	idempotent  bool
	input       *jsonschema.Resolved
	description string
	schema      jsontext.Value
}

type lookup struct {
	privileged  PrivilegedEffects
	input       *jsonschema.Resolved
	description string
	schema      jsontext.Value
}

// Declaration is one lookup or action a connector declared, as an agent is
// offered it.
type Declaration struct {
	Connector string `json:"connector"`
	// Installation is the installation that declared it. Calling the tool by
	// Ref reaches that installation, whatever the caller's scope resolves the
	// connector's name to later.
	Installation uuid.UUID      `json:"installation,omitzero"`
	Kind         string         `json:"kind"`
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	Schema       jsontext.Value `json:"schema"`
	ReadOnly     bool           `json:"read_only"`
	// Privileged states whether the tool changes privileges or accesses
	// secrets. Chat is offered only a tool that declared it does neither.
	Privileged PrivilegedEffects `json:"privileged"`
	// TrustLevel says whether the tool's output is trusted internal content.
	// Anything but TrustTrusted, including empty, is treated as untrusted.
	TrustLevel string `json:"trust_level,omitempty"`
}

// Ref is what names the installation that declared the tool: its ID, or the
// connector's name when the declaration carries none.
func (d Declaration) Ref() string {
	if d.Installation != uuid.Nil {
		return d.Installation.String()
	}
	return d.Connector
}

// Trust levels a declaration can carry.
const (
	TrustTrusted   = "trusted"
	TrustUntrusted = "untrusted"
)

// Declaration kinds.
const (
	KindLookup = "lookup"
	KindAction = "action"
)

// Tool runs one declaration by name: a connector's lookup or action, or a tool
// an accepted MCP server declares. Output is the text the agent is given,
// verbatim.
type Tool interface {
	// Lookup answers a read-only question. found is false when there was
	// nothing to find, which callers report as a finding.
	Lookup(ctx context.Context, name string, input jsontext.Value) (output string, found bool, err error)
	// Invoke runs one judged action.
	Invoke(ctx context.Context, inv Invocation) (output string, err error)
	// Resolve works out one concrete action's target and effect, for
	// judgement before it runs.
	Resolve(ctx context.Context, name string, input jsontext.Value) (Resolution, error)
	// Installation is the installation the tool runs as, which a decision
	// records.
	Installation() Installation
}

// Connector is a running connector and what it declared.
type Connector struct {
	name         string
	installation Installation
	version      string
	client       connectorClient
	eventTypes   map[string]*jsonschema.Resolved
	actions      map[string]action
	lookups      map[string]lookup
	// deliveries are the messages and records it sends, never offered to an
	// agent.
	deliveries map[string]*jsonschema.Resolved
	listens    bool
	// facts says it answers TargetFacts.
	facts bool
	// linkURL is the template LinkURL fills in; empty when it links no accounts.
	linkURL string
	// settings is the schema it declared for its operator settings.
	settings []Setting
	// caps is everything it declared, in the form that is stored.
	caps Capabilities
	// runner is the label of the remote runners that run its judged actions,
	// empty when they run here. remoteInvoke hands one to them.
	runner       string
	remoteInvoke func(ctx context.Context, inv Invocation, digest string) (RemoteResult, error)
}

// open reads a connector's declaration.
func open(name string, client connectorClient) (*Connector, error) {
	desc := client.describe()
	c := &Connector{
		name: name, version: desc.version, client: client,
		eventTypes: map[string]*jsonschema.Resolved{},
		actions:    map[string]action{},
		lookups:    map[string]lookup{},
		deliveries: map[string]*jsonschema.Resolved{},
		listens:    desc.listens,
		facts:      desc.targetFacts,
		linkURL:    desc.linkURL,
		settings:   desc.settings,
		caps:       capabilitiesOf(desc),
	}
	if err := validateSettingsSchema(c.settings); err != nil {
		return nil, fmt.Errorf("connector %q: %w", name, err)
	}
	return c, c.load(desc)
}

func (c *Connector) load(desc description) error {
	for _, e := range desc.events {
		s, err := compile(e.Schema)
		if err != nil {
			return fmt.Errorf("connector %q: event %q: %w", c.name, e.Name, err)
		}
		c.eventTypes[e.Name] = s
	}
	for _, a := range desc.actions {
		s, err := compile(a.Schema)
		if err != nil {
			return fmt.Errorf("connector %q: action %q: %w", c.name, a.Name, err)
		}
		c.actions[a.Name] = action{
			effect: a.effect, idempotent: a.idempotent, input: s,
			description: a.Description, schema: schemaOrEmpty(a.Schema),
		}
	}
	for _, l := range desc.lookups {
		s, err := compile(l.Schema)
		if err != nil {
			return fmt.Errorf("connector %q: lookup %q: %w", c.name, l.Name, err)
		}
		c.lookups[l.Name] = lookup{
			input: s, description: l.Description, schema: schemaOrEmpty(l.Schema),
			privileged: l.effect.Privileged,
		}
	}
	for _, d := range desc.deliveries {
		s, err := compile(d.Schema)
		if err != nil {
			return fmt.Errorf("connector %q: delivery %q: %w", c.name, d.Name, err)
		}
		c.deliveries[d.Name] = s
	}
	return nil
}

// close releases what the connector's package holds open.
func (c *Connector) close() {
	if sc, ok := c.client.(*scriptedClient); ok {
		sc.close()
	}
}

// Delivers reports whether the connector sends the named delivery.
func (c *Connector) Delivers(name string) bool {
	_, ok := c.deliveries[name]
	return ok
}

// Deliver sends one delivery, checked against its declared schema, and
// returns what the service called it.
func (c *Connector) Deliver(ctx context.Context, name string, input jsontext.Value, key string) (string, error) {
	schema, ok := c.deliveries[name]
	if !ok {
		return "", fmt.Errorf("connector %q: delivery %q: %w", c.name, name, ErrUnknownName)
	}
	if err := validate(schema, input); err != nil {
		return "", fmt.Errorf("connector %q: delivery %q: %w: %w", c.name, name, ErrRejected, err)
	}
	req := deliverRequest{Delivery: name, Input: input, IdempotencyKey: key}
	externalID, err := c.client.deliver(ctx, req)
	recordCall(ctx, c.name, "deliver", req, deliverResponse{ExternalID: externalID}, err)
	if err != nil {
		if rejectedForGood(err) {
			return "", fmt.Errorf("connector %q: deliver %q: %w: %w", c.name, name, ErrRejected, err)
		}
		return "", fmt.Errorf("connector %q: deliver %q: %w", c.name, name, err)
	}
	return externalID, nil
}

// Listens reports whether the connector holds its own connection to a source
// and streams its events.
func (c *Connector) Listens() bool { return c.listens }

// Listen streams the connector's events, handing each batch
// and the cursor after it to store. It returns when ctx ends, the stream
// breaks, or store fails; the caller listens again from its last cursor.
func (c *Connector) Listen(ctx context.Context, _ string, store func(events []Event, cursor string) error) error {
	stream, err := c.client.listen(ctx)
	if err != nil {
		return fmt.Errorf("connector %q: listen: %w", c.name, err)
	}
	for {
		wire, next, err := stream.next()
		if err != nil {
			return fmt.Errorf("connector %q: listen: %w", c.name, err)
		}
		events, err := c.checkEvents(wire)
		if err != nil {
			return err
		}
		if err := store(events, next); err != nil {
			return err
		}
	}
}

// TargetFacts is what a connector's system of record knows about a target.
// A zero field is a fact it doesn't hold.
type TargetFacts struct {
	// OwnerIdentity is who answers for the target, such as "servicenow:jdoe".
	OwnerIdentity string
	DataClass     string
	Count         int
}

// TargetFacts asks the connector what it knows about t. A connector that
// doesn't serve target facts, or has no record of t, supplies none.
func (c *Connector) TargetFacts(ctx context.Context, t Target) (TargetFacts, error) {
	if !c.facts {
		return TargetFacts{}, nil
	}
	facts, found, err := c.client.targetFacts(ctx, t)
	recordCall(ctx, c.name, "target_facts", targetFactsRequest{Target: t}, targetFactsResponse{Found: found, TargetFacts: facts}, err)
	if err != nil {
		return TargetFacts{}, fmt.Errorf("connector %q: target facts: %w", c.name, err)
	}
	if !found {
		return TargetFacts{}, nil
	}
	return facts, nil
}

// LinksAccounts reports whether the connector can link a person's channel
// identity to their account.
func (c *Connector) LinksAccounts() bool { return c.linkURL != "" }

// LinkURL returns the URL that delivers a link code to the connector.
func (c *Connector) LinkURL(_ context.Context, code string) (string, error) {
	if c.linkURL == "" {
		return "", fmt.Errorf("connector %q: %w", c.name, ErrUnknownName)
	}
	return strings.Replace(c.linkURL, "{code}", url.QueryEscape(code), 1), nil
}

// Declarations lists the connector's lookups and actions in name order.
func (c *Connector) Declarations() []Declaration {
	out := make([]Declaration, 0, len(c.lookups)+len(c.actions))
	for _, name := range slices.Sorted(maps.Keys(c.lookups)) {
		l := c.lookups[name]
		out = append(out, Declaration{
			Connector: c.name, Installation: c.installation.ID, Kind: KindLookup, Name: name, Description: l.description, Schema: l.schema, ReadOnly: true,
			Privileged: l.privileged,
		})
	}
	for _, name := range slices.Sorted(maps.Keys(c.actions)) {
		a := c.actions[name]
		out = append(out, Declaration{
			Connector: c.name, Installation: c.installation.ID, Kind: KindAction, Name: name, Description: a.description, Schema: a.schema, ReadOnly: a.effect.ReadOnly,
			Privileged: a.effect.Privileged,
		})
	}
	return out
}

// Capabilities is everything the connector declared when it loaded.
func (c *Connector) Capabilities() Capabilities { return c.caps }

// Name is the connector's accepted name.
func (c *Connector) Name() string { return c.name }

// Installation is the installation the connector runs as.
func (c *Connector) Installation() Installation { return c.installation }

// Version is the connector's own release, as it described itself.
func (c *Connector) Version() string { return c.version }

// SettingsSchema is what the connector declared an operator enters.
func (c *Connector) SettingsSchema() []Setting { return c.settings }

// Parse turns a payload the caller has already verified into typed events,
// each checked against its declared schema.
func (c *Connector) Parse(ctx context.Context, body []byte, headers map[string]string) ([]Event, error) {
	req := parseRequest{Body: body, Headers: headers}
	wire, err := c.client.parse(ctx, body, headers)
	recordCall(ctx, c.name, "parse", req, parseResponse{Events: wire}, err)
	if err != nil {
		return nil, fmt.Errorf("connector %q: parse: %w", c.name, err)
	}
	return c.checkEvents(wire)
}

// checkEvents checks each event against its declared schema.
func (c *Connector) checkEvents(wire []Event) ([]Event, error) {
	for _, e := range wire {
		schema, ok := c.eventTypes[e.Type]
		if !ok {
			return nil, fmt.Errorf("connector %q: event type %q: %w", c.name, e.Type, ErrUnknownName)
		}
		if err := validate(schema, e.Fields); err != nil {
			return nil, fmt.Errorf("connector %q: event %q: %w", c.name, e.Type, err)
		}
	}
	return wire, nil
}

// Resolve returns the target and effect of one concrete action.
func (c *Connector) Resolve(ctx context.Context, name string, input jsontext.Value) (Resolution, error) {
	declared, err := c.action(name, input)
	if err != nil {
		return Resolution{}, err
	}
	req := resolveRequest{Action: name, Input: input}
	res, err := c.client.resolve(ctx, name, input)
	recordCall(ctx, c.name, "resolve", req, res, err)
	if err != nil {
		return Resolution{}, fmt.Errorf("connector %q: resolve %q: %w", c.name, name, err)
	}
	// The immutable accepted manifest is the authority for action-wide safety
	// claims. Resolve may identify a disposable target only when the manifest
	// declares that classification; its own effect flags cannot grant it.
	res.Effect.ReadOnly = declared.effect.ReadOnly
	res.Target.Disposable = declared.effect.TargetDisposable && res.Target.Disposable
	// What the action declared holds for every input. A resolution can add a
	// privileged effect for this input but can't remove one or declare none
	// for an action that never declared.
	res.Effect.Privileged = PrivilegedEffects{
		Declared:        declared.effect.Privileged.Declared,
		PrivilegeChange: declared.effect.Privileged.PrivilegeChange || res.Effect.Privileged.PrivilegeChange,
		SecretAccess:    declared.effect.Privileged.SecretAccess || res.Effect.Privileged.SecretAccess,
	}
	return res, nil
}

// Invoke runs one judged action and returns its output verbatim. A
// call whose digest differs from the judged one is refused.
func (c *Connector) Invoke(ctx context.Context, inv Invocation) (string, error) {
	a, err := c.action(inv.Action, inv.Input)
	if err != nil {
		return "", err
	}
	if !a.idempotent {
		return "", fmt.Errorf("connector %q: action %q: %w", c.name, inv.Action, ErrNotIdempotent)
	}
	inv.Input = Canonical(inv.Input)
	digest := Digest(inv.Action, inv.Input)
	if inv.Digest != "" && inv.Digest != digest {
		return "", fmt.Errorf("connector %q: action %q: %w", c.name, inv.Action, ErrDigestMismatch)
	}
	if c.runner != "" {
		return c.invokeRemote(ctx, inv, digest)
	}
	req := invokeRequest{Action: inv.Action, Input: inv.Input, IdempotencyKey: inv.IdempotencyKey, Digest: digest}
	resp, err := c.client.invoke(ctx, req)
	recordCall(ctx, c.name, "invoke", req, resp, err)
	if errors.Is(err, pkghost.ErrDigestMismatch) {
		return "", fmt.Errorf("connector %q: action %q: %w: %w", c.name, inv.Action, ErrDigestMismatch, err)
	}
	if err != nil {
		return "", fmt.Errorf("connector %q: invoke %q: %w", c.name, inv.Action, err)
	}
	if resp.OutcomeUnknown {
		return "", fmt.Errorf("connector %q: action %q: %w: %s", c.name, inv.Action, ErrOutcomeUnknown, resp.Output)
	}
	if resp.Pending {
		return resp.Output, fmt.Errorf("connector %q: action %q: %w: %s", c.name, inv.Action, ErrPending, resp.Output)
	}
	return resp.Output, nil
}

// Lookup answers a read-only question and returns the answer verbatim. found
// is false when the connector found nothing, which callers report as a finding.
func (c *Connector) Lookup(ctx context.Context, name string, input jsontext.Value) (string, bool, error) {
	l, ok := c.lookups[name]
	if !ok {
		return "", false, fmt.Errorf("connector %q: lookup %q: %w", c.name, name, ErrUnknownName)
	}
	if err := validate(l.input, input); err != nil {
		return "", false, fmt.Errorf("connector %q: lookup %q: %w", c.name, name, err)
	}
	req := lookupRequest{Lookup: name, Input: input}
	resp, err := c.client.lookup(ctx, name, input)
	recordCall(ctx, c.name, "lookup", req, resp, err)
	if err != nil {
		return "", false, fmt.Errorf("connector %q: lookup %q: %w", c.name, name, err)
	}
	return resp.Output, resp.Found, nil
}

func (c *Connector) action(name string, input jsontext.Value) (action, error) {
	a, ok := c.actions[name]
	if !ok {
		return action{}, fmt.Errorf("connector %q: action %q: %w", c.name, name, ErrUnknownName)
	}
	if err := validate(a.input, input); err != nil {
		return action{}, fmt.Errorf("connector %q: action %q: %w", c.name, name, err)
	}
	return a, nil
}

// Digest identifies one concrete action: its name and its exact input. The
// connector SDK computes the same digest over what it ran.
func Digest(action string, input jsontext.Value) string { return pkghost.Digest(action, input) }

// Canonical is the form an input is hashed and sent in; see pkghost.Canonical.
func Canonical(input jsontext.Value) jsontext.Value { return pkghost.Canonical(input) }

func schemaOrEmpty(raw []byte) jsontext.Value {
	if len(raw) == 0 {
		return jsontext.Value(`{}`)
	}
	return jsontext.Value(raw)
}

func compile(raw []byte) (*jsonschema.Resolved, error) {
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	return resolved, nil
}

func validate(schema *jsonschema.Resolved, raw jsontext.Value) error {
	if len(raw) == 0 {
		raw = jsontext.Value(`{}`)
	}
	var instance any
	if err := json.Unmarshal(raw, &instance); err != nil {
		return fmt.Errorf("payload is not JSON: %w", err)
	}
	if err := schema.Validate(instance); err != nil {
		return fmt.Errorf("payload doesn't match its schema: %w", err)
	}
	return nil
}
