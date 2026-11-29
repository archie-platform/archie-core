package archie

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"testing"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/governance"
)

// operator authenticates every request as an instance administrator.
type operator struct{}

func (operator) Authenticate(ctx context.Context, _ *http.Request) (context.Context, bool, error) {
	return ctx, true, nil
}

// refuses answers every Allow with err and records what it was asked.
type refuses struct {
	err   error
	asked []string
}

func (r *refuses) Allow(_ context.Context, action, kind string) error {
	r.asked = append(r.asked, action+" "+kind)
	return r.err
}

// publicOperations are the only operations a caller reaches without a
// credential: sign-in, setup and the auth status the sign-in page reads.
var publicOperations = []string{
	"begin-oidc-sign-in", "begin-passkey-sign-in", "complete-runner-job", "finish-oidc-sign-in", "finish-passkey-sign-in",
	"get-auth-status", "lease-runner-job", "log-runner-job", "oidc-backchannel-logout", "recover-account",
	"register-runner", "set-up-account", "sign-in", "sign-out",
}

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// TestEveryOperationIsAuthorized guards deny-by-default across every module's
// routes. Each registered operation is either one of the named public
// operations or declares a valid action and resource kind, and a request that
// fails the grant, or that cannot be decided, is refused before its handler
// runs. The handlers here have nothing behind them, so one that ran would
// panic.
func TestEveryOperationIsAuthorized(t *testing.T) {
	probe := &refuses{err: httpapi.ErrDenied}
	mux, api := emptyAPI(operator{}, probe)
	routes := httpapi.Routes(api)
	if len(routes) < 100 {
		t.Fatalf("only %d operations registered", len(routes))
	}

	var public []string
	for _, route := range routes {
		if route.Access.IsPublic() {
			public = append(public, route.ID)
			continue
		}
		action, kind, ok := route.Access.Declared()
		if !ok {
			t.Errorf("%s declares no access", route.ID)
			continue
		}
		if err := governance.Action(action).Validate(); err != nil || kind == "" {
			t.Errorf("%s declares %q on %q", route.ID, action, kind)
		}
	}
	slices.Sort(public)
	if !slices.Equal(public, publicOperations) {
		t.Errorf("public operations = %v, want %v", public, publicOperations)
	}

	for _, tt := range []struct {
		name string
		err  error
		want int
	}{
		{"a failing grant", httpapi.ErrDenied, http.StatusForbidden},
		{"an unavailable policy chain", httpapi.ErrUnavailable, http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, route := range routes {
				action, kind, ok := route.Access.Declared()
				if !ok {
					continue
				}
				probe.err, probe.asked = tt.err, nil
				req := httptest.NewRequestWithContext(t.Context(), route.Method, pathParam.ReplaceAllString(route.Path, "x"), nil)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != tt.want {
					t.Errorf("%s: status = %d, want %d", route.ID, rec.Code, tt.want)
				}
				if want := []string{action + " " + kind}; !slices.Equal(probe.asked, want) {
					t.Errorf("%s: decided on %v, want %v", route.ID, probe.asked, want)
				}
			}
		})
	}
}

// member authenticates as an org member, not an instance administrator.
type member struct{}

func (member) Authenticate(ctx context.Context, _ *http.Request) (context.Context, bool, error) {
	return ctx, false, nil
}

// TestRouteGuardMatrix pins which operations still carry the instance-admin
// gate: org-scoped operations are decided by the policy chain alone, so the
// shipped role policies give viewers reads and developers edits, and only
// instance-level operations require an instance administrator. A refusing
// chain distinguishes the gates: the admin gate refuses without asking the
// chain, a policy refusal asks first.
func TestRouteGuardMatrix(t *testing.T) {
	probe := &refuses{err: httpapi.ErrDenied}
	mux, api := emptyAPI(member{}, probe)
	for _, route := range httpapi.Routes(api) {
		if route.Access.IsPublic() {
			continue
		}
		action, kind, ok := route.Access.Declared()
		if !ok {
			continue
		}
		if got := route.Access.RequiresInstanceAdmin(); got != (kind == string(governance.KindInstance)) {
			t.Errorf("%s (kind %s): requires instance admin = %v, want %v", route.ID, kind, got, kind == string(governance.KindInstance))
		}
		probe.asked = nil
		req := httptest.NewRequestWithContext(t.Context(), route.Method, pathParam.ReplaceAllString(route.Path, "x"), nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want %d", route.ID, rec.Code, http.StatusForbidden)
		}
		if kind == string(governance.KindInstance) {
			if len(probe.asked) != 0 {
				t.Errorf("%s: refused by the chain %v, want the instance-admin gate", route.ID, probe.asked)
			}
			continue
		}
		if want := []string{action + " " + kind}; !slices.Equal(probe.asked, want) {
			t.Errorf("%s: decided on %v, want %v", route.ID, probe.asked, want)
		}
	}
}

// TestUnwiredAuthorizerRefuses guards the boot order: until the policy chain
// is wired, an authorised operation is refused rather than let through.
func TestUnwiredAuthorizerRefuses(t *testing.T) {
	settings := &governance.Module{}
	if err := settings.Allow(governance.WithPrincipal(t.Context(), governance.SharedTokenOwner()), "read", "run"); !errors.Is(err, httpapi.ErrUnavailable) {
		t.Fatalf("Allow with no chain = %v, want %v", err, httpapi.ErrUnavailable)
	}
}
