package governance

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"slices"
	"testing"
	"time"
)

// fakeSecurityAdmin holds the capability's grants and activations in memory.
type fakeSecurityAdmin struct {
	grants      map[IdentityID]bool
	activations map[string]SecurityAdminActivation
}

func (f *fakeSecurityAdmin) GrantSecurityAdmin(_ context.Context, _ OrgID, identity, _ IdentityID) error {
	f.grants[identity] = true
	return nil
}

func (f *fakeSecurityAdmin) RevokeSecurityAdmin(_ context.Context, _ OrgID, identity IdentityID) error {
	if !f.grants[identity] {
		return nil
	}
	if len(f.grants) == 1 {
		return ErrLastSecurityAdmin
	}
	delete(f.grants, identity)
	return nil
}

func (f *fakeSecurityAdmin) HoldsSecurityAdmin(_ context.Context, _ OrgID, identity IdentityID) (bool, error) {
	return f.grants[identity], nil
}

func (f *fakeSecurityAdmin) SecurityAdminActivation(_ context.Context, session string) (SecurityAdminActivation, bool, error) {
	a, ok := f.activations[session]
	return a, ok, nil
}

func (f *fakeSecurityAdmin) PutSecurityAdminActivation(_ context.Context, a SecurityAdminActivation) error {
	f.activations[a.Session] = a
	return nil
}

func (f *fakeSecurityAdmin) DeleteSecurityAdminActivation(_ context.Context, session string) error {
	delete(f.activations, session)
	return nil
}

// fakeConfirmer accepts every passkey assertion.
type fakeConfirmer struct{}

func (fakeConfirmer) BeginConfirmation(context.Context, string) (PasskeyCeremony, error) {
	return PasskeyCeremony{Token: "ceremony"}, nil
}

func (fakeConfirmer) Confirm(context.Context, string, []byte, string) error { return nil }

// activatedSessions is the session name request contexts carry in these tests.
func sessionName(p Principal) string { return "session-" + string(p.IdentityID) }

// signedIn returns a request context for p from a sign-in session.
func signedIn(ctx context.Context, p Principal) context.Context {
	return WithSessionKey(WithPrincipal(ctx, p), sessionName(p))
}

// elevatedCapability gives ids both the grant and an activation in their
// session, as an administrator who has just asserted their passkey holds.
func elevatedCapability(ids ...IdentityID) *fakeSecurityAdmin {
	sec := &fakeSecurityAdmin{grants: map[IdentityID]bool{}, activations: map[string]SecurityAdminActivation{}}
	now := time.Now()
	for _, id := range ids {
		session := sessionName(Principal{IdentityID: id})
		sec.grants[id] = true
		sec.activations[session] = SecurityAdminActivation{
			Session: session, IdentityID: id,
			ActivatedAt: now, ExpiresAt: now.Add(SecurityAdminTTL),
		}
	}
	return sec
}

func securityAdminLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// TestSecurityAdminGatesAdministration guards the split between ordinary
// instance administration and administration of the access policies: an owner
// is not enough on its own, the holder must activate the capability for the
// session the request came through, the activation lapses, a personal token can
// never activate it, and only a holder assigns it.
func TestSecurityAdminGatesAdministration(t *testing.T) {
	const harmless = `permit(principal, action == Archie::Action::"read", resource);`
	policy := Policy{ID: "custom", Level: LevelOrg, Text: harmless}
	owner := actor("root", RoleOwner)
	admin := actor("adm", RoleAdmin)

	// assign exercises the route that grants or revokes the capability instead
	// of a policy edit: nil leaves it alone, true grants it, false revokes it.
	grants := func(v bool) *bool { return &v }
	tests := []struct {
		name string
		by   Principal
		// granted holds the capability; activated is how long the session's
		// activation lasts, zero for none and a negative value for a lapsed one.
		granted   bool
		activated time.Duration
		// alsoGranted names a second holder of the capability.
		alsoGranted IdentityID
		// sessionless presents a credential that opens no sign-in session.
		sessionless bool
		assign      *bool
		// target is who the capability is assigned to; empty means "dev".
		target     IdentityID
		want       int
		wantEdit   bool
		wantGrant  bool
		wantAudits []string
	}{
		{name: "an owner without the capability is refused", by: owner, want: http.StatusForbidden},
		{name: "a holder without an activation is refused", by: owner, granted: true, want: http.StatusForbidden},
		{name: "a personal token can't act", by: owner, granted: true, sessionless: true, want: http.StatusForbidden},
		{
			name: "a holder with an activation edits the policy", by: owner, granted: true, activated: SecurityAdminTTL,
			want: http.StatusOK, wantEdit: true,
		},
		{
			name: "a lapsed activation is refused", by: owner, granted: true, activated: -time.Minute,
			want: http.StatusForbidden, wantAudits: []string{"security_admin.expire"},
		},
		{
			name: "a holder with an activation grants the capability", by: owner, granted: true, activated: SecurityAdminTTL,
			assign: grants(true), want: http.StatusOK, wantGrant: true, wantAudits: []string{"security_admin.grant"},
		},
		{name: "a non-holder can't grant the capability", by: admin, assign: grants(true), want: http.StatusForbidden},
		{
			name: "a holder revokes another administrator", by: owner, granted: true, alsoGranted: "dev",
			activated: SecurityAdminTTL, assign: grants(false), want: http.StatusOK,
			wantAudits: []string{"security_admin.revoke"},
		},
		{
			name: "revoking the last administrator is refused", by: owner, granted: true, activated: SecurityAdminTTL,
			assign: grants(false), target: owner.IdentityID, want: http.StatusConflict, wantGrant: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			sec := &fakeSecurityAdmin{grants: map[IdentityID]bool{}, activations: map[string]SecurityAdminActivation{}}
			if tt.granted {
				sec.grants[tt.by.IdentityID] = true
			}
			if tt.alsoGranted != "" {
				sec.grants[tt.alsoGranted] = true
			}
			if tt.activated != 0 {
				session := sessionName(tt.by)
				expires := now.Add(tt.activated)
				sec.activations[session] = SecurityAdminActivation{
					Session: session, IdentityID: tt.by.IdentityID,
					ActivatedAt: expires.Add(-SecurityAdminTTL), ExpiresAt: expires,
				}
			}
			var audits []string
			admin := newSecurityAdmin(sec, fakeConfirmer{}, func(_ context.Context, r AuditRecord) {
				audits = append(audits, r.Action)
				if r.Category != "governance" {
					t.Errorf("audit category = %q, want governance", r.Category)
				}
			}, securityAdminLogger())

			ctx := WithPrincipal(t.Context(), tt.by)
			if !tt.sessionless {
				ctx = WithSessionKey(ctx, sessionName(tt.by))
			}

			target := cmp.Or(tt.target, "dev")
			people := []Member{member(tt.by.IdentityID, roleOf(tt.by), LifecycleActive), member(target, RoleDeveloper, LifecycleActive)}
			var err error
			var edited bool
			if tt.assign != nil {
				api := &memberAPI{dir: &fakeDirectory{members: people}, sec: admin, log: securityAdminLogger()}
				in := &setSecurityAdminInput{ID: string(DefaultOrgID), Identity: string(target)}
				in.Body.Granted = *tt.assign
				_, err = api.setSecurityAdmin(ctx, in)
			} else {
				policies := &fakePolicies{stored: ShippedOrgPolicies(DefaultOrgID), org: []Principal{tt.by}}
				api := &accessAPI{policies: policies, sec: admin, log: securityAdminLogger()}
				_, err = api.putPolicy(ctx, &policyInput{Body: policy})
				edited = len(policies.puts) > 0
			}

			if got := status(t, err); got != tt.want {
				t.Fatalf("status = %d (%v), want %d", got, err, tt.want)
			}
			if edited != tt.wantEdit {
				t.Fatalf("policy edited = %v, want %v", edited, tt.wantEdit)
			}
			if tt.assign != nil {
				if granted := sec.grants[target]; granted != tt.wantGrant {
					t.Fatalf("capability held by %s = %v, want %v", target, granted, tt.wantGrant)
				}
			}
			for _, action := range tt.wantAudits {
				if !slices.Contains(audits, action) {
					t.Fatalf("audit actions = %v, want %s", audits, action)
				}
			}
		})
	}
}

// roleOf returns p's org-wide role.
func roleOf(p Principal) Role { return p.RoleIn(p.Org) }
