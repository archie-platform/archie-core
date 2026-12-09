package proposals

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/proposals/internal/store"
	"github.com/archie-platform/archie-core/modules/runs"
)

// replayable limits dry runs and the events a published trigger runs for to
// the group's most recently received events.
const replayable = 50

// defaultTriggerReviewDays sets how long after drafting an automated trigger
// proposal should be reviewed.
const defaultTriggerReviewDays = 30

// triggerChange is the change of a trigger proposal: the trigger, the workflow
// it starts and the policy added with them, for the group of unmatched events
// that prompted it.
type triggerChange struct {
	GroupID uuid.UUID `json:"group_id"`
	// TriggerID is the id the trigger is saved under, chosen when the proposal
	// is made so that publishing it again replaces the same trigger.
	TriggerID uuid.UUID `json:"trigger_id"`
	Name      string    `json:"name"`
	Owner     string    `json:"owner,omitzero"`
	Purpose   string    `json:"purpose,omitzero"`
	SourceID  uuid.UUID `json:"source_id"`
	// SourceLabel is the source's label when the proposal was made, kept for
	// display after the source is renamed.
	SourceLabel       string            `json:"source_label,omitempty"`
	DeclaredEventType string            `json:"declared_event_type"`
	Filter            map[string]string `json:"filter"`
	When              string            `json:"when,omitzero"`
	Inputs            map[string]string `json:"inputs,omitzero"`
	EndCondition      jsontext.Value    `json:"end_condition,omitzero"`
	ReviewAt          *time.Time        `json:"review_at,omitzero"`
	Findings          []string          `json:"findings,omitzero"`
	// Workflow is the workflow document the trigger starts.
	Workflow   string `json:"workflow"`
	PolicyKind string `json:"policy_kind"`
	// Policy is Cedar policy text added to the set in force when the proposal is
	// approved.
	Policy     string                `json:"policy"`
	DryRunID   *uuid.UUID            `json:"dry_run_id"`
	DryEventID *uuid.UUID            `json:"dry_event_id"`
	DryPreview *events.DryRunPreview `json:"dry_preview,omitzero"`
	// InstalledVersion is the workflow version installed when the proposal was
	// approved.
	InstalledVersion *int `json:"installed_version"`
}

func readTrigger(p store.Proposal) (triggerChange, error) {
	var c triggerChange
	if err := json.Unmarshal(p.Change, &c); err != nil {
		return triggerChange{}, fmt.Errorf("read the trigger of proposal %s: %w", p.ID, err)
	}
	return c, nil
}

var (
	policyID    = regexp.MustCompile(`@id\("([^"]+)"\)`)
	nameChars   = regexp.MustCompile(`[^a-z0-9]+`)
	validName   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	policyKinds = map[string]string{judgement.KindHardRules: "hard rule", judgement.KindChangeRequest: "change request rule"}
)

// summarize describes in plain language what approving the trigger proposal
// does.
func (c triggerChange) summarize(ctx context.Context) string {
	var b strings.Builder
	source := c.SourceLabel
	if source == "" {
		source = c.SourceID.String()
	}
	fmt.Fprintf(&b, "When %s sends %s", source, c.DeclaredEventType)
	if strings.TrimSpace(c.When) != "" {
		fmt.Fprintf(&b, " where %s", c.When)
	} else if len(c.Filter) > 0 {
		pairs := make([]string, 0, len(c.Filter))
		for k, v := range c.Filter {
			pairs = append(pairs, k+"="+v)
		}
		slices.Sort(pairs)
		b.WriteString(" matching " + strings.Join(pairs, ", "))
	}
	fmt.Fprintf(&b, ", Archie runs %q.", c.Name)
	doc, err := runs.ParseDocument(ctx, c.Workflow)
	if err != nil {
		b.WriteString(" The workflow is not valid.")
	}
	for _, line := range doc.Describe() {
		b.WriteString(" " + line + ".")
	}
	if strings.TrimSpace(c.Policy) != "" {
		ids := policyID.FindAllStringSubmatch(c.Policy, -1)
		names := make([]string, 0, len(ids))
		for _, id := range ids {
			names = append(names, id[1])
		}
		fmt.Fprintf(&b, " It adds %s policies", policyKinds[c.PolicyKind])
		if len(names) > 0 {
			b.WriteString(": " + strings.Join(names, ", "))
		}
		b.WriteString(".")
	}
	return b.String()
}

// defaultTriggerPurpose constructs a one-sentence purpose describing why a
// drafted trigger exists.
func defaultTriggerPurpose(g events.Group, name, when string) string {
	source := g.Source
	if source == "" {
		source = g.SourceID.String()
	}
	if strings.TrimSpace(when) != "" {
		return fmt.Sprintf("Handle %s events from %s where %s using %s.", g.DeclaredEventType, source, when, name)
	}
	return fmt.Sprintf("Handle %s events from %s using %s.", g.DeclaredEventType, source, name)
}

// needs is who must approve the proposal: a policy change needs a person with
// authority over policies, and anything else needs the owner.
func (c triggerChange) needs() string {
	if strings.TrimSpace(c.Policy) != "" {
		return NeedsAuthority
	}
	return NeedsOwner
}

// defaultName uses part of the group ID to distinguish groups with the same
// source and event type.
func defaultName(g events.Group) string {
	slug := strings.Trim(nameChars.ReplaceAllString(strings.ToLower(g.Source+"-"+g.DeclaredEventType), "-"), "-")
	if len(slug) > 50 {
		slug = strings.Trim(slug[:50], "-")
	}
	return slug + "-" + g.ID.String()[:6]
}

// check validates the parts of a trigger proposal an approval installs.
func (m *Module) check(ctx context.Context, name, document, policyKind, policy string) error {
	if !validName.MatchString(name) {
		return &runs.InvalidError{Problems: []runs.Problem{{Path: "name", Message: "lowercase letters, digits and hyphens, starting with a letter"}}}
	}
	return m.checkWorkflowPolicy(ctx, document, policyKind, policy)
}

func (m *Module) checkWorkflowPolicy(ctx context.Context, document, policyKind, policy string) error {
	if _, err := runs.ParseDocument(ctx, document); err != nil {
		return err
	}
	return m.checkPolicy(ctx, policyKind, policy)
}

func (m *Module) checkPolicy(ctx context.Context, policyKind, policy string) error {
	if _, ok := policyKinds[policyKind]; !ok {
		return &runs.InvalidError{Problems: []runs.Problem{{Path: "policy_kind", Message: "hard_rules or change_request"}}}
	}
	if strings.TrimSpace(policy) == "" {
		return nil
	}
	return m.policies.Check(ctx, policyKind, policy)
}

// checkTriggerChange validates the workflow, policy, CEL expressions and input
// mappings of c and returns referenced `event_field` dependency paths.
func (m *Module) checkTriggerChange(ctx context.Context, c triggerChange) error {
	_, err := m.validateTriggerChange(ctx, c)
	return err
}

func (m *Module) validateTriggerChange(ctx context.Context, c triggerChange) ([]string, error) {
	if err := m.check(ctx, c.Name, c.Workflow, c.PolicyKind, c.Policy); err != nil {
		return nil, err
	}
	if len(c.EndCondition) > 0 && !c.EndCondition.IsValid() {
		return nil, fmt.Errorf("%w: end_condition must be valid JSON", ErrInvalid)
	}
	doc, err := runs.ParseDocument(ctx, c.Workflow)
	if err != nil {
		return nil, err
	}
	for name := range c.Inputs {
		if _, ok := doc.Inputs[name]; !ok {
			return nil, &runs.InvalidError{Problems: []runs.Problem{{
				Path:    "inputs." + name,
				Message: fmt.Sprintf("input %q is not declared by the workflow", name),
			}}}
		}
	}
	if m.groups == nil {
		return nil, nil
	}
	fields, err := m.groups.ValidateTriggerExpressions(ctx, c.When, c.Inputs, nil, doc.Inputs)
	if err != nil {
		return nil, err
	}
	return fields, nil
}

// proposeTrigger proposes the trigger and workflow for a group of unmatched
// events. A group that already has a live proposal returns it, so edits are
// not replaced with the default investigation workflow.
func (m *Module) proposeTrigger(ctx context.Context, g events.Group, originRunID *uuid.UUID) (store.Proposal, error) {
	existing, err := m.store.ByGroup(ctx, m.orgID, g.ID)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.Proposal{}, err
	}
	stored, err := m.groups.GroupEvents(ctx, g.ID, replayable)
	if err != nil {
		return store.Proposal{}, fmt.Errorf("read the group's events: %w", err)
	}
	change, targets, eventFields, err := m.draftTriggerChange(ctx, g, stored)
	if err != nil {
		return store.Proposal{}, err
	}
	raw, err := json.Marshal(change)
	if err != nil {
		return store.Proposal{}, fmt.Errorf("encode the trigger: %w", err)
	}
	if err := m.createTriggerDraftArtefact(ctx, change, originRunID, targets, eventFields); err != nil {
		return store.Proposal{}, err
	}
	p, err := m.buildTriggerProposal(ctx, g, change, stored, raw, originRunID)
	if err != nil {
		_ = m.retireDraftArtefact(ctx, change.TriggerID)
		return store.Proposal{}, err
	}
	return m.saveTriggerProposal(ctx, g.ID, change.TriggerID, p)
}

func (m *Module) draftTriggerChange(ctx context.Context, g events.Group, stored []events.Stored) (triggerChange, []events.TargetCandidate, []string, error) {
	var sampleFields jsontext.Value
	if len(stored) > 0 {
		sampleFields = stored[0].Fields
	}
	name := defaultName(g)
	when := events.BuildCELCondition(g.Filter, sampleFields)
	workflowDoc := runs.InvestigateDocument()
	inputs := suggestedWorkflowInputs(ctx, workflowDoc, g.Filter, sampleFields)
	owner, resolvedTargets, findings := m.lookupTriggerOwner(ctx, events.ExtractTargetCandidates(g.Filter, sampleFields))
	reviewAt := time.Now().UTC().Add(defaultTriggerReviewDays * 24 * time.Hour)
	change := triggerChange{
		GroupID: g.ID, TriggerID: uuid.New(), Name: name, Owner: owner,
		Purpose: defaultTriggerPurpose(g, name, when), SourceID: g.SourceID, SourceLabel: g.Source,
		DeclaredEventType: g.DeclaredEventType, Filter: g.Filter, When: when, Inputs: inputs,
		ReviewAt: &reviewAt, Findings: findings, Workflow: workflowDoc, PolicyKind: judgement.KindHardRules,
	}
	eventFields, err := m.validateTriggerChange(ctx, change)
	if err != nil {
		return triggerChange{}, nil, nil, err
	}
	return change, resolvedTargets, eventFields, nil
}

func suggestedWorkflowInputs(ctx context.Context, workflowDoc string, filter map[string]string, sampleFields jsontext.Value) map[string]string {
	doc, err := runs.ParseDocument(ctx, workflowDoc)
	if err != nil || len(doc.Inputs) == 0 {
		return nil
	}
	declared := make(map[string]string, len(doc.Inputs))
	for k, spec := range doc.Inputs {
		declared[k] = spec.Type
	}
	suggested := events.SuggestWorkflowInputs(declared, filter, sampleFields)
	if len(suggested) == 0 {
		return nil
	}
	return suggested
}

func (m *Module) buildTriggerProposal(ctx context.Context, g events.Group, c triggerChange, stored []events.Stored, changeRaw jsontext.Value, originRunID *uuid.UUID) (store.Proposal, error) {
	evidence := map[string]any{
		"group": map[string]any{
			"source_id": g.SourceID, "declared_event_type": g.DeclaredEventType, "filter": g.Filter, "count": g.Count,
			"first_seen": g.FirstSeen, "last_seen": g.LastSeen,
		},
		"findings": c.Findings,
	}
	prompted := make([]uuid.UUID, 0, len(stored))
	for _, e := range stored {
		prompted = append(prompted, e.ID)
	}
	if len(stored) > 0 {
		evidence["sample"] = stored[0].Input
	}
	evidenceRaw, err := json.Marshal(evidence)
	if err != nil {
		return store.Proposal{}, fmt.Errorf("encode the evidence: %w", err)
	}
	promptedRaw, err := json.Marshal(prompted)
	if err != nil {
		return store.Proposal{}, fmt.Errorf("encode the prompting events: %w", err)
	}
	var origin uuid.NullUUID
	if originRunID != nil && *originRunID != uuid.Nil {
		origin = uuid.NullUUID{UUID: *originRunID, Valid: true}
	}
	return store.Proposal{
		ID: uuid.New(), OrgID: m.orgID, Kind: KindTrigger,
		ArtefactID: uuid.NullUUID{UUID: c.TriggerID, Valid: true},
		Needs:      c.needs(),
		Title:      "Handle " + g.DeclaredEventType + " from " + g.Source,
		Summary:    c.summarize(ctx),
		Evidence:   evidenceRaw, Change: changeRaw, TargetKind: "event_group", TargetID: g.ID.String(),
		PromptedBy: promptedRaw, OriginRunID: origin, ProposedByID: callerID(ctx),
	}, nil
}

func (m *Module) saveTriggerProposal(ctx context.Context, groupID, triggerID uuid.UUID, p store.Proposal) (store.Proposal, error) {
	created, err := m.store.Create(ctx, p, nil)
	if err != nil {
		_ = m.retireDraftArtefact(ctx, triggerID)
		return store.Proposal{}, err
	}
	if !created {
		_ = m.retireDraftArtefact(ctx, triggerID)
		return m.store.ByGroup(ctx, m.orgID, groupID)
	}
	return m.store.ByID(ctx, m.orgID, p.ID)
}

func (m *Module) lookupTriggerOwner(ctx context.Context, candidates []events.TargetCandidate) (owner string, resolved []events.TargetCandidate, findings []string) {
	if len(candidates) == 0 {
		return "", nil, []string{"no target identified in event fields; assign an owner before publishing"}
	}
	if m.ownerLookup == nil {
		return "", candidates, []string{"target owner lookup is unavailable; assign an owner before publishing"}
	}
	for _, c := range candidates {
		foundOwner, ok, err := m.ownerLookup.LookupTargetOwner(ctx, c.Kind, c.ID)
		if err != nil {
			findings = append(findings, fmt.Sprintf("owner lookup failed for target %s %s: %v", c.Kind, c.ID, err))
			continue
		}
		if ok && strings.TrimSpace(foundOwner) != "" {
			if owner == "" {
				owner = strings.TrimSpace(foundOwner)
			}
			resolved = append(resolved, c)
		}
	}
	if owner == "" {
		findings = append(findings, "no owner found for event targets; assign an owner before publishing")
	}
	return owner, resolved, findings
}

func (m *Module) createTriggerDraftArtefact(ctx context.Context, c triggerChange, originRunID *uuid.UUID, targets []events.TargetCandidate, eventFields []string) error {
	if m.artefacts == nil {
		return nil
	}
	if _, err := m.artefacts.Create(ctx, artefacts.CreateRequest{
		ID:           c.TriggerID,
		OrgID:        m.orgID,
		Kind:         artefacts.KindTrigger,
		Name:         c.Name,
		Owner:        c.Owner,
		Purpose:      c.Purpose,
		Active:       false,
		EndCondition: c.EndCondition,
		ReviewAt:     c.ReviewAt,
		OriginRunID:  originRunID,
	}); err != nil {
		return fmt.Errorf("create trigger artefact: %w", err)
	}
	if err := m.syncTriggerDraftArtefact(ctx, c, targets, eventFields, callerID(ctx)); err != nil {
		_ = m.retireDraftArtefact(ctx, c.TriggerID)
		return err
	}
	return nil
}

func (m *Module) syncTriggerDraftArtefact(ctx context.Context, c triggerChange, targets []events.TargetCandidate, eventFields []string, by string) error {
	if m.artefacts == nil {
		return nil
	}
	tb := events.TriggerBody{
		DeclaredEventType: c.DeclaredEventType,
		Filter:            c.Filter,
		When:              c.When,
		Inputs:            c.Inputs,
	}
	if c.SourceID != uuid.Nil {
		sid := c.SourceID
		tb.SourceID = &sid
	}
	if c.GroupID != uuid.Nil {
		gid := c.GroupID
		tb.GroupID = &gid
	}
	bodyRaw, err := json.Marshal(tb)
	if err != nil {
		return fmt.Errorf("encode trigger draft body: %w", err)
	}
	rev := 0
	if cur, derr := m.artefacts.Draft(ctx, m.orgID, c.TriggerID); derr == nil {
		rev = cur.Revision
	} else if !errors.Is(derr, artefacts.ErrNoDraft) {
		return derr
	}
	if _, err := m.artefacts.PutDraft(ctx, m.orgID, c.TriggerID, bodyRaw, by, rev); err != nil {
		return fmt.Errorf("save trigger draft: %w", err)
	}
	if err := m.artefacts.SetDependencies(ctx, m.orgID, c.TriggerID, draftedTriggerDependencies(c, targets, eventFields)); err != nil {
		return fmt.Errorf("save trigger dependencies: %w", err)
	}
	if classes, err := runs.ActionClassesOfDocument(ctx, c.Workflow); err == nil {
		if err := m.artefacts.SetConsumers(ctx, m.orgID, c.TriggerID, []artefacts.Consumer{{
			ConsumerID:    c.TriggerID,
			ActionClasses: classes,
		}}); err != nil {
			return fmt.Errorf("save trigger consumers: %w", err)
		}
	}
	return nil
}

func draftedTriggerDependencies(c triggerChange, targets []events.TargetCandidate, eventFields []string) []artefacts.Dependency {
	var deps []artefacts.Dependency
	if c.SourceID != uuid.Nil {
		deps = append(deps, artefacts.Dependency{Kind: "source", Ref: c.SourceID.String()})
	}
	if c.DeclaredEventType != "" {
		deps = append(deps, artefacts.Dependency{Kind: "declared_event_type", Ref: c.DeclaredEventType})
	}
	if c.GroupID != uuid.Nil {
		deps = append(deps, artefacts.Dependency{Kind: "event_group", Ref: c.GroupID.String()})
	}
	for _, field := range eventFields {
		deps = append(deps, artefacts.Dependency{Kind: "event_field", Ref: field})
	}
	for _, tgt := range targets {
		ref := tgt.ID
		if tgt.Kind != "" {
			ref = tgt.Kind + ":" + tgt.ID
		}
		deps = append(deps, artefacts.Dependency{Kind: "target", Ref: ref})
	}
	return deps
}

func (m *Module) retireDraftArtefact(ctx context.Context, id uuid.UUID) error {
	if m.artefacts == nil || id == uuid.Nil {
		return nil
	}
	return m.artefacts.Retire(ctx, m.orgID, id)
}

type triggerEdit struct {
	Name         string
	Owner        *string
	Purpose      *string
	When         *string
	Inputs       *map[string]string
	EndCondition jsontext.Value
	ReviewAt     *time.Time
	Workflow     string
	PolicyKind   string
	Policy       string
}

// edit changes a pending trigger proposal's fields, updates its artefact record
// and draft, and clears its dry run because that run no longer represents the
// proposal.
func (m *Module) edit(ctx context.Context, p store.Proposal, ed triggerEdit) error {
	c, err := readTrigger(p)
	if err != nil {
		return err
	}
	applyTriggerEdit(&c, ed)
	eventFields, err := m.validateTriggerChange(ctx, c)
	if err != nil {
		return err
	}
	if err := m.syncEditedTriggerArtefact(ctx, p, c, eventFields); err != nil {
		return err
	}
	patch := map[string]any{
		"name": c.Name, "owner": c.Owner, "purpose": c.Purpose,
		"when": c.When, "inputs": c.Inputs,
		"end_condition": c.EndCondition, "review_at": c.ReviewAt, "findings": c.Findings,
		"workflow": c.Workflow, "policy_kind": c.PolicyKind, "policy": c.Policy,
		"dry_run_id": nil, "dry_event_id": nil, "dry_preview": nil,
	}
	if err := m.store.Patch(ctx, m.orgID, p.ID, patch, c.needs()); err != nil {
		return err
	}
	return m.store.Retitle(ctx, m.orgID, p.ID, p.Title, c.summarize(ctx))
}

func applyTriggerEdit(c *triggerChange, ed triggerEdit) {
	c.Name, c.Workflow, c.PolicyKind, c.Policy = ed.Name, ed.Workflow, ed.PolicyKind, ed.Policy
	if ed.Owner != nil {
		c.Owner = strings.TrimSpace(*ed.Owner)
	}
	if ed.Purpose != nil {
		c.Purpose = strings.TrimSpace(*ed.Purpose)
	}
	if ed.When != nil {
		c.When = strings.TrimSpace(*ed.When)
	}
	if ed.Inputs != nil {
		c.Inputs = maps.Clone(*ed.Inputs)
	}
	if len(ed.EndCondition) > 0 {
		c.EndCondition = ed.EndCondition
	}
	if ed.ReviewAt != nil {
		c.ReviewAt = ed.ReviewAt
	}
	if c.Owner != "" {
		c.Findings = filterOwnerFindings(c.Findings)
	}
}

func (m *Module) syncEditedTriggerArtefact(ctx context.Context, p store.Proposal, c triggerChange, eventFields []string) error {
	if !p.ArtefactID.Valid || m.artefacts == nil {
		return nil
	}
	a, err := m.artefacts.Get(ctx, m.orgID, p.ArtefactID.UUID)
	if err != nil {
		if errors.Is(err, artefacts.ErrNotFound) {
			return nil
		}
		return err
	}
	if u, changed := triggerMetaPatch(a, c); changed {
		if _, uerr := m.artefacts.UpdateMeta(ctx, m.orgID, a.ID, u); uerr != nil {
			return uerr
		}
	}
	return m.syncTriggerDraftArtefact(ctx, c, nil, eventFields, callerID(ctx))
}

func triggerMetaPatch(a artefacts.Artefact, c triggerChange) (artefacts.MetaUpdate, bool) {
	var u artefacts.MetaUpdate
	changed := false
	if c.Name != a.Name {
		u.Name, changed = &c.Name, true
	}
	if c.Owner != a.Owner {
		u.Owner, changed = &c.Owner, true
	}
	if c.Purpose != a.Purpose {
		u.Purpose, changed = &c.Purpose, true
	}
	if len(c.EndCondition) > 0 {
		ec := c.EndCondition
		u.EndCondition, changed = &ec, true
	}
	if c.ReviewAt != nil {
		u.ReviewAt, changed = c.ReviewAt, true
	}
	return u, changed
}

func filterOwnerFindings(findings []string) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		if strings.Contains(f, "owner") {
			continue
		}
		out = append(out, f)
	}
	return out
}

// pick expects events in newest-first order so a missing ID selects the newest.
func pick(stored []events.Stored, id uuid.UUID) (events.Stored, bool) {
	for _, e := range stored {
		if id == uuid.Nil || e.ID == id {
			return e, true
		}
	}
	return events.Stored{}, false
}

// dryRun evaluates a trigger proposal's CEL condition and input mappings across
// stored events and replays one event against its workflow and policy in a dry
// run. A zero eventID replays the most recently received matched event.
func (m *Module) dryRun(ctx context.Context, p store.Proposal, eventID uuid.UUID) error {
	c, err := readTrigger(p)
	if err != nil {
		return err
	}
	if err := m.checkTriggerChange(ctx, c); err != nil {
		return err
	}
	stored, err := m.groups.GroupEvents(ctx, c.GroupID, replayable)
	if err != nil {
		return fmt.Errorf("read the group's events: %w", err)
	}
	preview, err := m.groups.PreviewTrigger(ctx, events.TriggerPreviewRequest{
		SourceID:          c.SourceID,
		DeclaredEventType: c.DeclaredEventType,
		GroupID:           &c.GroupID,
		Filter:            c.Filter,
		When:              c.When,
		Inputs:            c.Inputs,
		Limit:             replayable,
	})
	if err != nil {
		return fmt.Errorf("preview the trigger: %w", err)
	}
	chosen, replayInput, found := pickDryRunEvent(stored, preview, eventID)
	if !found {
		return errNoEvent
	}
	runID, err := m.workflows.StartDry(ctx, runs.DryRequest{
		OrgID: m.orgID, Name: c.Name, Document: c.Workflow, PolicyKind: c.PolicyKind, Policy: c.Policy, Input: replayInput,
	})
	if err != nil {
		return fmt.Errorf("start the dry run: %w", err)
	}
	if err := m.groups.Replayed(ctx, chosen.ID, c.Name, runID); err != nil {
		return fmt.Errorf("record the replay: %w", err)
	}
	return m.store.Patch(ctx, m.orgID, p.ID, map[string]any{
		"dry_run_id":   runID,
		"dry_event_id": chosen.ID,
		"dry_preview":  preview,
	}, c.needs())
}

func pickDryRunEvent(stored []events.Stored, preview events.DryRunPreview, wanted uuid.UUID) (events.Stored, jsontext.Value, bool) {
	if wanted != uuid.Nil {
		for _, pm := range preview.Events {
			if pm.EventID == wanted && len(pm.RunInput) > 0 {
				return events.Stored{ID: pm.EventID, Input: pm.RunInput}, pm.RunInput, true
			}
		}
		ev, ok := pick(stored, wanted)
		return ev, ev.Input, ok
	}
	for _, pm := range preview.Events {
		if pm.Failure == "" && len(pm.RunInput) > 0 {
			return events.Stored{ID: pm.EventID, Input: pm.RunInput}, pm.RunInput, true
		}
	}
	ev, ok := pick(stored, uuid.Nil)
	return ev, ev.Input, ok
}

var errNoEvent = errors.New("the group has no stored event to replay")

func (m *Module) triggerArtefactMeta(ctx context.Context, p store.Proposal, c triggerChange) (owner, purpose string, endCondition jsontext.Value, reviewAt *time.Time, err error) {
	owner = strings.TrimSpace(c.Owner)
	purpose = strings.TrimSpace(c.Purpose)
	endCondition = c.EndCondition
	reviewAt = c.ReviewAt
	if !p.ArtefactID.Valid || m.artefacts == nil {
		return owner, purpose, endCondition, reviewAt, nil
	}
	a, err := m.artefacts.Get(ctx, m.orgID, p.ArtefactID.UUID)
	if err != nil {
		return "", "", nil, nil, err
	}
	if strings.TrimSpace(a.Owner) != "" {
		owner = strings.TrimSpace(a.Owner)
	}
	if strings.TrimSpace(a.Purpose) != "" {
		purpose = strings.TrimSpace(a.Purpose)
	}
	if len(a.EndCondition) > 0 {
		endCondition = a.EndCondition
	}
	if a.ReviewAt != nil {
		reviewAt = a.ReviewAt
	}
	return owner, purpose, endCondition, reviewAt, nil
}

// publishTrigger installs the policy and workflow before saving the trigger so
// the trigger cannot fire before both are available, then runs the trigger for
// the events that prompted it. Every step is idempotent, so a retry after a
// crash repeats none of the effects.
func (m *Module) publishTrigger(ctx context.Context, p store.Proposal) error {
	c, owner, purpose, endCondition, reviewAt, err := m.prepareTriggerPublish(ctx, p)
	if err != nil {
		return err
	}
	by := p.AnsweredByID.String
	if strings.TrimSpace(c.Policy) != "" {
		if _, err := m.policies.Append(ctx, c.PolicyKind, c.Policy, by); err != nil {
			return fmt.Errorf("add the policy: %w", err)
		}
	}
	approvalID := p.ID
	workflow, version, err := m.workflows.InstallWithMeta(ctx, m.orgID, c.Name, c.Workflow, by, runs.WorkflowMeta{
		Owner: owner, Purpose: purpose, ApprovalID: &approvalID,
	})
	if err != nil {
		return fmt.Errorf("install the workflow: %w", err)
	}
	if err := m.store.PatchApproved(ctx, m.orgID, p.ID, map[string]any{"installed_version": version}); err != nil {
		return err
	}
	var originRun *uuid.UUID
	if p.OriginRunID.Valid {
		id := p.OriginRunID.UUID
		originRun = &id
	}
	actionClasses, _ := runs.ActionClassesOfDocument(ctx, c.Workflow)
	groupID := c.GroupID
	spec := events.TriggerSpec{
		ID: c.TriggerID, Name: c.Name, Owner: owner, Purpose: purpose,
		SourceID: c.SourceID, DeclaredEventType: c.DeclaredEventType, Filter: c.Filter,
		When: c.When, Inputs: c.Inputs, GroupID: &groupID, WorkflowID: workflow,
		ActionClasses: actionClasses, EndCondition: endCondition, ReviewAt: reviewAt,
		AuthorID: by, ApprovalID: &approvalID, OriginRunID: originRun,
	}
	if err := m.groups.SaveTrigger(ctx, spec); err != nil {
		return fmt.Errorf("save the trigger: %w", err)
	}
	return m.runPrompting(ctx, p, spec)
}

func (m *Module) prepareTriggerPublish(ctx context.Context, p store.Proposal) (c triggerChange, owner, purpose string, endCondition jsontext.Value, reviewAt *time.Time, err error) {
	c, err = readTrigger(p)
	if err != nil {
		return triggerChange{}, "", "", nil, nil, err
	}
	owner, purpose, endCondition, reviewAt, err = m.triggerArtefactMeta(ctx, p, c)
	if err != nil {
		return triggerChange{}, "", "", nil, nil, err
	}
	if owner == "" {
		return triggerChange{}, "", "", nil, nil, artefacts.ErrOwnerRequired
	}
	if purpose == "" {
		return triggerChange{}, "", "", nil, nil, artefacts.ErrPurposeRequired
	}
	m.applyTriggerDraftBody(ctx, p, &c)
	if err := m.checkTriggerChange(ctx, c); err != nil {
		return triggerChange{}, "", "", nil, nil, err
	}
	return c, owner, purpose, endCondition, reviewAt, nil
}

func (m *Module) applyTriggerDraftBody(ctx context.Context, p store.Proposal, c *triggerChange) {
	if !p.ArtefactID.Valid || m.artefacts == nil {
		return
	}
	d, err := m.artefacts.Draft(ctx, m.orgID, p.ArtefactID.UUID)
	if err != nil {
		return
	}
	var tb events.TriggerBody
	if json.Unmarshal(d.Body, &tb) != nil {
		return
	}
	c.When = tb.When
	c.Inputs = tb.Inputs
	if tb.Filter != nil {
		c.Filter = tb.Filter
	}
}

// runPrompting starts the new trigger's workflow for each stored event that
// prompted the proposal whose condition matches, keyed so a retry starts none
// twice.
func (m *Module) runPrompting(ctx context.Context, p store.Proposal, spec events.TriggerSpec) error {
	var prompted []uuid.UUID
	if err := json.Unmarshal(p.PromptedBy, &prompted); err != nil {
		return fmt.Errorf("read the prompting events: %w", err)
	}
	if len(prompted) == 0 {
		return nil
	}
	stored, err := m.groups.GroupEvents(ctx, *spec.GroupID, replayable)
	if err != nil {
		return fmt.Errorf("read the group's events: %w", err)
	}
	selected := make([]events.Stored, 0, len(stored))
	for _, e := range stored {
		if slices.Contains(prompted, e.ID) {
			selected = append(selected, e)
		}
	}
	if len(selected) == 0 {
		return nil
	}
	ctx = workloadContext(ctx)
	if _, err := m.groups.RunTriggerForEvents(ctx, spec, selected); err != nil {
		if unavailable(err) {
			return fmt.Errorf("replay prompting events: %w", err)
		}
		m.log.WarnContext(ctx, "replay prompting events finished with errors", "proposal", p.ID, "error", err)
	}
	return nil
}

// evidenceOf encodes v as proposal evidence.
func evidenceOf(v any) (jsontext.Value, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode the evidence: %w", err)
	}
	return raw, nil
}
