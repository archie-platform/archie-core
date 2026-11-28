// Package access defines the policy schema, the action vocabulary, policy
// entities and the Authorizer contract. The chain is
//
//	instance ─▶ org ─▶ workspace ─▶ object
//
// The Cedar engine is in internal/infrastructure/access.
package access

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/archie-platform/archie-core/internal/domain/org"
)

// Level is one level of the policy chain. A level's policies govern the
// requests the levels below it see: a lower level narrows and never widens.
type Level string

const (
	// LevelInstance holds across every org. The shipped cross-org forbid
	// lives here and cannot be removed.
	LevelInstance Level = "instance"
	// LevelOrg is an org's policies, including the shipped role policies.
	LevelOrg Level = "org"
	// LevelWorkspace is one workspace's stored policies.
	LevelWorkspace Level = "workspace"
	// LevelObject attaches to one object: an event source, a secret, an
	// identity, a binding, a workflow.
	LevelObject Level = "object"
)

// Validate reports whether l is one of the stored levels.
func (l Level) Validate() error {
	switch l {
	case LevelInstance, LevelOrg, LevelWorkspace, LevelObject:
		return nil
	}
	return fmt.Errorf("%w: %q", ErrInvalidLevel, l)
}

// Action is the access vocabulary: what a principal may do to a resource.
type Action string

const (
	ActionRead    Action = "read"
	ActionCreate  Action = "create"
	ActionUpdate  Action = "update"
	ActionDelete  Action = "delete"
	ActionApprove Action = "approve"
	ActionRun     Action = "run"
	// ActionDeliver is an inbound event arriving at a source.
	ActionDeliver          Action = "deliver"
	ActionReadLogs         Action = "read_logs"
	ActionReadSecret       Action = "read_secret"
	ActionManageMembers    Action = "manage_members"
	ActionManageIdentities Action = "manage_identities"
	ActionManagePolicies   Action = "manage_policies"
	// ActionReadAudit reads the instance audit feed. It is separate from
	// ActionRead because the feed spans settings, access, identity and runtime
	// trails: a viewer's broad read must not open the whole instance's history.
	ActionReadAudit Action = "read_audit"
	// ActionReadUsage reads an org's model-usage report. It is separate from
	// ActionRead for the same reason as the audit feed: the report names who
	// spent what, which a viewer's broad read must not open.
	ActionReadUsage Action = "read_usage"
)

// Actions is every action, in vocabulary order. The engine and the shipped
// role policies iterate it.
func Actions() []Action {
	return []Action{
		ActionRead, ActionCreate, ActionUpdate, ActionDelete, ActionApprove,
		ActionRun, ActionDeliver, ActionReadLogs, ActionReadSecret,
		ActionManageMembers, ActionManageIdentities, ActionManagePolicies,
		ActionReadAudit, ActionReadUsage,
	}
}

// Validate reports whether a is one of the shipped actions.
func (a Action) Validate() error {
	if slices.Contains(Actions(), a) {
		return nil
	}
	return fmt.Errorf("%w: %q", ErrInvalidAction, a)
}

// ResourceKind is what a resource record is. The kind is the object a policy
// names and the vocabulary the dashboard's API path derives actions from.
type ResourceKind string

const (
	KindOrg         ResourceKind = "org"
	KindWorkspace   ResourceKind = "workspace"
	KindSource      ResourceKind = "source"
	KindEventType   ResourceKind = "event_type"
	KindMapping     ResourceKind = "mapping"
	KindBinding     ResourceKind = "binding"
	KindWorkflow    ResourceKind = "workflow"
	KindTask        ResourceKind = "task"
	KindCapture     ResourceKind = "capture"
	KindSecret      ResourceKind = "secret"
	KindIdentity    ResourceKind = "identity"
	KindPolicy      ResourceKind = "policy"
	KindMember      ResourceKind = "member"
	KindSchedule    ResourceKind = "schedule"
	KindDashboard   ResourceKind = "dashboard"
	KindEventIngest ResourceKind = "event"
	KindAudit       ResourceKind = "audit"
)

// Policy is one stored Cedar policy. LevelInstance has no scope; LevelOrg sets
// OrgID; LevelWorkspace adds WorkspaceID; LevelObject adds ObjectKind and
// ObjectID.
type Policy struct {
	ID    string `json:"id"`
	Level Level  `json:"level"`

	OrgID       org.OrgID       `json:"org_id,omitempty"`
	WorkspaceID org.WorkspaceID `json:"workspace_id,omitempty"`
	ObjectKind  ResourceKind    `json:"object_kind,omitempty"`
	ObjectID    string          `json:"object_id,omitempty"`

	Text string `json:"text"`
}

// Validate checks a policy's shape: a level-appropriate scope, a non-empty
// text and a non-empty ID. The text's Cedar syntax is checked by the engine
// (the Validator contract); this check is structural, so the store and the
// reset path can reject a malformed document without an engine.
func (p Policy) Validate() error {
	if err := p.validateScope(); err != nil {
		return err
	}
	if strings.TrimSpace(p.Text) == "" {
		return fmt.Errorf("%w: no text", ErrInvalidPolicy)
	}
	return nil
}

func (p Policy) validateScope() error {
	if strings.TrimSpace(p.ID) == "" {
		return fmt.Errorf("%w: no ID", ErrInvalidPolicy)
	}
	if err := p.Level.Validate(); err != nil {
		return err
	}
	if strings.Contains(string(p.OrgID), "/") || strings.Contains(string(p.WorkspaceID), "/") {
		// auditKey encodes the scope as path segments.
		return fmt.Errorf("%w: org and workspace IDs must not contain a slash", ErrInvalidPolicy)
	}
	switch p.Level {
	case LevelInstance:
	case LevelOrg:
		if p.OrgID == "" {
			return fmt.Errorf("%w: org policy carries no org", ErrInvalidPolicy)
		}
	case LevelWorkspace:
		if p.OrgID == "" || p.WorkspaceID == "" {
			return fmt.Errorf("%w: workspace policy carries no org or workspace", ErrInvalidPolicy)
		}
	case LevelObject:
		if p.OrgID == "" || p.ObjectKind == "" || p.ObjectID == "" {
			return fmt.Errorf("%w: object policy carries no org, kind or ID", ErrInvalidPolicy)
		}
	}
	return nil
}

// Governs reports whether the policy attaches to the level and scope of the
// given resource. An instance policy governs everything; an org policy
// governs the resources of its org; a workspace policy its workspace; an
// object policy the one record it names.
func (p Policy) Governs(r Resource) bool {
	if p.Level != LevelInstance && p.OrgID != r.Org {
		return false
	}
	switch p.Level {
	case LevelWorkspace, LevelObject:
		if p.WorkspaceID != r.Workspace {
			return false
		}
	}
	if p.Level == LevelObject && (p.ObjectKind != r.Kind || p.ObjectID != r.ID) {
		return false
	}
	return true
}

// Sentinel errors. The message strings are part of the store's wire
// contract: staterpc's mapError/unmapError matches them by (code, canonical
// message), so they must never change.
var (
	ErrInvalidLevel  = errors.New("access: invalid level")
	ErrInvalidAction = errors.New("access: invalid action")
	ErrInvalidPolicy = errors.New("access: invalid policy")
	// ErrPolicyNotFound is returned when a policy ID does not exist.
	ErrPolicyNotFound = errors.New("access: policy not found")
	// ErrPolicyInvalidText is returned when a policy's text does not parse.
	ErrPolicyInvalidText = errors.New("access: policy text does not parse")
	// ErrPolicyLockout is returned when a change would leave an org with no
	// owner who may manage its policies.
	ErrPolicyLockout = errors.New("access: change leaves no owner able to manage policies")
	// ErrChainUnavailable reports that no policy engine has loaded yet: the
	// request was refused without evaluating any policy, so it is an
	// availability failure, not a denial.
	ErrChainUnavailable = errors.New("access: policy chain not loaded")
)
