package chat

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/core"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/chat/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/memory"
	"github.com/archie-platform/archie-core/modules/runs"
)

// principal is who hard rules see acting when the chat agent calls an action.
const principal = judgement.ChatWorkflow

// actingAs is ctx carrying the principal of owner, the person whose
// conversation it is, as a request they made would carry it. It is read from
// the owner's current memberships, so a turn never acts with access its owner
// has since lost. A suspended or retired owner has no turn acting for them.
func (m *Module) actingAs(ctx context.Context, d Deps, owner string) (context.Context, error) {
	if owner == "" {
		return nil, errors.New("the conversation has no owner to act as")
	}
	p, err := d.People.PrincipalFor(ctx, governance.IdentityID(owner))
	if err != nil {
		return nil, fmt.Errorf("read who the conversation acts as: %w", err)
	}
	ctx = governance.WithActor(governance.WithOrg(governance.WithPrincipal(ctx, p), p.Org), owner)
	if err := m.mayAct(ctx, d); err != nil {
		return nil, err
	}
	return ctx, nil
}

// identityLookup reads an identity, which carries its lifecycle. The
// governance module is this source; a Deps whose People only resolves
// principals skips the lifecycle check.
type identityLookup interface {
	Get(context.Context, governance.IdentityID) (governance.Identity, error)
}

// mayAct refuses when the person ctx acts for has been suspended or retired
// since the turn began, so an in-flight turn stops at its next step instead of
// reaching tools on their behalf.
func (m *Module) mayAct(ctx context.Context, d Deps) error {
	p, ok := governance.PrincipalFromContext(ctx)
	if !ok || p.IdentityID == "" {
		return nil
	}
	who, ok := d.People.(identityLookup)
	if !ok {
		return nil
	}
	identity, err := who.Get(ctx, p.IdentityID)
	if err != nil {
		return fmt.Errorf("read whether the account may still act: %w", err)
	}
	if !identity.CanAct() {
		return fmt.Errorf("this account is %s, so the conversation can't act for it", identity.Lifecycle)
	}
	return nil
}

// allowed refuses what the principal in ctx may not do through the
// dashboard, so a tool never reaches further than the person chatting.
func (m *Module) allowed(ctx context.Context, d Deps, action governance.Action, kind governance.ResourceKind, id string) error {
	p, ok := governance.PrincipalFromContext(ctx)
	if !ok {
		return errors.New("no one to act as")
	}
	decision := d.Access.Authorize(ctx, p, action, governance.Resource{Kind: kind, ID: id, Org: p.Org}, governance.AccessContext{})
	switch {
	case decision.Allowed:
		return nil
	case errors.Is(decision.Err, governance.ErrChainUnavailable):
		return errors.New("access policies are unavailable; try again shortly")
	}
	return fmt.Errorf("you may not %s %s %s", action, kind, id)
}

// guarded is tool with its run refused unless the principal may take action
// on a resource of kind and the turn's budgets and rate limits allow it.
func (m *Module) guarded(d Deps, t store.Turn, guard *turnGuard, action governance.Action, kind governance.ResourceKind, tool *core.Tool) *core.Tool {
	run := tool.Execute
	mutating := action != governance.ActionRead
	tool.Execute = func(ctx context.Context, input string) (string, error) {
		if m.disabledChatTools(ctx)[tool.Name] {
			m.noteTool(ctx, t, tool.Name, auditRefused)
			return "", errToolDisabled
		}
		if err := m.mayAct(ctx, d); err != nil {
			m.noteTool(ctx, t, tool.Name, auditRefused)
			return "", err
		}
		if err := m.allowed(ctx, d, action, kind, ""); err != nil {
			m.noteTool(ctx, t, tool.Name, auditRefused)
			return "", err
		}
		if err := m.beforeTool(ctx, d, t, guard, tool.Name, input, mutating); err != nil {
			m.noteTool(ctx, t, tool.Name, auditRefused)
			return "", err
		}
		out, err := run(ctx, input)
		if err != nil {
			m.noteTool(ctx, t, tool.Name, auditRefused)
		} else {
			m.noteTool(ctx, t, tool.Name, auditAllowed)
		}
		return out, err
	}
	return tool
}

// unsafeToolChars are those a model API refuses in a tool name.
var unsafeToolChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func toolName(connector, name string) string {
	return unsafeToolChars.ReplaceAllString(connector+"_"+name, "_")
}

// tools is what the agent may call on turn t: the connector lookups, actions
// and MCP tools the acting principal may use, and the dashboard's own reads.
// Discovery makes the same per-tool decision call makes, so a tool the person
// may not use is never described to the model.
func (m *Module) tools(ctx context.Context, d Deps, t store.Turn) core.ToolSet {
	limits, err := m.chatLimits(ctx, d)
	if err != nil {
		limits = governance.DefaultChatLimits()
	}
	return m.toolsWith(ctx, d, t, newTurnGuard(limits))
}

func (m *Module) toolsWith(ctx context.Context, d Deps, t store.Turn, guard *turnGuard) core.ToolSet {
	set := core.ToolSet{}
	disabled := m.disabledChatTools(ctx)
	// A connector and an MCP server can declare names that collapse to the same
	// tool name. Offering one of them would make the model's call ambiguous, so
	// the name is withheld from both.
	ambiguous := map[string]bool{}
	for _, decl := range d.Toolbox.Declarations(ctx) {
		if decl.Privileged.ProhibitedInChat() {
			continue
		}
		need := governance.ActionRun
		if decl.Kind == connectors.KindLookup {
			need = governance.ActionRead
		}
		if err := m.allowed(ctx, d, need, governance.KindConnector, decl.Connector); err != nil {
			continue
		}
		name := toolName(decl.Connector, decl.Name)
		if disabled[name] || ambiguous[name] {
			continue
		}
		if _, taken := set[name]; taken {
			delete(set, name)
			ambiguous[name] = true
			continue
		}
		set[name] = &core.Tool{
			Name: name, Description: decl.Description, Parameters: []byte(decl.Schema),
			Execute: func(ctx context.Context, input string) (string, error) {
				return m.callWith(ctx, d, t, decl, jsontext.Value(input), guard)
			},
		}
	}
	for _, b := range m.builtinsWith(d, t, guard) {
		if b.kind != "" {
			if err := m.allowed(ctx, d, b.action, b.kind, ""); err != nil {
				continue
			}
		}
		if disabled[b.tool.Name] || ambiguous[b.tool.Name] {
			continue
		}
		if _, taken := set[b.tool.Name]; taken {
			delete(set, b.tool.Name)
			ambiguous[b.tool.Name] = true
			continue
		}
		set[b.tool.Name] = b.tool
	}
	return set
}

func toolSummaries(set core.ToolSet) []prompts.ChatTool {
	out := make([]prompts.ChatTool, 0, len(set))
	for _, t := range set {
		out = append(out, prompts.ChatTool{Name: t.Name, Description: t.Description})
	}
	slices.SortFunc(out, func(a, b prompts.ChatTool) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// errToolUnavailable refuses a call to a tool that is no longer declared by a
// running connector. It names nothing, so a withheld tool never confirms what
// else exists.
var errToolUnavailable = errors.New("that tool isn't available right now")

// errToolDisabled refuses a call to a tool an administrator switched off for
// chat, however the model came to call it.
var errToolDisabled = errors.New("that tool is switched off for chat")

// disabledChatTools is the set of tools an administrator switched off for
// chat. A store that can't answer reads as nothing disabled, since the kill
// switch is a control and not a dependency of every turn.
func (m *Module) disabledChatTools(ctx context.Context) map[string]bool {
	if m.store == nil {
		return nil
	}
	rows, err := m.store.DisabledTools(ctx, m.orgID)
	if err != nil {
		m.log.ErrorContext(ctx, "read disabled chat tools", "error", err)
		return nil
	}
	out := make(map[string]bool, len(rows))
	for _, row := range rows {
		out[row.Tool] = true
	}
	return out
}

// errToolProhibited refuses a call to a tool chat never runs: one that changes
// privileges, accesses secrets or doesn't declare its effects.
var errToolProhibited = errors.New("chat can't run that tool: it changes privileges, accesses secrets or doesn't declare its effects. Use the dashboard")

// declared returns what the running registry declares now for the tool this
// call was offered for. A connector that stopped, or was replaced by one
// declaring fewer tools, leaves the old call refused. The effects are read
// from the running declaration, not the one the call was offered with.
func declared(ctx context.Context, d Deps, decl connectors.Declaration) (connectors.Declaration, bool) {
	for _, current := range d.Toolbox.Declarations(ctx) {
		if current.Connector == decl.Connector && current.Installation == decl.Installation && current.Name == decl.Name && current.Kind == decl.Kind {
			return current, true
		}
	}
	return connectors.Declaration{}, false
}

// call runs a lookup, or judges an action and runs it only as decided. An
// action judgement holds is put to people and comes back to the agent as
// waiting for approval rather than as a failure.
func (m *Module) call(ctx context.Context, d Deps, t store.Turn, decl connectors.Declaration, input jsontext.Value) (string, error) {
	return m.callWith(ctx, d, t, decl, input, nil)
}

func (m *Module) callWith(ctx context.Context, d Deps, t store.Turn, decl connectors.Declaration, input jsontext.Value, guard *turnGuard) (string, error) {
	need := governance.ActionRun
	if decl.Kind == connectors.KindLookup {
		need = governance.ActionRead
	}
	name := toolName(decl.Connector, decl.Name)
	if m.disabledChatTools(ctx)[name] {
		m.noteTool(ctx, t, name, auditRefused)
		return "", errToolDisabled
	}
	if err := m.mayAct(ctx, d); err != nil {
		m.noteTool(ctx, t, name, auditRefused)
		return "", err
	}
	if err := m.allowed(ctx, d, need, governance.KindConnector, decl.Connector); err != nil {
		m.noteTool(ctx, t, name, auditRefused)
		return "", err
	}
	current, ok := declared(ctx, d, decl)
	if !ok {
		m.noteTool(ctx, t, name, auditRefused)
		return "", errToolUnavailable
	}
	if current.Privileged.ProhibitedInChat() {
		m.noteTool(ctx, t, name, auditRefused)
		return "", errToolProhibited
	}
	mutating := decl.Kind == connectors.KindAction && !current.ReadOnly
	if err := m.beforeTool(ctx, d, t, guard, name, string(input), mutating); err != nil {
		m.noteTool(ctx, t, name, auditRefused)
		return "", err
	}
	tool, ok := d.Toolbox.Tool(ctx, decl.Ref())
	if !ok {
		m.noteTool(ctx, t, name, auditRefused)
		return "", errToolUnavailable
	}
	if decl.Kind == connectors.KindLookup {
		return m.lookup(ctx, d, t, decl, tool, input)
	}
	return m.act(ctx, d, t, decl, input)
}

// lookup runs a read-only tool and, when its output is untrusted, taints the
// session before that output reaches the model.
func (m *Module) lookup(ctx context.Context, d Deps, t store.Turn, decl connectors.Declaration, tool connectors.Tool, input jsontext.Value) (string, error) {
	name := toolName(decl.Connector, decl.Name)
	out, found, err := tool.Lookup(ctx, decl.Name, input)
	switch {
	case err != nil:
		m.noteTool(ctx, t, name, auditRefused)
		return "", err
	case !found:
		m.noteTool(ctx, t, name, auditAllowed)
		return "not found", nil
	}
	if err := m.taintIfUntrusted(ctx, t, decl); err != nil {
		m.noteTool(ctx, t, name, auditRefused)
		return "", err
	}
	m.noteTool(ctx, t, name, auditAllowed)
	return out, nil
}

// act judges an action and runs it only as decided. Taint tightens controls
// and never grants them: in a tainted conversation every non-read-only action
// waits for confirmation.
func (m *Module) act(ctx context.Context, d Deps, t store.Turn, decl connectors.Declaration, input jsontext.Value) (string, error) {
	name := toolName(decl.Connector, decl.Name)
	decision, err := d.Judge.Assess(ctx, judgement.Request{
		RunID: t.ID, Key: uuid.NewString(), Connector: decl.Connector, Action: decl.Name, Input: input, Workflow: principal,
	})
	if err != nil {
		m.noteTool(ctx, t, name, auditRefused)
		return "", err
	}
	if m.sessionTainted(ctx, t) && !decl.ReadOnly {
		decision = taintCeiling(decision)
	}
	out, err := d.Judge.Execute(ctx, decision, input, decision.Key)
	switch {
	case errors.Is(err, judgement.ErrHeld):
		held, holdErr := m.hold(ctx, d, t, decision)
		if holdErr != nil {
			m.noteTool(ctx, t, name, auditRefused)
		} else {
			m.noteTool(ctx, t, name, auditHeld)
		}
		return held, holdErr
	case errors.Is(err, connectors.ErrOutcomeUnknown):
		m.noteTool(ctx, t, name, auditRefused)
		return "", fmt.Errorf("the action was started and its outcome is unknown; it may have taken effect, so don't run it again: %w", err)
	case errors.Is(err, connectors.ErrPending):
		m.noteTool(ctx, t, name, auditAllowed)
		return "", fmt.Errorf("the action was started and is still running; check its status instead of running it again: %w", err)
	case err != nil:
		m.noteTool(ctx, t, name, auditRefused)
		return "", err
	}
	if err := m.taintIfUntrusted(ctx, t, decl); err != nil {
		m.noteTool(ctx, t, name, auditRefused)
		return "", err
	}
	m.noteTool(ctx, t, name, auditAllowed)
	return out, nil
}

// memoryWrite refuses a memory write in a tainted conversation. Taint tightens
// controls: a conversation that has read untrusted content cannot write memory,
// and the person can ask again in a fresh conversation.
func (m *Module) memoryWrite(ctx context.Context, t store.Turn) error {
	if m.sessionTainted(ctx, t) {
		return errors.New("this conversation has read untrusted content, so it cannot write memory")
	}
	return nil
}

// sessionTainted reports whether the turn's conversation has ingested
// untrusted content. An unreadable state fails closed as tainted.
func (m *Module) sessionTainted(ctx context.Context, t store.Turn) bool {
	tainted, err := m.store.SessionTainted(ctx, m.orgID, t.Owner, t.SessionID)
	return err != nil || tainted
}

// taintCeiling raises a runnable decision to propose-and-wait with a taint
// verdict, so the existing hold path renders the approval card. A refusal
// (never) is left alone: a confirmation never converts it into a permit.
func taintCeiling(d judgement.Decision) judgement.Decision {
	if !d.Level.Runs() {
		return d
	}
	d.Verdicts = append(d.Verdicts, judgement.Verdict{
		Guard:    "taint",
		Ceiling:  judgement.ProposeAndWait,
		Findings: []judgement.Finding{{Text: "this conversation has ingested untrusted content, so the action waits for confirmation"}},
	})
	d.Level = judgement.ProposeAndWait
	return d
}

// taintIfUntrusted sets the session's taint flag before a tool's output
// reaches the model, when the declaration's trust level is anything but
// trusted. A write that fails is an error, never silently clean output.
func (m *Module) taintIfUntrusted(ctx context.Context, t store.Turn, decl connectors.Declaration) error {
	if decl.TrustLevel == connectors.TrustTrusted {
		return nil
	}
	tainted, err := m.store.SessionTainted(ctx, m.orgID, t.Owner, t.SessionID)
	if err != nil {
		return fmt.Errorf("read the conversation's taint: %w", err)
	}
	if err := m.store.Taint(ctx, m.orgID, t.Owner, t.SessionID); err != nil {
		return fmt.Errorf("record the session's taint: %w", err)
	}
	if !tainted {
		m.note(ctx, t, auditActionTaint, auditTainted, map[string]any{"tool": toolName(decl.Connector, decl.Name)})
	}
	return nil
}

// hold puts an action judgement held to the first step of its escalation
// path and shows the request in the conversation.
func (m *Module) hold(ctx context.Context, d Deps, t store.Turn, decision judgement.Decision) (string, error) {
	path, err := d.Settings.EscalationPath(ctx, decision.Owner(), decision.Level == judgement.Escalate)
	if err != nil {
		return "", fmt.Errorf("find who approves %s %s: %w", decision.Action.Connector, decision.Action.Name, err)
	}
	// A decision that can't be bound completely is never put to anyone.
	approvers := approverIDs(path)
	actionID := uuid.New()
	if err := bindingFor(m.orgID, actionID, uuid.New(), t, decision, approvers, time.Now()).complete(); err != nil {
		return "", fmt.Errorf("hold %s %s: %w", decision.Action.Connector, decision.Action.Name, err)
	}
	key := waitKey(decision.Key)
	request, err := d.Approver.Ask(ctx, t.ID, key, []judgement.Decision{decision}, path)
	if err != nil {
		return "", fmt.Errorf("ask for approval: %w", err)
	}
	binding := bindingFor(m.orgID, actionID, request.ID, t, decision, approvers, request.Deadline)
	digest, err := binding.Digest()
	if err != nil {
		return "", fmt.Errorf("hold %s %s: %w", decision.Action.Connector, decision.Action.Name, err)
	}
	rawBinding, err := json.Marshal(binding)
	if err != nil {
		return "", err
	}
	rawDecision, err := json.Marshal(decision)
	if err != nil {
		return "", err
	}
	rawPath, err := json.Marshal(path)
	if err != nil {
		return "", err
	}
	if _, err := m.store.PutAction(ctx, m.orgID, store.Action{
		ID: actionID, TurnID: t.ID, Key: key, Decision: rawDecision, RequestID: request.ID,
		Path: rawPath, StepDue: request.StepDeadline, Binding: rawBinding, BindingDigest: digest,
		InstallationID: decision.Action.Installation.ID, InstallationScope: decision.Action.Installation.Scope,
	}); err != nil {
		return "", err
	}
	m.record(ctx, t.ID, kindApproval, Approval{
		RequestID: request.ID, Action: decision.Action.Connector + " " + decision.Action.Name,
		Summary: request.Summary, Level: decision.Level.String(), Deadline: request.StepDeadline,
	})
	m.note(ctx, t, auditActionApproval, auditHeld, map[string]any{
		"request_id": request.ID.String(), "tool": toolName(decision.Action.Connector, decision.Action.Name),
	})
	return fmt.Sprintf("held at %s for approval and not run: %s. The operator answers on the approval card in this conversation; don't call it again.",
		decision.Level, heldBecause(decision)), nil
}

// heldBecause lists what held a decision back, for the agent.
func heldBecause(d judgement.Decision) string {
	var parts []string
	for _, v := range d.Verdicts {
		if v.Advisory || v.Ceiling != d.Level {
			continue
		}
		for _, f := range v.Findings {
			parts = append(parts, v.Guard+": "+f.Text)
		}
	}
	if len(parts) == 0 {
		return "no guard allowed it to run unattended"
	}
	return strings.Join(parts, "; ")
}

// waitKey is the key an approval answer comes back under.
func waitKey(key string) string { return "approval:" + key }

// dashboardTool is a builtin with the permission discovery and invocation
// both check. A tool with no kind, such as navigation, is offered to everyone.
type dashboardTool struct {
	tool   *core.Tool
	action governance.Action
	kind   governance.ResourceKind
}

func (m *Module) builtinTool(d Deps, t store.Turn, guard *turnGuard, action governance.Action, kind governance.ResourceKind, tool *core.Tool) dashboardTool {
	return dashboardTool{tool: m.guarded(d, t, guard, action, kind, tool), action: action, kind: kind}
}

// memoryTools are the tools that read and write what Archie remembers. A write
// goes to the acting person's scope, and is refused while the conversation is
// tainted.
func (m *Module) memoryTools(d Deps, t store.Turn, guard *turnGuard) []dashboardTool {
	return []dashboardTool{
		m.builtinTool(d, t, guard, governance.ActionRead, governance.KindMemory, typedTool("memory_list", "List the facts the person you are talking to remembers across conversations, with their ids.", `{"type":"object","properties":{}}`,
			func(ctx context.Context, _ struct{}) (any, error) {
				return d.Memory.Notes(ctx, t.Owner, memory.ClassDurableFact)
			})),
		m.builtinTool(d, t, guard, governance.ActionUpdate, governance.KindMemory, typedTool("memory_save", "Remember a durable fact for the person you are talking to, to use in their later conversations. One fact per call, in a sentence.",
			`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`,
			func(ctx context.Context, in struct {
				Text string `json:"text"`
			},
			) (any, error) {
				if err := m.memoryWrite(ctx, t); err != nil {
					return "", err
				}
				n, err := d.Memory.Remember(audit.WithAgent(ctx, t.ID.String()), t.Owner, in.Text)
				return "remembered as " + n.ID.String(), err
			})),
		m.builtinTool(d, t, guard, governance.ActionUpdate, governance.KindMemory, typedTool("memory_propose_shared", "Propose a fact for everyone in the organisation. An administrator reviews the proposal before anyone else can read it.",
			`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`,
			func(ctx context.Context, in struct {
				Text string `json:"text"`
			},
			) (any, error) {
				if err := m.memoryWrite(ctx, t); err != nil {
					return "", err
				}
				n, err := d.Memory.Propose(audit.WithAgent(ctx, t.ID.String()), t.Owner, in.Text)
				return "proposed for review as " + n.ID.String(), err
			})),
		m.builtinTool(d, t, guard, governance.ActionUpdate, governance.KindMemory, typedTool("memory_forget", "Forget one of the facts the person you are talking to remembers, by its id.",
			`{"type":"object","properties":{"id":{"type":"string","format":"uuid"}},"required":["id"]}`,
			func(ctx context.Context, in struct {
				ID uuid.UUID `json:"id"`
			},
			) (any, error) {
				if err := m.memoryWrite(ctx, t); err != nil {
					return "", err
				}
				ok, err := d.Memory.Forget(audit.WithAgent(ctx, t.ID.String()), t.Owner, in.ID)
				if err != nil {
					// A pending record is an error, not a success: the sentinel says
					// the note was deleted and the record is pending, which the model
					// relays instead of reporting a clean forget.
					return "", err
				}
				if !ok {
					return "nothing is remembered under that id", nil
				}
				return "forgotten", nil
			})),
	}
}

// builtins are the dashboard reads the agent may make: runs, pending
// approvals, what it remembers, and opening a page for the operator.
func (m *Module) builtins(d Deps, t store.Turn) []dashboardTool {
	return m.builtinsWith(d, t, nil)
}

func (m *Module) navigateTool(d Deps, t store.Turn, guard *turnGuard) *core.Tool {
	nav := typedTool("dashboard_navigate", "Offer the operator a link to a dashboard page, such as /runs/ID or /controls.",
		`{"type":"object","properties":{"path":{"type":"string"},"label":{"type":"string"}},"required":["path"]}`,
		func(ctx context.Context, in Navigation) (any, error) {
			if !dashboardPath(in.Path) {
				return nil, fmt.Errorf("%q isn't a dashboard page", in.Path)
			}
			if in.Label == "" {
				in.Label = in.Path
			}
			m.record(ctx, t.ID, kindNavigate, in)
			return "offered the operator a link to " + in.Path, nil
		})
	runNav := nav.Execute
	nav.Execute = func(ctx context.Context, input string) (string, error) {
		if m.disabledChatTools(ctx)[nav.Name] {
			m.noteTool(ctx, t, nav.Name, auditRefused)
			return "", errToolDisabled
		}
		if err := m.beforeTool(ctx, d, t, guard, nav.Name, input, false); err != nil {
			m.noteTool(ctx, t, nav.Name, auditRefused)
			return "", err
		}
		return runNav(ctx, input)
	}
	return nav
}

func (m *Module) builtinsWith(d Deps, t store.Turn, guard *turnGuard) []dashboardTool {
	tools := []dashboardTool{
		m.builtinTool(d, t, guard, governance.ActionRead, governance.KindRun, typedTool("run_list", "List the most recent workflow runs, newest first, with their state, whether each was a dry run, and its error. Dry runs are listed with live ones.",
			`{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":100},"dry":{"type":"boolean","description":"List only dry runs, or only live ones; by default both"},"since":{"type":"string","format":"date-time","description":"Only runs created at or after this time, as RFC 3339"},"until":{"type":"string","format":"date-time","description":"Only runs created at or before this time, as RFC 3339"}}}`,
			func(ctx context.Context, in struct {
				Limit int        `json:"limit"`
				Dry   *bool      `json:"dry"`
				Since *time.Time `json:"since"`
				Until *time.Time `json:"until"`
			},
			) (any, error) {
				if in.Limit <= 0 || in.Limit > 100 {
					in.Limit = 20
				}
				return d.Runs.Recent(ctx, m.orgID, runs.RunFilter{Limit: in.Limit, Dry: in.Dry, Since: in.Since, Until: in.Until})
			})),
		m.builtinTool(d, t, guard, governance.ActionRead, governance.KindRun, typedTool("run_get", "Read one workflow run with its result.",
			`{"type":"object","properties":{"id":{"type":"string","format":"uuid"}},"required":["id"]}`,
			func(ctx context.Context, in struct {
				ID uuid.UUID `json:"id"`
			},
			) (any, error) {
				run, ok, err := d.Runs.Run(ctx, m.orgID, in.ID)
				if err != nil || !ok {
					return "no such run", err
				}
				return run, nil
			})),
		m.builtinTool(d, t, guard, governance.ActionRead, governance.KindEventIngest, typedTool("event_list",
			"List the events that arrived, newest first, with whether a trigger matched and what each matching trigger did: the run it started, or why none started (denied by a hard rule or access, the workflow disabled, or the start failed). An event no trigger matched starts nothing and waits in a group. Use this before saying nothing happened.",
			`{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":100},"matched":{"type":"boolean","description":"Only events a trigger matched, or only those it did not"}}}`,
			func(ctx context.Context, in struct {
				Limit   int   `json:"limit"`
				Matched *bool `json:"matched"`
			},
			) (any, error) {
				return d.Events.RecentEvents(ctx, in.Limit, in.Matched)
			})),
		m.builtinTool(d, t, guard, governance.ActionRead, governance.KindEventIngest, typedTool("group_list",
			"List the groups of events no trigger matched, with how many arrived and when the first and last did. A group is a trigger waiting to be written.",
			`{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":100}}}`,
			func(ctx context.Context, in struct {
				Limit int `json:"limit"`
			},
			) (any, error) {
				return d.Events.UnmatchedGroups(ctx, in.Limit)
			})),
		m.builtinTool(d, t, guard, governance.ActionRead, governance.KindApproval, typedTool("approval_list", "List the approval requests waiting for an answer.", `{"type":"object","properties":{}}`,
			func(ctx context.Context, _ struct{}) (any, error) {
				pending, err := d.Approver.Pending(ctx)
				views := make([]any, 0, len(pending))
				for _, p := range pending {
					views = append(views, p.View())
				}
				return views, err
			})),
		{tool: m.navigateTool(d, t, guard)},
	}
	return append(tools, m.memoryTools(d, t, guard)...)
}

// typedTool is a tool whose input decodes into In and whose result is text,
// or JSON when it isn't a string.
func typedTool[In any](name, description, schema string, run func(context.Context, In) (any, error)) *core.Tool {
	return core.NewTool(name, description, jsontext.Value(schema), func(ctx context.Context, input string) (string, error) {
		var in In
		if strings.TrimSpace(input) != "" {
			if err := json.Unmarshal([]byte(input), &in); err != nil {
				return "", fmt.Errorf("read the input: %w", err)
			}
		}
		out, err := run(ctx, in)
		if err != nil {
			return "", err
		}
		if text, ok := out.(string); ok {
			return text, nil
		}
		raw, err := json.Marshal(out)
		return string(raw), err
	})
}

var pageSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// maxPageDepth is the most segments a dashboard path has: a section, a page
// under it, and one item.
const maxPageDepth = 3

// dashboardPath accepts a path the dashboard's router could serve and nothing
// that could leave the dashboard. The dashboard ships separately, so it, not
// the server, decides whether a page exists and hides a link to one it lacks.
func dashboardPath(path string) bool {
	if path == "/" {
		return true
	}
	rest, ok := strings.CutPrefix(path, "/")
	if !ok {
		return false
	}
	segments := strings.Split(rest, "/")
	if len(segments) > maxPageDepth {
		return false
	}
	for _, s := range segments {
		if !pageSegment.MatchString(s) {
			return false
		}
	}
	return true
}
