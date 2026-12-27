package governance

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
)

// agentDirectory is what the organisation agent routes read and change.
type agentDirectory interface {
	ListOrgAgents(context.Context, OrgID) ([]AgentAssignment, error)
	AssignAgent(context.Context, AgentAssignment) error
	RemoveOrgAgent(context.Context, AgentAssignment) error
	Get(context.Context, IdentityID) (Identity, error)
}

type agentAPI struct {
	dir     agentDirectory
	members *memberAPI
	log     *slog.Logger
}

func (m *Module) agents(members *memberAPI) *agentAPI {
	return &agentAPI{dir: m, members: members, log: m.log}
}

type agentsBody struct {
	Agents []Identity `json:"agents"`
}

type agentAssignmentBody struct {
	Assigned bool     `json:"assigned"`
	Agent    Identity `json:"agent"`
}

type agentPath struct {
	ID       string `path:"id" doc:"Organisation ID"`
	Identity string `path:"identity" doc:"Identity ID of the agent"`
}

func (m *Module) registerOrgAgents(api huma.API, members *memberAPI, op func(id, method, path, summary string, status int) huma.Operation) {
	a := m.agents(members)
	httpapi.Register(api, httpapi.Authorized(ActionRead, KindMember).Sensitive(), op("list-org-agents", http.MethodGet, "/api/orgs/{id}/agents", "List agent identities assigned to an organisation", 0), a.list)
	httpapi.Register(api, httpapi.Authorized(ActionManageMembers, KindMember), op("assign-org-agent", http.MethodPut, "/api/orgs/{id}/agents/{identity}", "Assign an agent identity to an organisation", 0), a.assign)
	httpapi.Register(api, httpapi.Authorized(ActionManageMembers, KindMember), op("remove-org-agent", http.MethodDelete, "/api/orgs/{id}/agents/{identity}", "Remove an agent identity from an organisation", http.StatusNoContent), a.remove)
}

func (a *agentAPI) list(ctx context.Context, in *orgPath) (*httpapi.Reply[agentsBody], error) {
	org := OrgID(in.ID)
	if _, err := actingOrg(ctx, org); err != nil {
		return nil, err
	}
	assignments, err := a.dir.ListOrgAgents(ctx, org)
	if err != nil {
		return nil, a.members.failed(ctx, "read the assigned agents", err)
	}
	agents := make([]Identity, 0, len(assignments))
	for _, assignment := range assignments {
		value, err := a.dir.Get(ctx, assignment.IdentityID)
		if errors.Is(err, ErrIdentityNotFound) {
			continue
		}
		if err != nil {
			return nil, a.members.failed(ctx, "read the assigned agent", err)
		}
		if value.Kind.Agent() {
			agents = append(agents, value)
		}
	}
	return httpapi.OK(agentsBody{Agents: agents}), nil
}

func (a *agentAPI) assign(ctx context.Context, in *agentPath) (*httpapi.Reply[agentAssignmentBody], error) {
	org, target := OrgID(in.ID), IdentityID(in.Identity)
	p, err := actingOrg(ctx, org)
	if err != nil {
		return nil, err
	}
	if err := a.members.sec.requireCaller(ctx); err != nil {
		return nil, err
	}
	if err := a.members.mayManage(ctx, p, org, RoleDeveloper); err != nil {
		return nil, err
	}
	value, err := a.dir.Get(ctx, target)
	if err != nil {
		return nil, a.members.failed(ctx, "read the agent identity", err)
	}
	if !value.Kind.Agent() {
		return nil, huma.Error400BadRequest("Only bot or service-account identities can be assigned as organisation agents.")
	}
	if value.Lifecycle != LifecycleActive {
		return nil, huma.Error409Conflict("Only an active agent identity can be assigned to an organisation.")
	}
	if err := a.dir.AssignAgent(ctx, AgentAssignment{IdentityID: target, OrgID: org}); err != nil {
		return nil, a.members.failed(ctx, "assign the agent", err)
	}
	return httpapi.OK(agentAssignmentBody{Assigned: true, Agent: value}), nil
}

func (a *agentAPI) remove(ctx context.Context, in *agentPath) (*struct{}, error) {
	org, target := OrgID(in.ID), IdentityID(in.Identity)
	p, err := actingOrg(ctx, org)
	if err != nil {
		return nil, err
	}
	if err := a.members.sec.requireCaller(ctx); err != nil {
		return nil, err
	}
	if err := a.members.mayManage(ctx, p, org, RoleDeveloper); err != nil {
		return nil, err
	}
	if err := a.dir.RemoveOrgAgent(ctx, AgentAssignment{IdentityID: target, OrgID: org}); err != nil {
		return nil, a.members.failed(ctx, "remove the agent", err)
	}
	return nil, nil
}
