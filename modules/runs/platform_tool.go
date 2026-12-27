package runs

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/memory"
)

// Action names exposed on the core "archie" platform tool. Every call is
// judged through judgement.Module before executing.
const (
	PlatformActionListRuns      = "list_runs"
	PlatformActionListIncidents = "list_incidents"
	PlatformActionFileProposal  = "file_proposal"
)

// RunLister reads recent workflow runs for an organisation.
type RunLister interface {
	Recent(ctx context.Context, orgID string, f RunFilter) ([]RunView, error)
}

// IncidentReader reads recent incidents across all targets in an organisation.
type IncidentReader interface {
	Recent(ctx context.Context, limit int) ([]memory.Incident, error)
}

// ProposalActionDraft describes one action a filed proposal will run if
// approved.
type ProposalActionDraft struct {
	Connector string         `json:"connector"`
	Action    string         `json:"action"`
	Input     jsontext.Value `json:"input,omitzero"`
}

// ProposalDraft is a proposal filed by a workflow run through the judged
// platform tool.
type ProposalDraft struct {
	Kind        string                `json:"kind"`
	Title       string                `json:"title"`
	Summary     string                `json:"summary"`
	TargetKind  string                `json:"target_kind"`
	TargetID    string                `json:"target_id,omitzero"`
	Change      jsontext.Value        `json:"change,omitzero"`
	Evidence    jsontext.Value        `json:"evidence,omitzero"`
	OriginRunID uuid.UUID             `json:"-"`
	Actions     []ProposalActionDraft `json:"actions,omitzero"`
}

// FiledProposal is the summary returned to the agent after filing a proposal.
type FiledProposal struct {
	ID    uuid.UUID `json:"id"`
	Kind  string    `json:"kind"`
	State string    `json:"state"`
	Title string    `json:"title"`
}

// ProposalFiler records a proposal through the proposals module.
type ProposalFiler interface {
	FileProposal(ctx context.Context, draft ProposalDraft) (FiledProposal, error)
}

// platformToolSource is optionally implemented by Toolbox to expose core
// platform actions to runs without adding them to chat's tool declarations.
type platformToolSource interface {
	PlatformDeclarations() []connectors.Declaration
}

type runMetaKey struct{}

type runMeta struct {
	runID uuid.UUID
	dry   bool
}

func withRunMeta(ctx context.Context, runID uuid.UUID, dry bool) context.Context {
	return context.WithValue(ctx, runMetaKey{}, runMeta{runID: runID, dry: dry})
}

func runMetaFrom(ctx context.Context) runMeta {
	m, _ := ctx.Value(runMetaKey{}).(runMeta)
	return m
}

const (
	listRunsSchema = `{"type":"object","properties":{` +
		`"limit":{"type":"integer","minimum":1,"maximum":100,"description":"Maximum runs to return (default 20)."},` +
		`"state":{"type":"string","description":"Optional run state filter, such as failed, succeeded, parked or running."},` +
		`"dry":{"type":"boolean","description":"Only dry runs when true, only live runs when false; both when omitted."}` +
		`}}`
	listIncidentsSchema = `{"type":"object","properties":{` +
		`"limit":{"type":"integer","minimum":1,"maximum":100,"description":"Maximum recent incidents to return across all targets (default 20)."}` +
		`}}`
	fileProposalSchema = `{"type":"object","properties":{` +
		`"kind":{"type":"string","enum":["root_cause_fix","workflow_change","policy_change"],"description":"Kind of proposal to file."},` +
		`"title":{"type":"string","description":"Short title of the proposed change."},` +
		`"summary":{"type":"string","description":"Evidence-backed rationale and expected outcome."},` +
		`"target_kind":{"type":"string","description":"Resource kind the proposal applies to, such as host, service or organisation."},` +
		`"target_id":{"type":"string","description":"Resource identifier, when applicable."},` +
		`"change":{"type":"object","description":"Change payload: {cause} for root_cause_fix, {name, workflow} for workflow_change, {policy_kind, policy} for policy_change."},` +
		`"evidence":{"type":"object","description":"Structured evidence supporting the proposal."},` +
		`"actions":{"type":"array","description":"Optional actions to run once approved.","items":{"type":"object","properties":{"connector":{"type":"string"},"action":{"type":"string"},"input":{"type":"object"}},"required":["connector","action"]}}` +
		`},"required":["kind","title","summary","target_kind"]}`
)

type listRunsInput struct {
	Limit int    `json:"limit"`
	State string `json:"state"`
	Dry   *bool  `json:"dry"`
}

type listIncidentsInput struct {
	Limit int `json:"limit"`
}

// NewPlatformTool returns core's judged platform tool and its three run
// declarations: listing recent runs, reading cross-target incident history,
// and filing a proposal through the proposals module.
func NewPlatformTool(orgID string, runLister RunLister, incidents IncidentReader, filer ProposalFiler) (connectors.Tool, []connectors.Declaration) {
	tool := &platformTool{
		orgID:     orgID,
		runs:      runLister,
		incidents: incidents,
		proposals: filer,
	}
	trusted := connectors.PrivilegedEffects{Declared: true}
	decls := []connectors.Declaration{
		{
			Connector:    connectors.PlatformToolName,
			Installation: connectors.PlatformInstallationID,
			Kind:         connectors.KindAction,
			Name:         PlatformActionListRuns,
			Description:  "List the organisation's recent workflow runs and their outcomes, newest first.",
			Schema:       jsontext.Value(listRunsSchema),
			ReadOnly:     true,
			TrustLevel:   connectors.TrustTrusted,
			Privileged:   trusted,
		},
		{
			Connector:    connectors.PlatformToolName,
			Installation: connectors.PlatformInstallationID,
			Kind:         connectors.KindAction,
			Name:         PlatformActionListIncidents,
			Description:  "List recent recorded incidents across all targets in the organisation, newest first.",
			Schema:       jsontext.Value(listIncidentsSchema),
			ReadOnly:     true,
			TrustLevel:   connectors.TrustTrusted,
			Privileged:   trusted,
		},
		{
			Connector:    connectors.PlatformToolName,
			Installation: connectors.PlatformInstallationID,
			Kind:         connectors.KindAction,
			Name:         PlatformActionFileProposal,
			Description:  "File a pending proposal (root_cause_fix, workflow_change or policy_change) for a person to review through the proposal workflow.",
			Schema:       jsontext.Value(fileProposalSchema),
			ReadOnly:     true,
			TrustLevel:   connectors.TrustTrusted,
			Privileged:   trusted,
		},
	}
	return tool, decls
}

type platformTool struct {
	orgID     string
	runs      RunLister
	incidents IncidentReader
	proposals ProposalFiler
}

func (t *platformTool) Installation() connectors.Installation {
	return connectors.Installation{ID: connectors.PlatformInstallationID, Scope: connectors.ScopeInstance}
}

func (t *platformTool) Lookup(context.Context, string, jsontext.Value) (string, bool, error) {
	return "", false, fmt.Errorf("archie: %w", connectors.ErrUnknownName)
}

func (t *platformTool) Resolve(_ context.Context, name string, input jsontext.Value) (connectors.Resolution, error) {
	switch name {
	case PlatformActionListRuns:
		var in listRunsInput
		if err := decodeOptionalJSON(input, &in); err != nil {
			return connectors.Resolution{}, err
		}
		return platformResolution("organisation", t.orgID, "list recent runs"), nil
	case PlatformActionListIncidents:
		var in listIncidentsInput
		if err := decodeOptionalJSON(input, &in); err != nil {
			return connectors.Resolution{}, err
		}
		return platformResolution("organisation", t.orgID, "list recent incidents across targets"), nil
	case PlatformActionFileProposal:
		var in ProposalDraft
		if err := decodeOptionalJSON(input, &in); err != nil {
			return connectors.Resolution{}, err
		}
		if strings.TrimSpace(in.Kind) == "" || strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Summary) == "" || strings.TrimSpace(in.TargetKind) == "" {
			return connectors.Resolution{}, errors.New("file_proposal requires kind, title, summary and target_kind")
		}
		return platformResolution(in.TargetKind, in.TargetID, "file proposal: "+in.Title), nil
	default:
		return connectors.Resolution{}, fmt.Errorf("archie action %q: %w", name, connectors.ErrUnknownName)
	}
}

func platformResolution(targetKind, targetID, summary string) connectors.Resolution {
	return connectors.Resolution{
		Target: connectors.Target{
			Kind:       targetKind,
			ID:         targetID,
			Disposable: true,
		},
		Effect: connectors.Effect{
			ReadOnly:      true,
			Reversibility: connectors.UndoneAutomatically,
			Summary:       summary,
			Privileged:    connectors.PrivilegedEffects{Declared: true},
		},
	}
}

func (t *platformTool) Invoke(ctx context.Context, inv connectors.Invocation) (string, error) {
	if inv.Digest != "" && connectors.Digest(inv.Action, inv.Input) != inv.Digest {
		return "", fmt.Errorf("archie action %q: input digest mismatch", inv.Action)
	}
	switch inv.Action {
	case PlatformActionListRuns:
		return t.invokeListRuns(ctx, inv.Input)
	case PlatformActionListIncidents:
		return t.invokeListIncidents(ctx, inv.Input)
	case PlatformActionFileProposal:
		return t.invokeFileProposal(ctx, inv.Input)
	default:
		return "", fmt.Errorf("archie action %q: %w", inv.Action, connectors.ErrUnknownName)
	}
}

func (t *platformTool) invokeListRuns(ctx context.Context, input jsontext.Value) (string, error) {
	if t.runs == nil {
		return "", errors.New("run listing is not available")
	}
	var in listRunsInput
	if err := decodeOptionalJSON(input, &in); err != nil {
		return "", err
	}
	limit := clampPlatformLimit(in.Limit)
	filter := RunFilter{Limit: limit, Dry: in.Dry}
	if state := strings.TrimSpace(in.State); state != "" {
		filter.Conditions = []httpapi.Condition{{Field: "state", Op: httpapi.OpEqual, Value: state}}
	}
	rows, err := t.runs.Recent(ctx, t.orgID, filter)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(rows)
	return string(raw), err
}

func (t *platformTool) invokeListIncidents(ctx context.Context, input jsontext.Value) (string, error) {
	if t.incidents == nil {
		return "", errors.New("incident history is not available")
	}
	var in listIncidentsInput
	if err := decodeOptionalJSON(input, &in); err != nil {
		return "", err
	}
	rows, err := t.incidents.Recent(ctx, clampPlatformLimit(in.Limit))
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(rows)
	return string(raw), err
}

func (t *platformTool) invokeFileProposal(ctx context.Context, input jsontext.Value) (string, error) {
	if t.proposals == nil {
		return "", errors.New("proposals are not available")
	}
	var in ProposalDraft
	if err := decodeOptionalJSON(input, &in); err != nil {
		return "", err
	}
	if strings.TrimSpace(in.Kind) == "" || strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Summary) == "" || strings.TrimSpace(in.TargetKind) == "" {
		return "", errors.New("file_proposal requires kind, title, summary and target_kind")
	}
	meta := runMetaFrom(ctx)
	if meta.dry {
		raw, err := json.Marshal(map[string]any{"dry_run": true, "kind": in.Kind, "title": in.Title})
		return string(raw), err
	}
	in.OriginRunID = meta.runID
	filed, err := t.proposals.FileProposal(ctx, in)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(filed)
	return string(raw), err
}

func clampPlatformLimit(limit int) int {
	if limit <= 0 {
		return 20
	}
	return min(limit, 100)
}

func decodeOptionalJSON(raw jsontext.Value, dst any) error {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("decode input: %w", err)
	}
	return nil
}
