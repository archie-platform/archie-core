package proposals

import (
	"context"
	_ "embed" // the starter controls
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/proposals/internal/store"
	"github.com/archie-platform/archie-core/modules/runs"
)

// ErrNoModel means no model is configured to adapt the starter set.
var ErrNoModel = errors.New("no model is configured")

// Completion is a model's reply to one call.
type Completion struct {
	// Model is the name of the model that answered.
	Model string
	Text  string
}

// Models makes one-shot model calls. It returns ErrNoModel when none is
// configured.
type Models interface {
	Complete(ctx context.Context, system, prompt string) (Completion, error)
}

// Inventory lists what the organisation has connected.
type Inventory interface {
	Connected(ctx context.Context) ([]string, error)
}

// UseFirstRun configures first-run drafting. Without models the whole starter
// set is drafted as shipped, and without an inventory it is drafted with no
// connected extensions named.
func (m *Module) UseFirstRun(models Models, inventory Inventory) {
	m.models, m.inventory = models, inventory
}

const (
	// firstRunPurpose names the model call that adapts the starter set.
	firstRunPurpose = "first-run-drafting"
	// firstRunStale is how long a drafting claim holds before another process
	// takes it over.
	firstRunStale = 10 * time.Minute
	// modelTimeout bounds the adaptation call, which is optional.
	modelTimeout = 60 * time.Second
	// maxSummaryRunes bounds a summary the model writes.
	maxSummaryRunes = 400
)

// starterKind is what a starter item is: a control (a hard rule or a
// change-request rule) or a workflow.
const (
	starterControl  = "control"
	starterWorkflow = "workflow"
)

//go:embed starter/no_irreversible_outside_scratch.cedar
var hardRuleNoIrreversibleOutsideScratch string

//go:embed starter/production_change_request.cedar
var changeRuleProduction string

// starterItem is one control or workflow Archie drafts for review on first run.
// Its content ships with the binary: the model chooses and words items, it
// never writes one.
type starterItem struct {
	ID      string
	Kind    string
	Title   string
	Summary string
	// PolicyKind and Policy are the control's Cedar text, added to the set in
	// force when approved.
	PolicyKind string
	Policy     string
	// Name, Workflow and Purpose are the workflow's name, document and purpose.
	Name     string
	Workflow string
	Purpose  string
}

// starterSet returns the starter controls and workflows.
func starterSet() []starterItem {
	return []starterItem{
		{
			ID: "hard-rule-no-irreversible-outside-scratch", Kind: starterControl,
			Title:      "Hard rule: no irreversible change outside scratch and cache directories",
			Summary:    "Refuses any irreversible change to a path outside /tmp, /var/tmp and /var/cache, before any guard runs.",
			PolicyKind: "hard_rules", Policy: hardRuleNoIrreversibleOutsideScratch,
		},
		{
			ID: "change-request-production", Kind: starterControl,
			Title:      "Change-request rule: changes to production need a change request",
			Summary:    "Sends any change to a production target through a change request, after the guards have judged it.",
			PolicyKind: "change_request", Policy: changeRuleProduction,
		},
		{
			ID: "workflow-triage-event", Kind: starterWorkflow,
			Title:   "Workflow: investigate an event and report the findings",
			Summary: "Investigates an event read-only, reports the likely cause and what should happen next, and waits for approval before anything else runs. It has no trigger until you add one.",
			Name:    "triage-event", Workflow: runs.InvestigateDocument(),
			Purpose: "Investigate an event read-only and report the likely cause and the next step.",
		},
	}
}

// FirstRunView is the state of first-run drafting and what it drafted.
type FirstRunView struct {
	// Drafted says drafting has been claimed at least once for the organisation.
	Drafted bool `json:"drafted"`
	// State is drafting, done or failed; empty before the first claim.
	State      string     `json:"state,omitzero" enum:"drafting,done,failed"`
	StartedAt  *time.Time `json:"started_at,omitzero"`
	FinishedAt *time.Time `json:"finished_at,omitzero"`
	// Count is how many drafts the last drafting made.
	Count int    `json:"count"`
	Error string `json:"error,omitzero"`
	// Proposals are the drafts waiting for review, and those already answered.
	Proposals []View `json:"proposals"`
	// ModelCalls are the latest calls made to adapt the starter set, with the
	// request and response of each.
	ModelCalls []store.ModelCall `json:"model_calls"`
}

// FirstRun reports the first-run drafting of the organisation: its state, the
// drafts it made and the model calls behind them.
func (m *Module) FirstRun(ctx context.Context) (FirstRunView, error) {
	out := FirstRunView{Proposals: []View{}, ModelCalls: []store.ModelCall{}}
	run, ok, err := m.store.FirstRun(ctx, m.orgID)
	if err != nil {
		return FirstRunView{}, err
	}
	if ok {
		out.Drafted, out.State, out.Count, out.Error = true, run.State, run.Drafted, run.Error
		out.StartedAt, out.FinishedAt = &run.StartedAt, run.FinishedAt
	}
	rows, err := m.store.StarterProposals(ctx, m.orgID)
	if err != nil {
		return FirstRunView{}, err
	}
	for _, p := range rows {
		v, err := m.get(ctx, p.ID)
		if err != nil {
			return FirstRunView{}, err
		}
		out.Proposals = append(out.Proposals, v)
	}
	calls, err := m.store.ModelCalls(ctx, m.orgID, firstRunPurpose, 10)
	if err != nil {
		return FirstRunView{}, err
	}
	out.ModelCalls = append(out.ModelCalls, calls...)
	return out, nil
}

// DraftStarterSet drafts the starter controls and workflows as proposals for a
// person to review. Nothing it drafts takes effect until a person approves it.
// The first call for an organisation drafts; a later call does nothing unless
// redo is set, and then drafts every starter item that has no live proposal,
// including one that was rejected. It reports false when another process holds
// the drafting.
func (m *Module) DraftStarterSet(ctx context.Context, redo bool) (bool, error) {
	claimed, err := m.store.ClaimFirstRun(ctx, m.orgID, redo, firstRunStale)
	if err != nil || !claimed {
		return false, err
	}
	drafted, err := m.draftStarter(ctx)
	failure := ""
	if err != nil {
		failure = err.Error()
	}
	// The claim is released even when ctx ended, so a restart can take it up.
	if ferr := m.store.FinishFirstRun(context.WithoutCancel(ctx), m.orgID, drafted, failure); ferr != nil {
		return true, errors.Join(err, ferr)
	}
	return true, err
}

func (m *Module) draftStarter(ctx context.Context) (int, error) {
	items := starterSet()
	connected := m.connected(ctx)
	adapted := m.adapt(ctx, items, connected)
	drafted := 0
	var failures []error
	for _, it := range items {
		a, known := adapted[it.ID]
		if known && !a.Include && it.Kind == starterWorkflow {
			continue
		}
		summary := it.Summary
		if known && a.Summary != "" {
			summary = a.Summary
		}
		_, err := m.Propose(ctx, m.starterProposal(it, summary, connected, known))
		switch {
		case errors.Is(err, ErrTaken):
			continue
		case err != nil:
			failures = append(failures, fmt.Errorf("draft %s: %w", it.ID, err))
			continue
		}
		drafted++
	}
	return drafted, errors.Join(failures...)
}

func (m *Module) starterProposal(it starterItem, summary string, connected []string, adapted bool) NewProposal {
	evidence, _ := json.Marshal(map[string]any{"starter": it.ID, "connected": connected, "adapted": adapted}, json.Deterministic(true))
	n := NewProposal{
		Title: it.Title, Summary: summary, Evidence: evidence,
		TargetKind: "organisation", TargetID: m.orgID, ProposedByID: string(governance.SystemID),
	}
	if it.Kind == starterControl {
		n.Kind = KindPolicyChange
		n.Change, _ = json.Marshal(map[string]string{"policy_kind": it.PolicyKind, "policy": it.Policy})
		return n
	}
	n.Kind = KindWorkflowChange
	n.Change, _ = json.Marshal(map[string]string{"name": it.Name, "workflow": it.Workflow, "purpose": it.Purpose})
	return n
}

// connected lists what the organisation has connected. Drafting goes on
// without it, because the list only tailors the summaries.
func (m *Module) connected(ctx context.Context) []string {
	if m.inventory == nil {
		return []string{}
	}
	names, err := m.inventory.Connected(ctx)
	if err != nil {
		m.log.WarnContext(ctx, "list connected extensions for first-run drafting", "error", err)
		return []string{}
	}
	if names == nil {
		return []string{}
	}
	return names
}

// adaptation is the model's answer for one starter item.
type adaptation struct {
	ID      string `json:"id"`
	Include bool   `json:"include"`
	Summary string `json:"summary"`
}

// adapt asks the model which starter items suit what is connected. It returns
// nothing when the model is missing or fails, and the starter set is then
// drafted as shipped. Every call is recorded with its request and response.
func (m *Module) adapt(ctx context.Context, items []starterItem, connected []string) map[string]adaptation {
	if m.models == nil {
		return nil
	}
	type listed struct {
		ID      string `json:"id"`
		Kind    string `json:"kind"`
		Summary string `json:"summary"`
	}
	list := make([]listed, 0, len(items))
	known := make(map[string]bool, len(items))
	for _, it := range items {
		list = append(list, listed{ID: it.ID, Kind: it.Kind, Summary: it.Summary})
		known[it.ID] = true
	}
	prompt, err := json.Marshal(map[string]any{"connected": connected, "starter": list}, json.Deterministic(true))
	if err != nil {
		m.log.ErrorContext(ctx, "encode the first-run drafting request", "error", err)
		return nil
	}
	system := prompts.FirstRunDrafting()
	request, err := json.Marshal(map[string]string{"system": system, "prompt": string(prompt)}, json.Deterministic(true))
	if err != nil {
		m.log.ErrorContext(ctx, "encode the first-run drafting request", "error", err)
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, modelTimeout)
	defer cancel()
	call := store.ModelCall{ID: uuid.New(), OrgID: m.orgID, Purpose: firstRunPurpose, Request: request}
	res, err := m.models.Complete(callCtx, system, string(prompt))
	call.Model = res.Model
	if err == nil {
		call.Response, _ = json.Marshal(map[string]string{"text": res.Text})
	} else {
		call.Error = err.Error()
	}
	if rerr := m.store.RecordModelCall(context.WithoutCancel(ctx), call); rerr != nil {
		m.log.ErrorContext(ctx, "record the first-run drafting model call", "error", rerr)
	}
	if err != nil {
		if !errors.Is(err, ErrNoModel) {
			m.log.WarnContext(ctx, "adapt the starter set; drafting it as shipped", "error", err)
		}
		return nil
	}
	answers, err := readAdaptations(res.Text, known)
	if err != nil {
		m.log.WarnContext(ctx, "read the model's adaptation of the starter set; drafting it as shipped", "error", err)
		return nil
	}
	return answers
}

// readAdaptations reads the model's reply, keeping only answers about starter
// items and summaries of a sensible size.
func readAdaptations(text string, known map[string]bool) (map[string]adaptation, error) {
	text = strings.TrimSpace(text)
	text = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(text, "```json"), "```"), "```")
	var reply struct {
		Items []adaptation `json:"items"`
	}
	if err := json.Unmarshal(jsontext.Value(strings.TrimSpace(text)), &reply); err != nil {
		return nil, fmt.Errorf("the reply is not the expected JSON: %w", err)
	}
	out := make(map[string]adaptation, len(reply.Items))
	for _, a := range reply.Items {
		if !known[a.ID] {
			continue
		}
		a.Summary = strings.TrimSpace(a.Summary)
		if utf8.RuneCountInString(a.Summary) > maxSummaryRunes {
			a.Summary = ""
		}
		out[a.ID] = a
	}
	return out, nil
}
