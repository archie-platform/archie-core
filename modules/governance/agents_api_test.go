package governance

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"testing"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
)

type fakeAgentDirectory struct {
	identities  map[IdentityID]Identity
	assignments map[OrgID][]AgentAssignment
	changes     []string
}

func (f *fakeAgentDirectory) ListOrgAgents(_ context.Context, id OrgID) ([]AgentAssignment, error) {
	return append([]AgentAssignment(nil), f.assignments[id]...), nil
}

func (f *fakeAgentDirectory) AssignAgent(_ context.Context, value AgentAssignment) error {
	f.changes = append(f.changes, "assign "+string(value.IdentityID)+" "+string(value.OrgID))
	f.assignments[value.OrgID] = append(f.assignments[value.OrgID], value)
	return nil
}

func (f *fakeAgentDirectory) RemoveOrgAgent(_ context.Context, value AgentAssignment) error {
	list := f.assignments[value.OrgID]
	for i, existing := range list {
		if existing.IdentityID == value.IdentityID {
			f.assignments[value.OrgID] = slices.Delete(list, i, i+1)
			f.changes = append(f.changes, "remove "+string(value.IdentityID)+" "+string(value.OrgID))
			return nil
		}
	}
	return ErrAgentNotAssigned
}

func (f *fakeAgentDirectory) Get(_ context.Context, id IdentityID) (Identity, error) {
	value, ok := f.identities[id]
	if !ok {
		return Identity{}, ErrIdentityNotFound
	}
	return value, nil
}

func agentRoutes(dir *fakeAgentDirectory) *agentAPI {
	members := memberRoutes(&fakeDirectory{})
	return &agentAPI{dir: dir, members: members, log: slog.New(slog.DiscardHandler)}
}

// TestCapabilitiesReportsOrgAgents guards #41: GET /api/capabilities reports
// org_agents according to the caller's manage-members grant, and RegisterAccess
// exposes the /api/orgs/{id}/agents endpoints.
func TestCapabilitiesReportsOrgAgents(t *testing.T) {
	m := &Module{}
	m.UseAuthorizer(NewEngine(ShippedOrgPolicies(DefaultOrgID)))

	for _, tc := range []struct {
		name string
		role Role
		want bool
	}{
		{"owner gets org_agents capability", RoleOwner, true},
		{"admin gets org_agents capability", RoleAdmin, true},
		{"developer does not get org_agents capability", RoleDeveloper, false},
		{"viewer does not get org_agents capability", RoleViewer, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := signedIn(t.Context(), actor("person", tc.role))
			reply, err := m.capabilities(ctx, nil)
			if err != nil {
				t.Fatalf("capabilities() error = %v", err)
			}
			got, ok := reply.Body.Sections["org_agents"]
			if !ok {
				t.Fatalf("capabilities missing org_agents key: %v", reply.Body.Sections)
			}
			if got != tc.want {
				t.Fatalf("capabilities[org_agents] = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("agent routes registered on RegisterAccess", func(t *testing.T) {
		api := httpapi.New(http.NewServeMux(), "test", nil, nil, nil)
		m.RegisterAccess(api)
		want := map[string]bool{
			"GET /api/orgs/{id}/agents":               true,
			"PUT /api/orgs/{id}/agents/{identity}":    true,
			"DELETE /api/orgs/{id}/agents/{identity}": true,
		}
		for _, r := range httpapi.Routes(api) {
			delete(want, r.Method+" "+r.Path)
		}
		if len(want) != 0 {
			t.Fatalf("missing org agent routes: %v", want)
		}
	})
}

// TestOrgAgentAssignmentBoundaries guards the org-agent assignment routes:
// tenant isolation, active agent-kind enforcement, policy and step-up checks,
// and removal of assigned agents.
func TestOrgAgentAssignmentBoundaries(t *testing.T) {
	baseIdentities := func() map[IdentityID]Identity {
		return map[IdentityID]Identity{
			"bot-1":   {ID: "bot-1", Kind: KindBot, DisplayName: "Triage Bot", Lifecycle: LifecycleActive},
			"svc-1":   {ID: "svc-1", Kind: KindServiceAccount, DisplayName: "Deploy Agent", Lifecycle: LifecycleActive},
			"bot-off": {ID: "bot-off", Kind: KindBot, DisplayName: "Suspended Bot", Lifecycle: LifecycleSuspended},
			"human-1": {ID: "human-1", Kind: KindUser, DisplayName: "Alice", Lifecycle: LifecycleActive},
			SystemID:  {ID: SystemID, Kind: KindSystem, DisplayName: "System", Lifecycle: LifecycleActive},
		}
	}

	t.Run("list returns only assigned agent identities in caller's org", func(t *testing.T) {
		dir := &fakeAgentDirectory{
			identities: baseIdentities(),
			assignments: map[OrgID][]AgentAssignment{
				DefaultOrgID: {
					{IdentityID: "bot-1", OrgID: DefaultOrgID},
					{IdentityID: "human-1", OrgID: DefaultOrgID},
				},
			},
		}
		api := agentRoutes(dir)
		reply, err := api.list(signedIn(t.Context(), actor("root", RoleOwner)), &orgPath{ID: string(DefaultOrgID)})
		if err != nil {
			t.Fatalf("list() error = %v", err)
		}
		if len(reply.Body.Agents) != 1 || reply.Body.Agents[0].ID != "bot-1" {
			t.Fatalf("list() agents = %+v, want only bot-1", reply.Body.Agents)
		}
		// Another org reads as not found.
		if _, err := api.list(signedIn(t.Context(), actor("root", RoleOwner)), &orgPath{ID: "other"}); status(t, err) != http.StatusNotFound {
			t.Fatalf("foreign org list status = %d, want 404", status(t, err))
		}
	})

	t.Run("assign and remove enforce kind, lifecycle, role and org boundaries", func(t *testing.T) {
		tests := []struct {
			name        string
			by          Principal
			org         OrgID
			target      IdentityID
			remove      bool
			preAssigned bool
			want        int
			wantChanged bool
		}{
			{"admin assigns active bot", actor("adm", RoleAdmin), DefaultOrgID, "bot-1", false, false, http.StatusOK, true},
			{"owner assigns active service account", actor("root", RoleOwner), DefaultOrgID, "svc-1", false, false, http.StatusOK, true},
			{"rejects human user identity", actor("root", RoleOwner), DefaultOrgID, "human-1", false, false, http.StatusBadRequest, false},
			{"rejects system identity", actor("root", RoleOwner), DefaultOrgID, SystemID, false, false, http.StatusBadRequest, false},
			{"rejects suspended bot", actor("root", RoleOwner), DefaultOrgID, "bot-off", false, false, http.StatusConflict, false},
			{"rejects unknown identity", actor("root", RoleOwner), DefaultOrgID, "missing", false, false, http.StatusNotFound, false},
			{"rejects foreign org", actor("root", RoleOwner), "other", "bot-1", false, false, http.StatusNotFound, false},
			{"rejects developer caller", actor("dev", RoleDeveloper), DefaultOrgID, "bot-1", false, false, http.StatusForbidden, false},
			{"admin removes assigned bot", actor("adm", RoleAdmin), DefaultOrgID, "bot-1", true, true, http.StatusOK, true},
			{"removing unassigned bot returns 404", actor("adm", RoleAdmin), DefaultOrgID, "bot-1", true, false, http.StatusNotFound, false},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				dir := &fakeAgentDirectory{
					identities:  baseIdentities(),
					assignments: map[OrgID][]AgentAssignment{},
				}
				if tc.preAssigned {
					dir.assignments[tc.org] = []AgentAssignment{{IdentityID: tc.target, OrgID: tc.org}}
				}
				api := agentRoutes(dir)
				ctx := signedIn(t.Context(), tc.by)
				var err error
				if tc.remove {
					_, err = api.remove(ctx, &memberPath{ID: string(tc.org), Identity: string(tc.target)})
				} else {
					_, err = api.assign(ctx, &memberPath{ID: string(tc.org), Identity: string(tc.target)})
				}
				if got := status(t, err); got != tc.want {
					t.Fatalf("status = %d (%v), want %d", got, err, tc.want)
				}
				if changed := len(dir.changes) > 0; changed != tc.wantChanged {
					t.Fatalf("changes = %v, wantChanged = %v", dir.changes, tc.wantChanged)
				}
			})
		}
	})
}
