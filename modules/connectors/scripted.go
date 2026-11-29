package connectors

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	cpb "github.com/archie-platform/archie-core/internal/contracts/connector/v1"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// A scripted installation runs a package's script in-process. It is served to
// Connector as the connector client the go-plugin host serves, so events, runs
// and judgement reach it through the same Connector and neither path is
// special-cased above this file.

// tickEvery is how often a package's tick runs until it asks for another
// interval through schedule().
const tickEvery = time.Minute

type scriptedClient struct {
	pkg      *pkghost.Package
	hf       *pkghost.HostFunctions
	man      *pkghost.Manifest
	secrets  map[string]string
	state    pkghost.StateStore
	interval atomic.Int64
}

var _ cpb.ConnectorServiceClient = (*scriptedClient)(nil)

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

func (c *scriptedClient) close() { c.hf.CloseConns() }

func (c *scriptedClient) Configure(context.Context, *cpb.ConfigureRequest, ...grpc.CallOption) (*cpb.ConfigureResponse, error) {
	return &cpb.ConfigureResponse{}, nil
}

func (c *scriptedClient) Describe(context.Context, *cpb.DescribeRequest, ...grpc.CallOption) (*cpb.DescribeResponse, error) {
	m := c.man
	d := &cpb.DescribeResponse{
		Contract: contractVersion, Version: m.Version, Listens: m.Capabilities.Tick,
		TargetFacts: m.Capabilities.TargetFacts, LinksAccounts: m.LinkURL != "",
	}
	for _, s := range m.Settings {
		d.Settings = append(d.Settings, &cpb.Setting{
			Key: s.Key, Label: s.Label, Description: s.Description, Secret: s.Secret, Required: s.Required,
			Type: settingType(s.Type), Options: s.Options,
		})
	}
	for _, e := range m.Events {
		d.Events = append(d.Events, &cpb.EventType{Name: e.Name, Schema: e.Schema})
	}
	for _, o := range m.Operations {
		switch o.Class {
		case pkghost.ClassAction:
			d.Actions = append(d.Actions, &cpb.ActionType{
				Name: o.Name, Description: o.Description, InputSchema: o.Input, Effect: effectOf(o.Effect), Idempotent: o.Idempotent,
			})
		case pkghost.ClassLookup:
			d.Lookups = append(d.Lookups, &cpb.LookupType{Name: o.Name, Description: o.Description, InputSchema: o.Input, Effect: effectOf(o.Effect)})
		case pkghost.ClassDelivery:
			d.Deliveries = append(d.Deliveries, &cpb.DeliveryType{Name: o.Name, Description: o.Description, InputSchema: o.Input})
		}
		// A secret operation is served to secret engines, never offered to an
		// agent, so Describe leaves it out.
	}
	return d, nil
}

func settingType(t string) cpb.SettingType {
	switch t {
	case pkghost.SettingNumber:
		return cpb.SettingType_SETTING_TYPE_NUMBER
	case pkghost.SettingBoolean:
		return cpb.SettingType_SETTING_TYPE_BOOLEAN
	case pkghost.SettingSelect:
		return cpb.SettingType_SETTING_TYPE_SELECT
	}
	return cpb.SettingType_SETTING_TYPE_STRING
}

func effectOf(e pkghost.Effect) *cpb.Effect {
	r := cpb.Reversibility_REVERSIBILITY_UNSPECIFIED
	switch e.Reversibility {
	case pkghost.UndoneAutomatically:
		r = cpb.Reversibility_REVERSIBILITY_UNDONE_AUTOMATICALLY
	case pkghost.Recoverable:
		r = cpb.Reversibility_REVERSIBILITY_RECOVERABLE
	case pkghost.Irreversible:
		r = cpb.Reversibility_REVERSIBILITY_IRREVERSIBLE
	}
	return &cpb.Effect{
		ReadOnly: e.ReadOnly, Reversibility: r, Summary: e.Summary, EffectsDeclared: true,
		PrivilegeChange: e.PrivilegeChange, SecretAccess: e.SecretAccess,
	}
}

func (c *scriptedClient) Parse(ctx context.Context, in *cpb.ParseRequest, _ ...grpc.CallOption) (*cpb.ParseResponse, error) {
	// The events module has verified the source's delivery before it asks for a
	// parse, so the script's intake is called on a verified payload.
	events, err := c.pkg.IntakeVerified(ctx, in.GetBody(), in.GetHeaders())
	if err != nil {
		return nil, scriptedStatus(err)
	}
	return &cpb.ParseResponse{Events: wireEvents(events)}, nil
}

func wireEvents(events []pkghost.Event) []*cpb.Event {
	out := make([]*cpb.Event, 0, len(events))
	for _, e := range events {
		w := &cpb.Event{Type: e.Type, SourceEventId: e.SourceEventID, Fields: e.Fields, LinkKey: e.LinkKey}
		if !e.OccurredAt.IsZero() {
			w.OccurredAt = timestamppb.New(e.OccurredAt)
		}
		out = append(out, w)
	}
	return out
}

func (c *scriptedClient) Resolve(ctx context.Context, in *cpb.ResolveRequest, _ ...grpc.CallOption) (*cpb.ResolveResponse, error) {
	res, err := c.pkg.Resolve(ctx, in.GetAction(), in.GetInput())
	if err != nil {
		return nil, scriptedStatus(err)
	}
	t := res.Target
	return &cpb.ResolveResponse{
		Target: &cpb.Target{Kind: t.Kind, Id: t.ID, Environment: t.Environment, Disposable: t.Disposable},
		Effect: effectOf(res.Effect),
	}, nil
}

func (c *scriptedClient) Invoke(ctx context.Context, in *cpb.InvokeRequest, _ ...grpc.CallOption) (*cpb.InvokeResponse, error) {
	out, err := c.pkg.Run(ctx, pkghost.Call{Operation: in.GetAction(), Input: in.GetInput(), IdempotencyKey: in.GetIdempotencyKey(), Digest: in.GetDigest()})
	if err != nil {
		return nil, scriptedStatus(err)
	}
	// Run refused any call whose digest differed from the judged one, so what
	// ran is what was judged.
	return &cpb.InvokeResponse{Output: []byte(out.Value), ExecutedDigest: in.GetDigest(), OutcomeUnknown: out.OutcomeUnknown}, nil
}

func (c *scriptedClient) Lookup(ctx context.Context, in *cpb.LookupRequest, _ ...grpc.CallOption) (*cpb.LookupResponse, error) {
	out, err := c.pkg.Run(ctx, pkghost.Call{Operation: in.GetLookup(), Input: in.GetInput(), Digest: pkghost.Digest(in.GetLookup(), in.GetInput())})
	if err != nil {
		return nil, scriptedStatus(err)
	}
	return &cpb.LookupResponse{Output: []byte(out.Value), Found: out.Value != ""}, nil
}

func (c *scriptedClient) Deliver(ctx context.Context, in *cpb.DeliverRequest, _ ...grpc.CallOption) (*cpb.DeliverResponse, error) {
	out, err := c.pkg.Run(ctx, pkghost.Call{Operation: in.GetDelivery(), Input: in.GetInput(), IdempotencyKey: in.GetIdempotencyKey(), Digest: pkghost.Digest(in.GetDelivery(), in.GetInput())})
	if err != nil {
		return nil, scriptedStatus(err)
	}
	return &cpb.DeliverResponse{ExternalId: out.Value}, nil
}

func (c *scriptedClient) TargetFacts(ctx context.Context, in *cpb.TargetFactsRequest, _ ...grpc.CallOption) (*cpb.TargetFactsResponse, error) {
	t := in.GetTarget()
	input, err := json.Marshal(map[string]any{"kind": t.GetKind(), "id": t.GetId(), "environment": t.GetEnvironment()})
	if err != nil {
		return nil, scriptedStatus(err)
	}
	out, err := c.pkg.Run(ctx, pkghost.Call{Operation: "target_facts", Input: input, Digest: pkghost.Digest("target_facts", input)})
	if err != nil {
		return nil, scriptedStatus(err)
	}
	var facts struct {
		Found         bool   `json:"found"`
		OwnerIdentity string `json:"owner_identity"`
		DataClass     string `json:"data_class"`
		Count         int32  `json:"count"`
	}
	if err := json.Unmarshal([]byte(out.Value), &facts, json.RejectUnknownMembers(true)); err != nil {
		return nil, scriptedStatus(fmt.Errorf("%w: %w", pkghost.ErrBadOutput, err))
	}
	return &cpb.TargetFactsResponse{Found: facts.Found, OwnerIdentity: facts.OwnerIdentity, DataClass: facts.DataClass, Count: facts.Count}, nil
}

func (c *scriptedClient) LinkURL(_ context.Context, in *cpb.LinkURLRequest, _ ...grpc.CallOption) (*cpb.LinkURLResponse, error) {
	if c.man.LinkURL == "" {
		return nil, status.Error(codes.Unimplemented, "the package declares no link URL")
	}
	return &cpb.LinkURLResponse{Url: strings.Replace(c.man.LinkURL, "{code}", url.QueryEscape(in.GetCode()), 1)}, nil
}

// Listen runs the package's tick on its schedule and streams the events it
// finds. The package's own state, kept in the state store, carries its cursor.
func (c *scriptedClient) Listen(ctx context.Context, _ *cpb.ListenRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[cpb.ListenResponse], error) {
	if !c.man.Capabilities.Tick {
		return nil, status.Error(codes.Unimplemented, "the package declares no tick")
	}
	return &tickStream{c: c, ctx: ctx}, nil
}

type tickStream struct {
	grpc.ClientStream
	c     *scriptedClient
	ctx   context.Context //nolint:containedctx // a stream lives as long as the call that opened it
	ran   bool
	ticks uint64
}

const tickStateKey = "tick_state"

// Recv waits for the next tick that finds events and returns them.
func (s *tickStream) Recv() (*cpb.ListenResponse, error) {
	for {
		if s.ran {
			wait := time.Duration(s.c.interval.Load())
			select {
			case <-s.ctx.Done():
				return nil, s.ctx.Err()
			case <-time.After(wait):
			}
		}
		s.ran = true
		events, err := s.tick()
		if err != nil {
			return nil, err
		}
		if len(events) > 0 {
			s.ticks++
			return &cpb.ListenResponse{Events: wireEvents(events), Cursor: fmt.Sprint(s.ticks)}, nil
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

// scriptedStatus gives a package error the gRPC status the Connector reads: a
// call that can never succeed is rejected for good, so it isn't retried.
func scriptedStatus(err error) error {
	switch {
	case errors.Is(err, pkghost.ErrUndeclared), errors.Is(err, pkghost.ErrBadInput),
		errors.Is(err, pkghost.ErrDigestMismatch), errors.Is(err, pkghost.ErrNoIdempotencyKey),
		errors.Is(err, pkghost.ErrWebhookRejected), errors.Is(err, pkghost.ErrNotOffered):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, pkghost.ErrNotGranted):
		return status.Error(codes.PermissionDenied, err.Error())
	}
	return status.Error(codes.Unknown, err.Error())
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
	return open(ctx, a.PackageName, client, spec.Settings, spec.Secrets)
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
	client := &scriptedClient{man: man, secrets: spec.Secrets, state: state}
	client.interval.Store(int64(tickEvery))
	hf := pkghost.NewHostFunctions(man, pkghost.Backends{
		Fetch: pkghost.HTTPFetcher{}, SSH: pkghost.SSHClient{}, Secrets: client, State: state, Schedule: client,
		Record: deps.record, Log: deps.log,
	}, pkghost.DefaultHostLimits)
	client.hf = hf
	if err := configureHostFunctions(hf, man, a, spec); err != nil {
		return nil, err
	}
	if err := hf.Bind(rt); err != nil {
		return nil, err
	}
	if client.pkg, err = pkghost.New(man, rt); err != nil {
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
