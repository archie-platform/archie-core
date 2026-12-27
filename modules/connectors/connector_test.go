package connectors

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
)

// fakeClient is a connector that declares one action and answers invoke as
// told, so the host's checks can be driven directly.
type fakeClient struct {
	connectorClient
	readOnly         bool
	targetDisposable bool
	idempotent       bool
	// mismatch makes the package refuse the call for a digest other than the
	// judged one.
	mismatch bool
	unknown  bool
	pending  bool
	invoked  int
}

type resolvingClient struct {
	*fakeClient
	resolution Resolution
}

func (f *resolvingClient) resolve(context.Context, string, jsontext.Value) (Resolution, error) {
	return f.resolution, nil
}

func (f *fakeClient) describe() description {
	return description{actions: []actionDecl{{
		Name: "delete", Schema: jsontext.Value(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`),
		effect:     Effect{ReadOnly: f.readOnly, TargetDisposable: f.targetDisposable, Reversibility: Recoverable},
		idempotent: f.idempotent,
	}}}
}

func (f *fakeClient) invoke(context.Context, invokeRequest) (invokeResponse, error) {
	f.invoked++
	if f.mismatch {
		return invokeResponse{}, pkghost.ErrDigestMismatch
	}
	return invokeResponse{Output: `{"deleted":3}`, OutcomeUnknown: f.unknown, Pending: f.pending}, nil
}

func TestScriptedEffectCarriesVerifiedTargetClassification(t *testing.T) {
	got := effectOf(pkghost.Effect{ReadOnly: true, TargetDisposable: true})
	if !got.ReadOnly || !got.TargetDisposable {
		t.Fatalf("effect = %+v, want both accepted classifications", got)
	}
}

// TestInvokeRunsOnlyTheJudgedAction guards R18 and 2.5's checks at the
// connector boundary: input that breaks the declared schema never reaches the
// connector, an action with external effects is refused unless the connector
// honours idempotency keys, a package that refuses the judged digest is
// reported as a mismatch, and an unconfirmed outcome is
// reported as unknown rather than success.
func TestInvokeRunsOnlyTheJudgedAction(t *testing.T) {
	good := jsontext.Value(`{"path":"/tmp/runner"}`)
	tests := []struct {
		name        string
		client      *fakeClient
		input       jsontext.Value
		wantErr     error
		wantAnyErr  bool
		wantInvoked int
	}{
		{name: "matching digest returns the output", client: &fakeClient{idempotent: true}, input: good, wantInvoked: 1},
		{name: "a package refusing the digest is a mismatch", client: &fakeClient{idempotent: true, mismatch: true}, input: good, wantErr: ErrDigestMismatch, wantInvoked: 1},
		{name: "external effects without idempotency are refused before running", client: &fakeClient{}, input: good, wantErr: ErrNotIdempotent},
		{name: "read-only actions still need idempotency", client: &fakeClient{readOnly: true}, input: good, wantErr: ErrNotIdempotent},
		{name: "an unconfirmed outcome is unknown", client: &fakeClient{idempotent: true, unknown: true}, input: good, wantErr: ErrOutcomeUnknown, wantInvoked: 1},
		{name: "a still-running action is pending", client: &fakeClient{idempotent: true, pending: true}, input: good, wantErr: ErrPending, wantInvoked: 1},
		{name: "input breaking the schema never reaches the connector", client: &fakeClient{idempotent: true}, input: jsontext.Value(`{"path":7}`), wantAnyErr: true, wantInvoked: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := open("fake", tt.client)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			out, err := c.Invoke(t.Context(), Invocation{Action: "delete", Input: tt.input, IdempotencyKey: "run:1"})
			wantOK := tt.wantErr == nil && !tt.wantAnyErr
			switch {
			case wantOK && err != nil:
				t.Fatalf("Invoke: %v", err)
			case !wantOK && err == nil:
				t.Fatal("Invoke succeeded, want an error")
			case tt.wantErr != nil && !errors.Is(err, tt.wantErr):
				t.Fatalf("Invoke error = %v, want %v", err, tt.wantErr)
			}
			if wantOK && out != `{"deleted":3}` {
				t.Fatalf("output = %q, want the connector's own %q", out, `{"deleted":3}`)
			}
			if tt.client.invoked != tt.wantInvoked {
				t.Fatalf("connector invoked %d times, want %d", tt.client.invoked, tt.wantInvoked)
			}
		})
	}
}

// TestResolveCannotPromoteUnverifiedSafetyClaims guards the effect boundary:
// a resolver cannot turn a changing action into a read-only or disposable one.
func TestResolveCannotPromoteUnverifiedSafetyClaims(t *testing.T) {
	client := &resolvingClient{
		fakeClient: &fakeClient{idempotent: true},
		resolution: Resolution{
			Target: Target{Kind: "host", ID: "production", Disposable: true},
			Effect: Effect{ReadOnly: true},
		},
	}
	c, err := open("fake", client)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	got, err := c.Resolve(t.Context(), "delete", jsontext.Value(`{"path":"/data"}`))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Effect.ReadOnly {
		t.Fatal("resolver promoted a changing action to read-only")
	}
	if got.Target.Disposable {
		t.Fatal("resolver marked an unverified target disposable")
	}
}

// TestResolveKeepsOperatorVerifiedSafetyClaims guards the accepted declaration:
// the extension cannot override the operator's read-only or disposable decision.
func TestResolveKeepsOperatorVerifiedSafetyClaims(t *testing.T) {
	client := &resolvingClient{
		fakeClient: &fakeClient{readOnly: true, targetDisposable: true, idempotent: true},
		resolution: Resolution{Target: Target{Kind: "test", ID: "scratch", Disposable: true}},
	}
	c, err := open("fake", client)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	got, err := c.Resolve(t.Context(), "delete", jsontext.Value(`{"path":"scratch"}`))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !got.Effect.ReadOnly || !got.Target.Disposable {
		t.Fatalf("Resolve = %+v, want the operator-verified claims retained", got)
	}
}
