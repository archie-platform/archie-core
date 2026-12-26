package governance

import (
	"context"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
)

// policyTerm is one policy ID a decision can name, with the label and
// explanation a client shows for it.
type policyTerm struct {
	ID          string `json:"id" doc:"The policy ID a decision lists"`
	Label       string `json:"label" doc:"A short name for the policy"`
	Description string `json:"description" doc:"What the policy grants or refuses"`
	Level       Level  `json:"level" doc:"The level the policy applies at: instance, org, workspace or object"`
	Shipped     bool   `json:"shipped" doc:"Whether Archie provides the policy: shipped and restored on reset, or enforced structurally"`
}

// roleTerm is one organisation role, with the label and explanation a client
// shows for it.
type roleTerm struct {
	ID          string `json:"id" doc:"The role identifier a membership carries"`
	Label       string `json:"label" doc:"A short name for the role"`
	Description string `json:"description" doc:"What the role grants"`
}

type accessVocabularyBody struct {
	Policies []policyTerm `json:"policies"`
	Roles    []roleTerm   `json:"roles"`
}

type policyTermKey struct {
	id    string
	level Level
}

// shippedPolicyTerms describes every policy ID Archie itself puts in a
// decision: the shipped policies, the structural cross-organisation forbid,
// and the role policies stored per organisation.
func shippedPolicyTerms() []policyTerm {
	return []policyTerm{
		{
			ID: PolicyInstanceAdmin, Label: "Instance administrator",
			Description: "Grants the owner of the default operating organisation, the instance administrator, actions on instance-level resources.",
			Level:       LevelInstance, Shipped: true,
		},
		{
			ID: CrossOrgForbidID, Label: "Cross-organisation refusal",
			Description: "Refuses a request whose resource belongs to another organisation.",
			Level:       LevelInstance, Shipped: true,
		},
		{
			ID: PolicyOrgRead, Label: "Reader role",
			Description: "Grants viewers, developers, administrators and owners read and read_logs actions on the organisation's resources.",
			Level:       LevelOrg, Shipped: true,
		},
		{
			ID: PolicyOrgEdit, Label: "Editor role",
			Description: "Grants developers, administrators and owners create, update and run actions on the organisation's resources.",
			Level:       LevelOrg, Shipped: true,
		},
		{
			ID: PolicyOrgAdmin, Label: "Administrator role",
			Description: "Grants administrators and owners every action on the organisation's resources except deleting the organisation or changing an owner's membership.",
			Level:       LevelOrg, Shipped: true,
		},
		{
			ID: PolicyOrgOwner, Label: "Owner role",
			Description: "Grants the organisation owner every action on the organisation's resources.",
			Level:       LevelOrg, Shipped: true,
		},
		{
			ID: PolicyOrgWorkload, Label: "Workload",
			Description: "Grants the workload principal background work acts as read, run and deliver actions on the organisation's resources.",
			Level:       LevelOrg, Shipped: true,
		},
		{
			ID: PolicyOrgSelfService, Label: "Self-service",
			Description: "Grants every member read, create, update and delete actions on their own account, conversations and notes.",
			Level:       LevelOrg, Shipped: true,
		},
	}
}

func vocabularyRoles() []roleTerm {
	return []roleTerm{
		{ID: string(RoleOwner), Label: "Owner", Description: "Full control of the organisation, including members, policies and secrets."},
		{ID: string(RoleAdmin), Label: "Administrator", Description: "Manages members, secrets, policies and approvals, but cannot delete the organisation or change its owner."},
		{ID: string(RoleDeveloper), Label: "Developer", Description: "Creates, updates and runs the organisation's resources."},
		{ID: string(RoleViewer), Label: "Viewer", Description: "Reads the organisation's resources and logs."},
		{ID: string(RoleWorkload), Label: "Workload", Description: "The principal background work acts as. No member holds it."},
	}
}

// listVocabulary lists every policy ID a decision can name, with the label and
// explanation a client shows, plus the organisation roles. A custom stored
// policy appears with its own ID as its label and its level named in the
// description.
func (a *accessAPI) listVocabulary(ctx context.Context, _ *struct{}) (*httpapi.Reply[accessVocabularyBody], error) {
	p, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	stored, err := a.policies.ListPolicies(ctx)
	if err != nil {
		return nil, a.failed(ctx, "read the policies", err)
	}
	terms := shippedPolicyTerms()
	seen := make(map[policyTermKey]bool, len(terms))
	for _, t := range terms {
		seen[policyTermKey{id: t.ID, level: t.Level}] = true
	}
	for _, s := range stored {
		if s.Level == LevelInstance && !p.InstanceAdmin() || s.Level != LevelInstance && s.OrgID != p.Org {
			continue
		}
		key := policyTermKey{id: s.ID, level: s.Level}
		if seen[key] {
			continue
		}
		seen[key] = true
		terms = append(terms, policyTerm{
			ID:          s.ID,
			Label:       s.ID,
			Description: customPolicyDescription(s.Level),
			Level:       s.Level,
		})
	}
	return httpapi.OK(accessVocabularyBody{Policies: terms, Roles: vocabularyRoles()}), nil
}

func customPolicyDescription(level Level) string {
	switch level {
	case LevelInstance:
		return "A custom policy stored at the instance level."
	case LevelOrg:
		return "A custom policy stored at the organisation level."
	case LevelWorkspace:
		return "A custom policy stored at the workspace level."
	case LevelObject:
		return "A custom policy stored at the object level."
	}
	return "A custom policy."
}
