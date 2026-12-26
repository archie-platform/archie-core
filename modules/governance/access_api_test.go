package governance

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// fakePolicies applies the same validation and lockout rule as the module's
// store-backed methods, against policies held in memory.
type fakePolicies struct {
	stored  []Policy
	puts    []Policy
	deletes []Policy
	org     []Principal
}

func (f *fakePolicies) ListPolicies(context.Context) ([]Policy, error) { return f.stored, nil }

func (f *fakePolicies) PutPolicy(ctx context.Context, p Policy) (int64, error) {
	err := CheckPolicyChange(ctx, f.stored, func(cur []Policy) []Policy {
		return append(slices.DeleteFunc(cur, func(c Policy) bool { return samePolicy(c, p) }), p)
	}, []Org{{ID: DefaultOrgID}}, func(context.Context, OrgID) ([]Principal, error) { return f.org, nil })
	if err != nil {
		return 0, err
	}
	f.puts = append(f.puts, p)
	return 1, nil
}

func (f *fakePolicies) DeletePolicy(_ context.Context, p Policy) error {
	f.deletes = append(f.deletes, p)
	return nil
}

// TestAccessVocabularyResolvesEveryDecisionDecider guards that every policy ID
// the shipped chain puts in a decision resolves to a label and description in
// the vocabulary, and that a custom stored policy appears there too.
func TestAccessVocabularyResolvesEveryDecisionDecider(t *testing.T) {
	owner := actor("root", RoleOwner)
	custom := Policy{ID: "dev-approve", Level: LevelOrg, OrgID: DefaultOrgID, Text: `permit(principal, action == Archie::Action::"approve", resource);`}
	stored := append(ShippedOrgPolicies(DefaultOrgID), ShippedOrgPolicies("acme")...)
	stored = append(stored, ShippedInstancePolicies()...)
	stored = append(stored, custom)
	f := &fakePolicies{stored: stored, org: []Principal{owner}}
	reply, err := policyRoutes(f).listVocabulary(signedIn(t.Context(), owner), nil)
	if err != nil {
		t.Fatalf("list vocabulary: %v", err)
	}
	terms := map[policyTermKey]policyTerm{}
	for _, term := range reply.Body.Policies {
		if term.Label == "" || term.Description == "" {
			t.Errorf("term %q has no label or description: %+v", term.ID, term)
		}
		terms[policyTermKey{term.ID, term.Level}] = term
	}
	if _, ok := terms[policyTermKey{custom.ID, custom.Level}]; !ok {
		t.Fatalf("custom policy %q is missing from the vocabulary", custom.ID)
	}
	engine := NewEngine(stored)
	admin := Principal{
		IdentityID: "root", Org: DefaultOrgID,
		Memberships: []Membership{{IdentityID: "root", OrgID: DefaultOrgID, Role: RoleOwner}},
	}
	otherOwner := Principal{
		IdentityID: "pat", Org: "acme",
		Memberships: []Membership{{IdentityID: "pat", OrgID: "acme", Role: RoleOwner}},
	}
	decisions := []Decision{
		engine.Authorize(t.Context(), admin, ActionRead, Resource{Kind: KindInstance}, AccessContext{}),
		engine.Authorize(t.Context(), admin, ActionReadAudit, Resource{Kind: KindAudit, Org: DefaultOrgID}, AccessContext{}),
		engine.Authorize(t.Context(), admin, ActionApprove, Resource{Kind: KindApproval, Org: DefaultOrgID}, AccessContext{}),
		engine.Authorize(t.Context(), otherOwner, ActionRead, Resource{Kind: KindWorkflow, Org: "acme"}, AccessContext{}),
	}
	for _, d := range decisions {
		for _, dec := range d.Deciders {
			if _, ok := terms[policyTermKey{dec.ID, dec.Level}]; !ok {
				t.Errorf("decision decider %q at %s is missing from the vocabulary", dec.ID, dec.Level)
			}
		}
	}
}

func policyRoutes(f *fakePolicies) *accessAPI {
	sec := elevatedCapability("root", "pat")
	return &accessAPI{policies: f, sec: newSecurityAdmin(sec, fakeConfirmer{}, nil, slog.New(slog.DiscardHandler)), log: slog.New(slog.DiscardHandler)}
}

// TestPolicyEdits guards what a policy edit may do: an invalid policy is
// refused with the Cedar error and never stored, a change that leaves no owner
// able to manage policies is refused, and a policy lands in the caller's own
// organisation, with instance policies reserved for the instance owner.
func TestPolicyEdits(t *testing.T) {
	owner := actor("root", RoleOwner)
	otherOrgOwner := Principal{
		IdentityID: "pat", Kind: KindUser, Org: "acme",
		Memberships: []Membership{{IdentityID: "pat", OrgID: "acme", Role: RoleOwner}},
	}
	withOwner := func() *fakePolicies {
		return &fakePolicies{stored: ShippedOrgPolicies(DefaultOrgID), org: []Principal{owner}}
	}
	policy := func(level Level, id, text string) Policy {
		return Policy{ID: id, Level: level, OrgID: "elsewhere", Text: text}
	}
	const harmless = `permit(principal, action == Archie::Action::"read", resource);`

	tests := []struct {
		name      string
		by        Principal
		policy    Policy
		want      int
		wantError string
		stored    bool
		wantOrg   OrgID
	}{
		{name: "a valid policy", by: owner, policy: policy(LevelOrg, "p", harmless), want: http.StatusOK, stored: true, wantOrg: DefaultOrgID},
		{name: "text that does not compile", by: owner, policy: policy(LevelOrg, "p", `permit(principal, action == Archie::Action::"nope", resource);`), want: http.StatusBadRequest, wantError: "nope"},
		{name: "no policy text", by: owner, policy: policy(LevelOrg, "p", " "), want: http.StatusBadRequest, wantError: "no text"},
		{name: "a forbid that locks owners out", by: owner, policy: policy(LevelOrg, "lock", `forbid(principal, action == Archie::Action::"manage_policies", resource);`), want: http.StatusConflict},
		{name: "an instance policy by an instance owner", by: owner, policy: policy(LevelInstance, "i", `permit(principal, action, resource);`), want: http.StatusOK, stored: true},
		{name: "an instance policy by another organisation's owner", by: otherOrgOwner, policy: policy(LevelInstance, "i", harmless), want: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := withOwner()
			_, err := policyRoutes(f).putPolicy(signedIn(t.Context(), tt.by), &policyInput{Body: tt.policy})
			if got := status(t, err); got != tt.want {
				t.Fatalf("status = %d (%v), want %d", got, err, tt.want)
			}
			if tt.wantError != "" && !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("error %q does not carry the Cedar error %q", err, tt.wantError)
			}
			if stored := len(f.puts) > 0; stored != tt.stored {
				t.Fatalf("stored = %v, want %v", stored, tt.stored)
			}
			if tt.wantOrg != "" && f.puts[0].OrgID != tt.wantOrg {
				t.Fatalf("policy stored for org %q, want %q", f.puts[0].OrgID, tt.wantOrg)
			}
		})
	}
}

// TestShippedPolicyDeletion guards that a shipped org policy is edited and
// never deleted, because an org without an active org policy denies every
// request. A policy an operator created is deleted as usual.
func TestShippedPolicyDeletion(t *testing.T) {
	owner := actor("root", RoleOwner)
	const harmless = `permit(principal, action == Archie::Action::"read", resource);`
	shipped := ShippedRolePolicies(DefaultOrgID)[0]
	instanceShipped := ShippedInstancePolicies()[0]
	custom := Policy{ID: "custom", Level: LevelOrg, OrgID: DefaultOrgID, Text: harmless}
	sameIDInstance := Policy{ID: shipped.ID, Level: LevelInstance, Text: harmless}
	edited := shipped
	edited.Text = harmless

	tests := []struct {
		name        string
		delete      *Policy
		put         *Policy
		want        int
		wantDeleted bool
		wantPut     bool
	}{
		{name: "delete a shipped policy", delete: &shipped, want: http.StatusConflict},
		{name: "delete an operator policy", delete: &custom, want: http.StatusOK, wantDeleted: true},
		{name: "delete an instance policy that reuses an org shipped ID", delete: &sameIDInstance, want: http.StatusOK, wantDeleted: true},
		{name: "delete a shipped instance policy", delete: &instanceShipped, want: http.StatusConflict},
		{name: "edit a shipped policy", put: &edited, want: http.StatusOK, wantPut: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakePolicies{stored: ShippedOrgPolicies(DefaultOrgID), org: []Principal{owner}}
			routes := policyRoutes(f)
			ctx := signedIn(t.Context(), owner)
			var err error
			if tt.delete != nil {
				_, err = routes.deletePolicy(ctx, &policyInput{Body: *tt.delete})
			} else {
				_, err = routes.putPolicy(ctx, &policyInput{Body: *tt.put})
			}
			if got := status(t, err); got != tt.want {
				t.Fatalf("status = %d (%v), want %d", got, err, tt.want)
			}
			if deleted := len(f.deletes) > 0; deleted != tt.wantDeleted {
				t.Fatalf("deleted = %v, want %v", deleted, tt.wantDeleted)
			}
			if put := len(f.puts) > 0; put != tt.wantPut {
				t.Fatalf("put = %v, want %v", put, tt.wantPut)
			}
		})
	}
}
