package governance

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
)

// memberDirectory is what the members routes read and change.
type memberDirectory interface {
	ListMembers(context.Context, OrgID) ([]Member, error)
	GetMember(context.Context, OrgID, IdentityID) (MemberDetail, error)
	EnsureMembership(context.Context, Membership) error
	RemoveMembership(context.Context, Membership) error
	Get(context.Context, IdentityID) (Identity, error)
	ListInstanceIdentities(context.Context) ([]Identity, error)
	Apply(context.Context, IdentityID, int64, IdentityCommand, IdentityAudit) (Identity, error)
}

// personInviter creates the identity of a person who has not signed in yet and
// binds it to the subject their identity provider will assert.
type personInviter interface {
	ResolveSubject(context.Context, Subject) (Identity, error)
	Create(context.Context, Identity, IdentityAudit) (Identity, error)
	BindSubject(context.Context, IdentityID, Subject, IdentityAudit) error
	AuthenticationSettings(context.Context) (AuthenticationSettings, error)
}

// memberAPI serves the organisation's members. The route guard decides whether
// the caller may manage members at all; each handler then asks the policy chain
// again with the role being granted or changed, which is how the shipped
// policies keep an admin from creating or altering an owner.
type memberAPI struct {
	dir    memberDirectory
	people personInviter
	authz  func() Authorizer
	sec    *securityAdmin
	log    *slog.Logger
}

func (m *Module) members() *memberAPI {
	return &memberAPI{dir: m, people: m, authz: m.authz, sec: m.security(), log: m.log}
}

type membersBody struct {
	Members []Member `json:"members"`
}

// memberCandidate is the part of an identity needed to choose it as a member.
type memberCandidate struct {
	ID          IdentityID `json:"id" doc:"Identity ID"`
	Kind        Kind       `json:"kind" doc:"Identity kind"`
	DisplayName string     `json:"display_name" doc:"Name shown for the identity"`
}

type candidatesBody struct {
	Identities []memberCandidate `json:"identities"`
}

type membershipBody struct {
	Membership Membership `json:"membership"`
}

type memberPath struct {
	ID       string `path:"id" doc:"Organisation ID"`
	Identity string `path:"identity" doc:"Identity ID of the member"`
}

type setMemberInput struct {
	ID       string `path:"id" doc:"Organisation ID"`
	Identity string `path:"identity" doc:"Identity ID of the member"`
	Body     struct {
		Role      string `json:"role" doc:"The role to hold"`
		Workspace string `json:"workspace,omitempty" doc:"Scope the membership to this workspace; empty is organisation-wide"`
	}
}

type setSecurityAdminInput struct {
	ID       string `path:"id" doc:"Organisation ID"`
	Identity string `path:"identity" doc:"Identity ID of the member"`
	Body     struct {
		Granted bool `json:"granted" doc:"Whether the member holds security administration"`
	}
}

type memberSecurityAdminBody struct {
	Identity IdentityID `json:"identity"`
	Granted  bool       `json:"granted" doc:"Whether the member now holds security administration"`
}

type removeMemberInput struct {
	ID        string `path:"id" doc:"Organisation ID"`
	Identity  string `path:"identity" doc:"Identity ID of the member"`
	Workspace string `query:"workspace" doc:"Remove the membership scoped to this workspace; empty removes the organisation-wide one"`
}

type addMemberInput struct {
	ID   string `path:"id" doc:"Organisation ID"`
	Body struct {
		Subject     string `json:"subject,omitempty" doc:"The subject the identity provider asserts; give this or an email"`
		Email       string `json:"email,omitempty" doc:"The person's email; give this or a subject"`
		DisplayName string `json:"display_name,omitempty" doc:"Name shown for a new person; defaults to the email or subject"`
		Role        string `json:"role" doc:"The role to hold"`
		Workspace   string `json:"workspace,omitempty" doc:"Scope the membership to this workspace; empty is organisation-wide"`
	}
}

// RegisterAccess adds the organisation's members, its access policies and the
// record of refused requests.
func (m *Module) RegisterAccess(api huma.API) {
	tags := []string{"Access"}
	op := func(id, method, path, summary string, status int) huma.Operation {
		return huma.Operation{
			OperationID: id, Method: method, Path: path, Summary: summary,
			Tags: tags, DefaultStatus: status, MaxBodyBytes: 64 << 10,
		}
	}
	a := m.members()
	httpapi.Register(api, httpapi.Authorized(ActionRead, KindMember).Sensitive(), op("list-org-members", http.MethodGet, "/api/orgs/{id}/members", "List an organisation's members", 0), a.list)
	httpapi.Register(api, httpapi.Authorized(ActionRead, KindMember).Sensitive(), op("get-org-member", http.MethodGet, "/api/orgs/{id}/members/{identity}", "Get one member's detail in an organisation", 0), a.get)
	httpapi.Register(api, httpapi.Authorized(ActionManageMembers, KindMember).Sensitive(), op("list-org-member-candidates", http.MethodGet, "/api/orgs/{id}/member-candidates", "List active identities that can be added as members", 0), a.candidates)
	httpapi.Register(api, httpapi.Authorized(ActionManageMembers, KindMember), op("add-org-member", http.MethodPost, "/api/orgs/{id}/members", "Add a person by email or provider subject", http.StatusCreated), a.add)
	httpapi.Register(api, httpapi.Authorized(ActionManageMembers, KindMember), op("set-org-member", http.MethodPut, "/api/orgs/{id}/members/{identity}", "Give a member a role", 0), a.set)
	httpapi.Register(api, httpapi.Authorized(ActionManageMembers, KindMember), op("remove-org-member", http.MethodDelete, "/api/orgs/{id}/members/{identity}", "Remove a membership", http.StatusNoContent), a.remove)
	httpapi.Register(api, httpapi.Authorized(ActionManageMembers, KindMember), op("set-org-member-security-admin", http.MethodPut, "/api/orgs/{id}/members/{identity}/security-admin", "Grant or revoke security administration", 0), a.setSecurityAdmin)
	httpapi.Register(api, httpapi.Authorized(ActionManageMembers, KindMember), op("suspend-org-member", http.MethodPost, "/api/orgs/{id}/members/{identity}/suspend", "Suspend a member's identity", http.StatusNoContent), a.suspend)
	httpapi.Register(api, httpapi.Authorized(ActionManageMembers, KindMember), op("reactivate-org-member", http.MethodPost, "/api/orgs/{id}/members/{identity}/reactivate", "Reactivate a member's identity", http.StatusNoContent), a.reactivate)
	m.registerOrgAgents(api, a, op)
	m.registerPolicies(api, op)
	m.registerDecisions(api, op)
}

func (a *memberAPI) list(ctx context.Context, in *orgPath) (*httpapi.Reply[membersBody], error) {
	if _, err := actingOrg(ctx, OrgID(in.ID)); err != nil {
		return nil, err
	}
	values, err := a.dir.ListMembers(ctx, OrgID(in.ID))
	if err != nil {
		return nil, a.failed(ctx, "read the members", err)
	}
	return httpapi.OK(membersBody{Members: values}), nil
}

func (a *memberAPI) get(ctx context.Context, in *memberPath) (*httpapi.Reply[MemberDetail], error) {
	org, target := OrgID(in.ID), IdentityID(in.Identity)
	if _, err := actingOrg(ctx, org); err != nil {
		return nil, err
	}
	detail, err := a.dir.GetMember(ctx, org, target)
	if err != nil {
		return nil, a.failed(ctx, "read the member", err)
	}
	return httpapi.OK(detail), nil
}

// candidates lists the instance's active identities that have no
// organisation-wide membership. These are the identities offered when adding a
// member.
// The system identity is excluded because it cannot be a member.
func (a *memberAPI) candidates(ctx context.Context, in *orgPath) (*httpapi.Reply[candidatesBody], error) {
	if _, err := actingOrg(ctx, OrgID(in.ID)); err != nil {
		return nil, err
	}
	members, err := a.dir.ListMembers(ctx, OrgID(in.ID))
	if err != nil {
		return nil, a.failed(ctx, "read the members", err)
	}
	all, err := a.dir.ListInstanceIdentities(ctx)
	if err != nil {
		return nil, a.failed(ctx, "read the identities", err)
	}
	out := make([]memberCandidate, 0, len(all))
	for _, value := range all {
		if value.Kind == KindSystem || value.Lifecycle != LifecycleActive {
			continue
		}
		if _, held := roleHeld(members, value.ID, ""); held {
			continue
		}
		out = append(out, memberCandidate{ID: value.ID, Kind: value.Kind, DisplayName: value.DisplayName})
	}
	return httpapi.OK(candidatesBody{Identities: out}), nil
}

func (a *memberAPI) set(ctx context.Context, in *setMemberInput) (*httpapi.Reply[membershipBody], error) {
	org, target := OrgID(in.ID), IdentityID(in.Identity)
	p, err := actingOrg(ctx, org)
	if err != nil {
		return nil, err
	}
	if err := a.sec.requireCaller(ctx); err != nil {
		return nil, err
	}
	want := Membership{IdentityID: target, OrgID: org, WorkspaceID: WorkspaceID(in.Body.Workspace), Role: Role(in.Body.Role)}
	if err := checkGrantable(want); err != nil {
		return nil, err
	}
	members, err := a.dir.ListMembers(ctx, org)
	if err != nil {
		return nil, a.failed(ctx, "read the members", err)
	}
	current, held := roleHeld(members, target, want.WorkspaceID)
	if held && current != want.Role && strandsOwner(members, target, want.WorkspaceID, want.Role) {
		return nil, a.failed(ctx, "change the role", ErrLastOwner)
	}
	if err := a.mayManage(ctx, p, org, want.Role); err != nil {
		return nil, err
	}
	if held && current != want.Role {
		if err := a.mayManage(ctx, p, org, current); err != nil {
			return nil, err
		}
	}
	if _, err := a.dir.Get(ctx, target); err != nil {
		return nil, a.failed(ctx, "read the member", err)
	}
	if err := a.dir.EnsureMembership(ctx, want); err != nil {
		return nil, a.failed(ctx, "change the role", err)
	}
	return httpapi.OK(membershipBody{Membership: want}), nil
}

func (a *memberAPI) remove(ctx context.Context, in *removeMemberInput) (*struct{}, error) {
	org, target := OrgID(in.ID), IdentityID(in.Identity)
	p, err := actingOrg(ctx, org)
	if err != nil {
		return nil, err
	}
	if err := a.sec.requireCaller(ctx); err != nil {
		return nil, err
	}
	if target == SystemID {
		return nil, a.failed(ctx, "remove the member", ErrSystemImmutable)
	}
	scope := WorkspaceID(in.Workspace)
	members, err := a.dir.ListMembers(ctx, org)
	if err != nil {
		return nil, a.failed(ctx, "read the members", err)
	}
	current, held := roleHeld(members, target, scope)
	if !held {
		return nil, huma.Error404NotFound("That person is not a member.")
	}
	if strandsOwner(members, target, scope, "") {
		return nil, a.failed(ctx, "remove the member", ErrLastOwner)
	}
	if err := a.mayManage(ctx, p, org, current); err != nil {
		return nil, err
	}
	if err := a.dir.RemoveMembership(ctx, Membership{IdentityID: target, OrgID: org, WorkspaceID: scope}); err != nil {
		return nil, a.failed(ctx, "remove the member", err)
	}
	return nil, nil
}

// setSecurityAdmin grants or revokes security administration for a member. Only
// an identity that already holds it, activated for this session, may assign it,
// so nobody can widen their own access to the policies that constrain them.
func (a *memberAPI) setSecurityAdmin(ctx context.Context, in *setSecurityAdminInput) (*httpapi.Reply[memberSecurityAdminBody], error) {
	org, target := OrgID(in.ID), IdentityID(in.Identity)
	p, err := actingOrg(ctx, org)
	if err != nil {
		return nil, err
	}
	if err := a.sec.require(ctx, p); err != nil {
		return nil, err
	}
	if target == SystemID {
		return nil, a.failed(ctx, "change security administration", ErrSystemImmutable)
	}
	members, err := a.dir.ListMembers(ctx, org)
	if err != nil {
		return nil, a.failed(ctx, "read the members", err)
	}
	if _, held := roleHeld(members, target, ""); !held {
		return nil, huma.Error404NotFound("That person is not a member.")
	}
	if err := a.sec.assign(ctx, org, target, p, in.Body.Granted); err != nil {
		return nil, err
	}
	return httpapi.OK(memberSecurityAdminBody{Identity: target, Granted: in.Body.Granted}), nil
}

func (a *memberAPI) suspend(ctx context.Context, in *memberPath) (*struct{}, error) {
	return a.transition(ctx, in, CommandSuspend)
}

func (a *memberAPI) reactivate(ctx context.Context, in *memberPath) (*struct{}, error) {
	return a.transition(ctx, in, CommandReactivate)
}

// transition suspends or reactivates a member's identity. A suspended identity
// stops acting at once and keeps its memberships.
func (a *memberAPI) transition(ctx context.Context, in *memberPath, command CommandType) (*struct{}, error) {
	org, target := OrgID(in.ID), IdentityID(in.Identity)
	p, err := actingOrg(ctx, org)
	if err != nil {
		return nil, err
	}
	if target == SystemID {
		return nil, a.failed(ctx, "change the member", ErrSystemImmutable)
	}
	members, err := a.dir.ListMembers(ctx, org)
	if err != nil {
		return nil, a.failed(ctx, "read the members", err)
	}
	current, held := roleHeld(members, target, "")
	if !held {
		return nil, huma.Error404NotFound("That person is not a member.")
	}
	if command == CommandSuspend && strandsOwner(members, target, "", "") {
		return nil, a.failed(ctx, "suspend the member", ErrLastOwner)
	}
	if err := a.mayManage(ctx, p, org, current); err != nil {
		return nil, err
	}
	value, err := a.dir.Get(ctx, target)
	if err != nil {
		return nil, a.failed(ctx, "read the member", err)
	}
	if _, err := a.dir.Apply(ctx, target, value.Version, IdentityCommand{Type: command}, memberAudit(p)); err != nil {
		return nil, a.failed(ctx, "change the member", err)
	}
	return nil, nil
}

func (a *memberAPI) add(ctx context.Context, in *addMemberInput) (*httpapi.Reply[membershipBody], error) {
	org := OrgID(in.ID)
	p, err := actingOrg(ctx, org)
	if err != nil {
		return nil, err
	}
	subject, email := strings.TrimSpace(in.Body.Subject), strings.TrimSpace(in.Body.Email)
	if err := a.sec.requireCaller(ctx); err != nil {
		return nil, err
	}
	if (subject == "") == (email == "") {
		return nil, huma.Error400BadRequest("Give either an email or a provider subject.")
	}
	want := Membership{IdentityID: "new", OrgID: org, WorkspaceID: WorkspaceID(in.Body.Workspace), Role: Role(in.Body.Role)}
	if err := checkGrantable(want); err != nil {
		return nil, err
	}
	if err := a.mayManage(ctx, p, org, want.Role); err != nil {
		return nil, err
	}
	settings, err := a.people.AuthenticationSettings(ctx)
	if err != nil {
		return nil, a.failed(ctx, "read the authentication settings", err)
	}
	// A provider subject means nothing without the provider that asserts it.
	// An address does: the invitation holds it, and a local account made with
	// that address claims it.
	if subject != "" && settings.OIDCIssuer == "" {
		return nil, huma.Error409Conflict("Adding a person by subject needs an identity provider. Set one in the authentication settings, or add them by email.")
	}
	bound, name := InvitationSubject(settings.OIDCIssuer, email), subject
	if email != "" {
		bound, name = InvitationSubject(settings.OIDCIssuer, email), email
	}
	if display := strings.TrimSpace(in.Body.DisplayName); display != "" {
		name = display
	}
	want.IdentityID, err = a.person(ctx, p, bound, name)
	if err != nil {
		return nil, err
	}
	if err := a.dir.EnsureMembership(ctx, want); err != nil {
		return nil, a.failed(ctx, "add the member", err)
	}
	return httpapi.OK(membershipBody{Membership: want}), nil
}

// person returns the identity bound to subject, creating and binding a user
// identity when no one holds it yet.
func (a *memberAPI) person(ctx context.Context, p Principal, subject Subject, name string) (IdentityID, error) {
	existing, err := a.people.ResolveSubject(ctx, subject)
	switch {
	case err == nil:
		return existing.ID, nil
	case !errors.Is(err, ErrIdentityNotFound):
		return "", a.failed(ctx, "look up the person", err)
	}
	value, err := NewIdentity(IdentityID(rand.Text()), KindUser, name)
	if err != nil {
		return "", huma.Error400BadRequest("Give the person a name.")
	}
	audit := memberAudit(p)
	if _, err := a.people.Create(ctx, value, audit); err != nil {
		return "", a.failed(ctx, "create the person", err)
	}
	if err := a.people.BindSubject(ctx, value.ID, subject, audit); err != nil {
		return "", a.failed(ctx, "create the person", err)
	}
	return value.ID, nil
}

func memberAudit(p Principal) IdentityAudit {
	return IdentityAudit{ActorID: p.IdentityID, Source: "members api", RequestID: newRequestID("member")}
}

// checkGrantable refuses a membership no member can hold: the system
// identity's, the workload role, and an invalid role.
func checkGrantable(m Membership) error {
	switch {
	case m.IdentityID == SystemID:
		return huma.Error400BadRequest("The system identity can't be changed.")
	case m.Role == RoleWorkload:
		return huma.Error400BadRequest("The workload role belongs to background work and can't be given to a member.")
	}
	if err := m.Validate(); err != nil {
		return huma.Error400BadRequest("Choose a role: lowercase letters, digits, dots, dashes or underscores.")
	}
	return nil
}

// mayManage asks the policy chain whether p may manage a member holding role.
// The resource state carries the role, so a policy can reserve the owner role
// for owners.
func (a *memberAPI) mayManage(ctx context.Context, p Principal, org OrgID, role Role) error {
	chain := a.authz()
	if chain == nil {
		return huma.Error503ServiceUnavailable("Access policies are unavailable.")
	}
	scoped := p
	scoped.Org = org
	decision := chain.Authorize(ctx, scoped, ActionManageMembers, Resource{Kind: KindMember, Org: org, State: string(role)}, AccessContext{Time: time.Now()})
	switch {
	case decision.Err != nil:
		return huma.Error503ServiceUnavailable("Access policies are unavailable.")
	case !decision.Allowed && role == RoleOwner:
		return huma.Error403Forbidden("Only an owner may grant or change the owner role.")
	case !decision.Allowed:
		return huma.Error403Forbidden("An access policy refuses this change.")
	}
	return nil
}

// roleHeld returns the role identity holds in scope, an empty scope being the
// organisation-wide membership.
func roleHeld(members []Member, identity IdentityID, scope WorkspaceID) (Role, bool) {
	for _, m := range members {
		if m.IdentityID == identity && m.WorkspaceID == scope {
			return m.Role, true
		}
	}
	return "", false
}

// strandsOwner reports whether giving identity role next (empty to remove or
// suspend) in scope would leave the organisation without an active owner. The
// store enforces the same rule inside its transaction; checking here answers
// before any change and names the cause.
func strandsOwner(members []Member, identity IdentityID, scope WorkspaceID, next Role) bool {
	if scope != "" || next == RoleOwner {
		return false
	}
	if role, held := roleHeld(members, identity, ""); !held || role != RoleOwner {
		return false
	}
	for _, m := range members {
		if m.IdentityID != identity && m.WorkspaceID == "" && m.Role == RoleOwner && m.Status == LifecycleActive {
			return false
		}
	}
	return true
}

// failed answers a failure with the status a person can act on, logging the
// ones it cannot explain.
func (a *memberAPI) failed(ctx context.Context, what string, err error) error {
	switch {
	case errors.Is(err, ErrLastOwner):
		return huma.Error409Conflict("This is the organisation's last active owner. Make another member an owner first.")
	case errors.Is(err, ErrIdentityNotFound), errors.Is(err, ErrOrgNotFound), errors.Is(err, ErrMemberNotFound), errors.Is(err, ErrAgentNotAssigned):
		return huma.Error404NotFound("That person, agent or organisation was not found.")
	case errors.Is(err, ErrSystemImmutable):
		return huma.Error400BadRequest("The system identity can't be changed.")
	case errors.Is(err, ErrIllegalTransition):
		return huma.Error409Conflict("The member is already in that state.")
	case errors.Is(err, ErrIdentityConflict):
		return huma.Error409Conflict("The member changed after you opened the page. Reload and try again.")
	}
	a.log.ErrorContext(ctx, "member operation failed", "operation", what, "err", err)
	return huma.Error503ServiceUnavailable("Couldn't " + what + ". Try again shortly.")
}
