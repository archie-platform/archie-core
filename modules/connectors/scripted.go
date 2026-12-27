package connectors

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// A scripted installation runs a package's script in-process. It is served to
// Connector as a connectorClient, so events, runs and judgement reach it
// through the Connector.

// tickEvery is how often a package's tick runs until it asks for another
// interval through schedule().
const tickEvery = time.Minute

type scriptedClient struct {
	pkg      *pkghost.Package
	closer   io.Closer
	hf       *pkghost.HostFunctions
	man      *pkghost.Manifest
	secrets  map[string]string
	state    pkghost.StateStore
	interval atomic.Int64
}

var _ connectorClient = (*scriptedClient)(nil)

// Secret reads a credential the installation holds for a granted reference.
func (c *scriptedClient) Secret(_ context.Context, ref string) ([]byte, error) {
	v, ok := c.secrets[ref]
	if !ok {
		return nil, fmt.Errorf("the installation holds no credential for %q", ref)
	}
	return []byte(v), nil
}

// Every is the schedule host function: how often core calls tick.
func (c *scriptedClient) Every(_ context.Context, d time.Duration) error {
	c.interval.Store(int64(d))
	return nil
}

func (c *scriptedClient) close() {
	c.hf.CloseConns()
	if c.closer != nil {
		_ = c.closer.Close()
	}
}

func (c *scriptedClient) describe() description {
	m := c.man
	d := description{
		version: m.Version, listens: m.Capabilities.Tick, targetFacts: m.Capabilities.TargetFacts, linkURL: m.LinkURL,
		keyFields: append([]string(nil), m.KeyFields...),
	}
	if m.Webhook != nil {
		d.webhook = &Webhook{
			Scheme: m.Webhook.Scheme, Header: m.Webhook.Header, Prefix: m.Webhook.Prefix,
			Encoding: m.Webhook.Encoding, Secret: m.Webhook.Secret,
		}
	}
	for _, s := range m.Settings {
		d.settings = append(d.settings, runtimeSetting(s, true))
	}
	for _, e := range m.Events {
		d.events = append(d.events, Capability{Name: e.Name, Schema: schemaOrEmpty(e.Schema)})
	}
	for _, o := range m.Operations {
		capability := Capability{Name: o.Name, Description: o.Description, Schema: schemaOrEmpty(o.Input)}
		switch o.Class {
		case pkghost.ClassAction:
			d.actions = append(d.actions, actionDecl{Capability: capability, effect: effectOf(o.Effect), idempotent: o.Idempotent})
		case pkghost.ClassLookup:
			d.lookups = append(d.lookups, lookupDecl{Capability: capability, effect: effectOf(o.Effect)})
		case pkghost.ClassDelivery:
			d.deliveries = append(d.deliveries, capability)
		}
		// A secret operation is served to secret engines, never offered to an
		// agent, so the description leaves it out.
	}
	return d
}

// effectOf is the effect a package declared, which states its privileged
// effects either way.
func effectOf(e pkghost.Effect) Effect {
	r := ReversibilityUnspecified
	switch e.Reversibility {
	case pkghost.UndoneAutomatically:
		r = UndoneAutomatically
	case pkghost.Recoverable:
		r = Recoverable
	case pkghost.Irreversible:
		r = Irreversible
	}
	return Effect{
		ReadOnly: e.ReadOnly, TargetDisposable: e.TargetDisposable, Reversibility: r, Summary: e.Summary,
		Privileged: PrivilegedEffects{Declared: true, PrivilegeChange: e.PrivilegeChange, SecretAccess: e.SecretAccess},
	}
}

func (c *scriptedClient) parse(ctx context.Context, body []byte, headers map[string]string) ([]Event, error) {
	// The events module has verified the source's delivery before it asks for a
	// parse, so the script's intake is called on a verified payload.
	events, err := c.pkg.IntakeVerified(ctx, body, headers)
	if err != nil {
		return nil, err
	}
	return eventsOf(events), nil
}

func eventsOf(events []pkghost.Event) []Event {
	out := make([]Event, 0, len(events))
	for _, e := range events {
		out = append(out, Event{Type: e.Type, SourceEventID: e.SourceEventID, Fields: e.Fields, LinkKey: e.LinkKey, OccurredAt: e.OccurredAt})
	}
	return out
}

func (c *scriptedClient) resolve(ctx context.Context, action string, input jsontext.Value) (Resolution, error) {
	res, err := c.pkg.Resolve(ctx, action, input)
	if err != nil {
		return Resolution{}, err
	}
	t := res.Target
	return Resolution{Target: Target{Kind: t.Kind, ID: t.ID, Environment: t.Environment, Disposable: t.Disposable}, Effect: effectOf(res.Effect)}, nil
}

func (c *scriptedClient) invoke(ctx context.Context, req invokeRequest) (invokeResponse, error) {
	out, err := c.pkg.Run(ctx, pkghost.Call{Operation: req.Action, Input: req.Input, IdempotencyKey: req.IdempotencyKey, Digest: req.Digest})
	if err != nil {
		return invokeResponse{}, err
	}
	// Run refused any call whose digest differed from the judged one, so what
	// ran is what was judged.
	return invokeResponse{Output: out.Value, OutcomeUnknown: out.OutcomeUnknown, Pending: out.Pending}, nil
}

func (c *scriptedClient) lookup(ctx context.Context, name string, input jsontext.Value) (lookupResponse, error) {
	out, err := c.pkg.Run(ctx, pkghost.Call{Operation: name, Input: input, Digest: pkghost.Digest(name, input)})
	if err != nil {
		return lookupResponse{}, err
	}
	return lookupResponse{Output: out.Value, Found: out.Value != ""}, nil
}

func (c *scriptedClient) deliver(ctx context.Context, req deliverRequest) (string, error) {
	out, err := c.pkg.Run(ctx, pkghost.Call{Operation: req.Delivery, Input: req.Input, IdempotencyKey: req.IdempotencyKey, Digest: pkghost.Digest(req.Delivery, req.Input)})
	if err != nil {
		return "", err
	}
	return out.Value, nil
}

func (c *scriptedClient) targetFacts(ctx context.Context, t Target) (TargetFacts, bool, error) {
	input, err := json.Marshal(map[string]any{"kind": t.Kind, "id": t.ID, "environment": t.Environment})
	if err != nil {
		return TargetFacts{}, false, err
	}
	out, err := c.pkg.Run(ctx, pkghost.Call{Operation: "target_facts", Input: input, Digest: pkghost.Digest("target_facts", input)})
	if err != nil {
		return TargetFacts{}, false, err
	}
	var facts struct {
		Found         bool   `json:"found"`
		OwnerIdentity string `json:"owner_identity"`
		DataClass     string `json:"data_class"`
		Count         int    `json:"count"`
	}
	if err := json.Unmarshal([]byte(out.Value), &facts, json.RejectUnknownMembers(true)); err != nil {
		return TargetFacts{}, false, fmt.Errorf("%w: %w", pkghost.ErrBadOutput, err)
	}
	return TargetFacts{OwnerIdentity: facts.OwnerIdentity, DataClass: facts.DataClass, Count: facts.Count}, facts.Found, nil
}

// listen runs the package's tick on its schedule and streams the events it
// finds. The package's own state, kept in the state store, carries its cursor.
func (c *scriptedClient) listen(ctx context.Context) (eventStream, error) {
	if !c.man.Capabilities.Tick {
		return nil, errors.New("the package declares no tick")
	}
	return &tickStream{c: c, ctx: ctx}, nil
}

type tickStream struct {
	c     *scriptedClient
	ctx   context.Context //nolint:containedctx // a stream lives as long as the call that opened it
	ran   bool
	ticks uint64
}

const tickStateKey = "tick_state"

// next waits for the next tick that finds events and returns them.
func (s *tickStream) next() ([]Event, string, error) {
	for {
		if s.ran {
			wait := time.Duration(s.c.interval.Load())
			select {
			case <-s.ctx.Done():
				return nil, "", s.ctx.Err()
			case <-time.After(wait):
			}
		}
		s.ran = true
		events, err := s.tick()
		if err != nil {
			return nil, "", err
		}
		if len(events) > 0 {
			s.ticks++
			return eventsOf(events), fmt.Sprint(s.ticks), nil
		}
	}
}

func (s *tickStream) tick() ([]pkghost.Event, error) {
	var state jsontext.Value
	if s.c.state != nil {
		v, found, err := s.c.state.Get(s.ctx, tickStateKey)
		if err != nil {
			return nil, err
		}
		if found {
			state = v
		}
	}
	events, next, err := s.c.pkg.Tick(s.ctx, state)
	if err != nil {
		return nil, err
	}
	if len(next) > 0 && s.c.state != nil {
		if err := s.c.state.Put(s.ctx, tickStateKey, next); err != nil {
			return nil, err
		}
	}
	return events, nil
}

// startScripted loads an installation of a scripted package: it compiles the
// script into a runtime of its own, binds the host functions the manifest's
// grants allow, and opens it as a Connector.
func (m *Module) startScripted(ctx context.Context, a store.Installed, spec Spec) (*Connector, error) {
	man, err := pkghost.ParseManifest(a.Manifest)
	if err != nil {
		return nil, err
	}
	source, err := m.packages.Script(ctx, a.VersionID)
	if err != nil {
		return nil, err
	}
	client, err := m.newScriptedClient(ctx, a, man, source, spec, m.packages.StateFor(a.ID, a.OrgID))
	if err != nil {
		return nil, err
	}
	c, err := open(a.PackageName, client)
	if err != nil {
		return nil, err
	}
	// A secret engine package answers the references that name its
	// installation, from the moment it is open.
	if a.Contract == store.ContractSecretEngine {
		m.serveEngine(a, client)
	}
	return c, nil
}

// newScriptedClient compiles the script into a runtime of its own, binds the
// host functions the manifest's grants allow and checks the script defines
// every handler the manifest needs.
func (m *Module) newScriptedClient(ctx context.Context, a store.Installed, man *pkghost.Manifest, source []byte, spec Spec, state pkghost.StateStore) (*scriptedClient, error) {
	return buildScriptedClient(ctx, scriptDeps{scripts: m.scripts, log: m.log, record: hostRecorder{m: m, id: a.ID.String()}}, a, man, source, spec, state)
}

// scriptDeps is what a scripted client needs from the host that runs it: the
// engine that compiles scripts, a logger and, when set, where host function
// calls are recorded.
type scriptDeps struct {
	scripts *script.Engine
	log     *slog.Logger
	record  pkghost.Recorder
}

// buildScriptedClient is newScriptedClient for any host: the server runs it
// for an installation, and a runner for the actions sent to it.
func buildScriptedClient(ctx context.Context, deps scriptDeps, a store.Installed, man *pkghost.Manifest, source []byte, spec Spec, state pkghost.StateStore) (*scriptedClient, error) {
	rt, err := deps.scripts.Load(ctx, a.PackageName, string(source))
	if err != nil {
		return nil, err
	}
	client := &scriptedClient{man: man, closer: rt, secrets: spec.Secrets, state: state}
	client.interval.Store(int64(tickEvery))
	hf := pkghost.NewHostFunctions(man, pkghost.Backends{
		Fetch: pkghost.HTTPFetcher{}, SSH: pkghost.SSHClient{}, Secrets: client, State: state, Schedule: client,
		Record: deps.record, Log: deps.log,
	}, pkghost.DefaultHostLimits)
	client.hf = hf
	if err := configureHostFunctions(hf, man, a, spec); err != nil {
		client.close()
		return nil, err
	}
	if err := hf.Bind(rt); err != nil {
		client.close()
		return nil, err
	}
	if client.pkg, err = pkghost.New(man, rt); err != nil {
		client.close()
		return nil, err
	}
	return client, nil
}

// configureHostFunctions gives the host functions what the administrator
// accepted for this installation: the fetch hosts and the ssh targets, both
// grants of the installation, and its settings.
func configureHostFunctions(hf *pkghost.HostFunctions, man *pkghost.Manifest, a store.Installed, spec Spec) error {
	if err := hf.AcceptHosts([]string(a.Egress)); err != nil {
		return err
	}
	if len(a.Dial) > 0 {
		var targets []pkghost.DialTarget
		if err := json.Unmarshal(a.Dial, &targets, json.RejectUnknownMembers(true)); err != nil {
			return fmt.Errorf("accepted ssh targets: %w", err)
		}
		if err := hf.Accept(targets); err != nil {
			return err
		}
	}
	hf.UseSettings(spec.Settings)
	return nil
}

// hostRecorder records each host function call in the audit trail.
type hostRecorder struct {
	m  *Module
	id string
}

func (h hostRecorder) Record(ctx context.Context, r pkghost.Record) {
	outcome := "success"
	if r.Outcome != pkghost.OutcomeOK {
		outcome = "failure"
	}
	audit.Emit(ctx, h.m.audit, h.m.log, audit.Event{
		Category: "extensions", Action: "host_call", ResourceKind: "installation", ResourceID: h.id,
		Outcome: outcome, Detail: r,
	})
}
