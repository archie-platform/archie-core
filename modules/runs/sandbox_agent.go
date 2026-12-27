package runs

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/agentloop"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
	"github.com/archie-platform/archie-core/internal/platform/sandboxagent"
	"github.com/archie-platform/archie-core/modules/approvals"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
)

const (
	defaultSandboxLifetime = 10 * time.Minute
	minSandboxLifetime     = time.Minute
	maxSandboxLifetime     = time.Hour
	// sandboxExitGrace is how long a sandbox that has returned its result gets
	// to exit by itself, so the step records how it exited.
	sandboxExitGrace    = 5 * time.Second
	sandboxReleaseLimit = time.Minute
	taskInputTool       = "task_input"
)

// Sandboxes is the sandbox host as a sandboxed agent step uses it once a start
// is judged: the live sandbox, and its removal.
type Sandboxes interface {
	SandboxInstance(id string) (sandbox.Instance, bool)
	ReleaseSandbox(ctx context.Context, id string) (sandbox.WorkspaceResult, error)
}

// sandboxAgentSettings are the settings of the sandbox workflow primitive.
type sandboxAgentSettings struct {
	ID           string         `json:"id,omitzero"`
	Mission      string         `json:"mission" jsonschema:"the task each sandboxed agent performs"`
	Tools        []string       `json:"tools,omitzero" jsonschema:"the lookups and actions the agent may call through Archie, by tool name"`
	Angles       []string       `json:"angles,omitzero" jsonschema:"one sandboxed agent per angle, each given its angle with the mission; omit for a single agent"`
	Model        string         `json:"model,omitzero" jsonschema:"organisation model alias; omit to use the default"`
	ExtraRules   string         `json:"extra_rules,omitzero" jsonschema:"appended to the agent's system prompt"`
	Lifetime     string         `json:"lifetime,omitzero" jsonschema:"how long each sandbox may run, between 1m and 1h; 10m when omitted"`
	ReadOnly     bool           `json:"read_only,omitzero" jsonschema:"mount the workspace read-only and restrict the agent to read-only tools"`
	ProtectTests bool           `json:"protect_tests,omitzero" jsonschema:"forbid editing test files in this step"`
	Result       map[string]any `json:"result,omitzero" jsonschema:"JSON Schema for the structured object a single sandboxed agent must return"`
}

func (s sandboxAgentSettings) valid() error {
	if strings.TrimSpace(s.Mission) == "" {
		return errors.New("a sandboxed agent needs a mission")
	}
	if err := governance.ValidateAgentModelAlias(s.Model); err != nil {
		return err
	}
	if err := distinct("tools", s.Tools); err != nil {
		return err
	}
	if err := distinct("angles", s.Angles); err != nil {
		return err
	}
	if s.Lifetime != "" {
		if d, err := time.ParseDuration(s.Lifetime); err != nil || d < minSandboxLifetime || d > maxSandboxLifetime {
			return errors.New("lifetime is a duration between 1m and 1h, such as 10m")
		}
	}
	if s.Result != nil {
		if len(s.Angles) > 1 {
			return errors.New("result schema cannot be combined with multiple angles")
		}
		if _, _, err := compileResultSchema(s.Result); err != nil {
			return fmt.Errorf("result: %w", err)
		}
	}
	return nil
}

// distinct rejects an empty entry or a repeated one.
func distinct(field string, values []string) error {
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%s has an empty entry", field)
		}
		if seen[v] {
			return fmt.Errorf("%s names %q twice", field, v)
		}
		seen[v] = true
	}
	return nil
}

func (s sandboxAgentSettings) lifetime() time.Duration {
	d, err := time.ParseDuration(s.Lifetime)
	if err != nil || d <= 0 {
		return defaultSandboxLifetime
	}
	return d
}

// angleList is one entry per agent: the angles, or a single empty one.
func (s sandboxAgentSettings) angleList() []string {
	if len(s.Angles) == 0 {
		return []string{""}
	}
	return s.Angles
}

// sandboxOutput is what a sandboxed agent returns. It is untrusted: the agent
// read untrusted data and nothing here has been judged yet.
type sandboxOutput struct {
	Findings        string            `json:"findings"`
	ProposedActions []proposedAction  `json:"proposed_actions,omitzero"`
	Artefacts       []draftedArtefact `json:"artefacts,omitzero"`
}

type proposedAction struct {
	Tool   string         `json:"tool"`
	Input  jsontext.Value `json:"input,omitzero"`
	Reason string         `json:"reason"`
}

type draftedArtefact struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

const sandboxResultSchema = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "findings": {"type": "string", "description": "what you found, with the evidence"},
    "proposed_actions": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "tool": {"type": "string", "description": "the tool name of the action"},
          "input": {"type": "object", "description": "the input you would call it with"},
          "reason": {"type": "string"}
        },
        "required": ["tool", "reason"]
      }
    },
    "artefacts": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "kind": {"type": "string"},
          "title": {"type": "string"},
          "body": {"type": "string"}
        },
        "required": ["kind", "title", "body"]
      }
    }
  },
  "required": ["findings"]
}`

// resultCollector takes the one result a sandboxed agent returns through the
// tool endpoint.
type resultCollector struct {
	mu           sync.Mutex
	output       *sandboxOutput
	structured   jsontext.Value
	rawSchema    jsontext.Value
	resultSchema *jsonschema.Resolved
	done         chan struct{}
}

func newResultCollector(rawSchema []byte, resolved *jsonschema.Resolved) *resultCollector {
	schema := jsontext.Value(sandboxResultSchema)
	if len(rawSchema) > 0 {
		schema = jsontext.Value(rawSchema)
	}
	return &resultCollector{
		rawSchema:    schema,
		resultSchema: resolved,
		done:         make(chan struct{}),
	}
}

func (c *resultCollector) returned() (*sandboxOutput, jsontext.Value) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.output, c.structured
}

func (c *resultCollector) take(_ context.Context, input jsontext.Value) (string, error) {
	if c.resultSchema != nil {
		if _, err := decodeResult(input, c.resultSchema); err != nil {
			return "", err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.structured) > 0 {
			return "", errors.New("a result was already returned")
		}
		c.structured = slices.Clone(input)
		close(c.done)
		return "recorded", nil
	}
	var out sandboxOutput
	if err := json.Unmarshal(input, &out, json.RejectUnknownMembers(true)); err != nil {
		return "", fmt.Errorf("the result doesn't match its schema: %w", err)
	}
	if strings.TrimSpace(out.Findings) == "" {
		return "", errors.New("the result needs findings")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.output != nil {
		return "", errors.New("a result was already returned")
	}
	c.output = &out
	close(c.done)
	return "recorded", nil
}

func (c *resultCollector) tools(input jsontext.Value) []LocalTool {
	if len(input) == 0 {
		input = jsontext.Value("{}")
	}
	return []LocalTool{
		{
			Name: taskInputTool, Description: "Return the input of this run.",
			Schema: jsontext.Value(`{"type":"object","additionalProperties":false}`),
			Run:    func(context.Context, jsontext.Value) (string, error) { return string(input), nil },
		},
		{
			Name: "return_result", Description: "Return the result of this step. Call it once, when you have it.",
			Schema: c.rawSchema, Run: c.take,
		},
	}
}

// sandboxOutcome is what became of one sandboxed agent. It is recorded as the
// step's output, so a resumed run reports it without starting the sandbox again.
type sandboxOutcome struct {
	Index int    `json:"index"`
	Angle string `json:"angle,omitzero"`
	Task  string `json:"task"`
	// State is returned, failed, held (judgement did not let the start run) or
	// skipped (a dry run that doesn't execute the start).
	State  string `json:"state"`
	Reason string `json:"reason,omitzero"`
	// Class is the action class of the judged sandbox policy.
	Class     string `json:"class,omitzero"`
	ReadOnly  bool   `json:"read_only,omitzero"`
	Image     string `json:"image,omitzero"`
	SandboxID string `json:"sandbox_id,omitzero"`
	// Exit says how the sandbox ended: the backend's detail when it exited
	// by itself, or that it was released.
	Exit           string           `json:"exit,omitzero"`
	Output         *sandboxOutput   `json:"output,omitzero"`
	Structured     jsontext.Value   `json:"structured,omitzero"`
	Calls          []ToolCallRecord `json:"calls,omitzero"`
	Findings       []ToolFinding    `json:"findings,omitzero"`
	OutcomeUnknown bool             `json:"outcome_unknown,omitzero"`
}

// sandboxPlan is one agent's judged start.
type sandboxPlan struct {
	angle    string
	policy   sandbox.Policy
	decision judgement.Decision
	// approval is the answer that lets a held start run. The start then runs
	// as part of the step, because only the step can give it its tool endpoint.
	approval *judgement.Approval
	// refused is why a held start was not approved and will not run.
	refused string
}

// runs reports whether the start may be executed now.
func (pl sandboxPlan) runs() bool { return pl.decision.Level.Runs() || pl.approval != nil }

var nonTaskChars = regexp.MustCompile(`[^a-z0-9-]+`)

// sandboxTask names the sandbox of one agent. The backend uses it as a label,
// so it stays short and plain.
func sandboxTask(runID uuid.UUID, step string, index int) string {
	task := "run-" + runID.String()[:8] + "-" + strings.Trim(nonTaskChars.ReplaceAllString(strings.ToLower(step), "-"), "-") + "-" + strconv.Itoa(index)
	return strings.TrimRight(task[:min(len(task), 63)], "-")
}

func sandboxSystem(org, instructions string, s sandboxAgentSettings, angle string) string {
	parts := []string{prompts.SandboxAgent()}
	for _, text := range []string{org, instructions} {
		if strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	parts = append(parts, s.Mission)
	if strings.TrimSpace(s.ExtraRules) != "" {
		parts = append(parts, s.ExtraRules)
	}
	if angle != "" {
		parts = append(parts, "Your angle on this task: "+angle)
	}
	return strings.Join(parts, "\n\n")
}

// sandboxPolicy is the action that starts one agent. It asks for no egress and
// no credentials: the agent works through the tool endpoint and the model
// provider. When the run names a repository, the sandbox starts with it mounted
// as the workspace and the task brief in the environment, so a dry run has
// nothing further to narrow.
func sandboxPolicy(rc *Context, p *progress, name string, index int, s sandboxAgentSettings, angle string, attempts int, model governance.Model, repo Repository, hasRepo bool) (sandbox.Policy, error) {
	lifetime := s.lifetime()
	env := map[string]string{
		sandboxagent.EnvModel:        model.Model,
		sandboxagent.EnvModelClass:   model.Class,
		sandboxagent.EnvModelBaseURL: model.BaseURL,
		sandboxagent.EnvSystem:       sandboxSystem(p.pin.instructions, p.instructions, s, angle),
		sandboxagent.EnvMaxSteps:     strconv.Itoa(attempts),
		sandboxagent.EnvWallClock:    (lifetime - lifetime/10).String(),
	}
	pol := sandbox.Policy{
		Kind:     sandbox.WorkloadAgent,
		Task:     sandboxTask(rc.RunID(), name, index),
		ToolSet:  s.Tools,
		Lifetime: sandbox.Duration(lifetime),
		Env:      env,
	}
	if hasRepo {
		ws := repo.workspace()
		ws.ReadOnly = s.ReadOnly
		if p.workspace != nil {
			ws.Path = cmp.Or(p.workspace.Dir, ws.Path)
			ws.Ref = cmp.Or(p.workspace.Branch, ws.Ref)
			ws.Base = cmp.Or(p.workspace.BaseRef, ws.Base)
		}
		pol.Workspace = ws
		briefJSON, err := brief(rc.RunID().String(), rc.Workflow(), repo, s.Mission)
		if err != nil {
			return sandbox.Policy{}, fmt.Errorf("step %q: encode task brief: %w", name, err)
		}
		env[sandboxagent.EnvTaskBrief] = string(briefJSON)
	}
	if s.ReadOnly {
		env[sandboxagent.EnvReadOnly] = "1"
	}
	if s.ProtectTests {
		env[sandboxagent.EnvProtectTests] = "1"
	}
	return pol, nil
}

func modelEndpoint(model governance.Model) sandbox.ModelEndpoint {
	ep := sandbox.ModelEndpoint{Name: cmp.Or(model.Provider, "model"), Class: model.Class, BaseURL: model.BaseURL}
	if model.APIKeyCredentialID != nil {
		ep.CredentialID = *model.APIKeyCredentialID
	}
	return ep
}

func checkSandboxSetup(d Deps, rc *Context, p *progress, name string, s sandboxAgentSettings) ([]string, error) {
	if d.Sandboxes == nil || d.Endpoints == nil || d.EndpointURL == "" {
		return nil, errors.New("sandboxed agents are not configured: the instance has no sandbox host or tool endpoint")
	}
	if err := s.valid(); err != nil {
		return nil, err
	}
	angles := s.angleList()
	limit, err := rc.Step("sandbox-limit:"+name, func(ctx context.Context, _ string) (int, error) {
		return d.Settings.SandboxAgentsPerRun(ctx)
	})
	if err != nil {
		return nil, err
	}
	if p.sandboxAgents+len(angles) > limit {
		return nil, fmt.Errorf("step %q would start %d sandboxed agents and the run has started %d, over the organisation's limit of %d per run", name, len(angles), p.sandboxAgents, limit)
	}
	p.sandboxAgents += len(angles)
	return angles, nil
}

// runSandboxAgent starts the sandboxed agents of one step, one per angle. Each
// start is judged as its own action and is its own step. The agents run
// together, and their outputs join as the step's result.
func runSandboxAgent(d Deps, rc *Context, p *progress, name string, s sandboxAgentSettings) (StepResult, error) {
	angles, err := checkSandboxSetup(d, rc, p, name, s)
	if err != nil {
		return StepResult{}, err
	}
	attempts, err := stepBudget(rc.Context(), d.Settings)
	if err != nil {
		return StepResult{}, err
	}
	model := p.pin.models[modelAlias(s.Model)].model
	repo, hasRepo, err := repositoryOf(rc.run.Input)
	if err != nil {
		return StepResult{}, fmt.Errorf("step %q: %w", name, err)
	}
	var (
		resultRaw      []byte
		resultResolved *jsonschema.Resolved
	)
	if s.Result != nil {
		resultRaw, resultResolved, err = compileResultSchema(s.Result)
		if err != nil {
			return StepResult{}, fmt.Errorf("step %q result: %w", name, err)
		}
	}
	plans := make([]sandboxPlan, len(angles))
	for i, angle := range angles {
		policy, err := sandboxPolicy(rc, p, name, i, s, angle, attempts.MaxSteps, model, repo, hasRepo)
		if err != nil {
			return StepResult{}, err
		}
		plan := sandboxPlan{angle: angle, policy: policy}
		raw, err := json.Marshal(plan.policy, json.Deterministic(true))
		if err != nil {
			return StepResult{}, fmt.Errorf("step %q: encode sandbox policy: %w", name, err)
		}
		plan.decision, err = rc.Step("judge-start:"+name+":"+strconv.Itoa(i), func(ctx context.Context, key string) (judgement.Decision, error) {
			return d.Judge.Assess(ctx, rc.request(key, connectors.SandboxToolName, connectors.SandboxStartAction, raw))
		})
		if err != nil {
			return StepResult{}, err
		}
		plans[i] = plan
	}
	if err := d.approveStarts(rc, plans); err != nil {
		return StepResult{}, err
	}
	outcomes, err := rc.Step("sandbox-output:"+name, func(ctx context.Context, _ string) ([]sandboxOutcome, error) {
		return d.runSandboxes(ctx, rc, p, name, s, model, repo, hasRepo, resultRaw, resultResolved, plans)
	})
	if err != nil {
		return StepResult{}, err
	}
	// The calls the sandboxes made sit after the step's own record. A resumed
	// run moves past them here, as an agent loop does when it replays.
	if _, err := skipJournal(rc.Context(), rc, name); err != nil {
		return StepResult{}, err
	}
	res, err := sandboxResult(rc, p, name, s.Result != nil, outcomes)
	if err == nil {
		p.needsSettle = true
	}
	return res, err
}

// approveStarts settles each held start in turn, before any sandbox of the step
// starts, so a run that waits holds nothing.
func (d Deps) approveStarts(rc *Context, plans []sandboxPlan) error {
	for i := range plans {
		plan, err := d.approveStart(rc, plans[i])
		if err != nil {
			return err
		}
		plans[i] = plan
	}
	return nil
}

// approveStart waits for the answer to a start that judgement holds. The wait
// is the same durable wait an approval has. A dry run asks nobody, and its
// start stays held.
func (d Deps) approveStart(rc *Context, plan sandboxPlan) (sandboxPlan, error) {
	dec := plan.decision
	if dec.Level.Runs() || rc.Dry() {
		return plan, nil
	}
	if dec.Level == judgement.Never {
		plan.refused = "the sandbox start was refused: " + dec.Reason
		return plan, nil
	}
	request, answer, err := askThroughPath(rc, d.Approver, d.Settings, dec.Key, []judgement.Decision{dec})
	if err != nil {
		return plan, err
	}
	if request.State != approvals.StateApproved {
		plan.refused = "the held sandbox start was " + request.State + " and did not run"
		return plan, nil
	}
	fresh, err := rc.Step("judge-again:"+dec.Key, func(ctx context.Context, key string) (judgement.Decision, error) {
		return d.Judge.Assess(ctx, rc.request(key, dec.Action.Connector, dec.Action.Name, dec.Action.Input))
	})
	if err != nil {
		return plan, err
	}
	switch next, why := afterApproval(dec, fresh); next {
	case reaskPerson, refuseAction:
		plan.refused = "the held sandbox start was approved and not run: " + why
		return plan, nil
	case runFresh:
		plan.decision = fresh
		return plan, nil
	}
	if _, err := rc.Step("count:"+dec.Key, func(ctx context.Context, _ string) (bool, error) {
		return true, d.Approver.Accept(ctx, request.ID)
	}); err != nil {
		return plan, err
	}
	approval := answer.Approval(dec)
	plan.approval = &approval
	return plan, nil
}

// skipJournal moves the run past the calls recorded for step name and returns
// how many there were.
func skipJournal(ctx context.Context, rc *Context, name string) (int64, error) {
	j := rc.Journal[agentloop.Entry]("agent:" + name)
	for pos := int64(0); ; pos++ {
		e, err := j.Lookup(ctx, pos)
		if err != nil || e == nil {
			return pos, err
		}
	}
}

// runSandboxes runs the planned agents together and waits for all of them.
// When the run is cancelled or loses its lease, every sandbox is removed before
// it returns.
func (d Deps) runSandboxes(ctx context.Context, rc *Context, p *progress, name string, s sandboxAgentSettings, model governance.Model, repo Repository, hasRepo bool, resultRaw []byte, resultResolved *jsonschema.Resolved, plans []sandboxPlan) ([]sandboxOutcome, error) {
	// An earlier attempt may have made calls and died before recording the
	// outcome. Lookups can be made again; an action may already have taken effect.
	prior, err := skipJournal(ctx, rc, name)
	if err != nil {
		return nil, err
	}
	if prior > 0 && slices.ContainsFunc(plans, func(pl sandboxPlan) bool {
		return pl.runs() && !pl.decision.Action.Effect.ReadOnly
	}) {
		return nil, fmt.Errorf("%w: an earlier attempt called tools that may change something and did not record how it ended", ErrOutcomeUnknown)
	}
	group, err := NewEndpointGroup(ctx, rc, name)
	if err != nil {
		return nil, err
	}
	outcomes := make([]sandboxOutcome, len(plans))
	var wg sync.WaitGroup
	for i, plan := range plans {
		wg.Go(func() {
			outcomes[i] = d.runSandbox(ctx, rc, p, name, s, model, repo, hasRepo, resultRaw, resultResolved, group, i, plan)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, o := range outcomes {
		if o.OutcomeUnknown {
			return outcomes, fmt.Errorf("%w: a sandboxed agent's action may have taken effect and its outcome is not confirmed", ErrOutcomeUnknown)
		}
	}
	return outcomes, nil
}

// runSandbox starts one sandboxed agent and waits for its result, its exit or
// the end of its lifetime. The sandbox and its tool endpoint credential are
// removed on every path out.
func (d Deps) runSandbox(ctx context.Context, rc *Context, p *progress, name string, s sandboxAgentSettings, model governance.Model, repo Repository, hasRepo bool, resultRaw []byte, resultResolved *jsonschema.Resolved, group *EndpointGroup, index int, plan sandboxPlan) (out sandboxOutcome) {
	out = sandboxOutcome{Index: index, Angle: plan.angle, Task: plan.policy.Task, ReadOnly: plan.decision.Action.Effect.ReadOnly}
	switch {
	case plan.refused != "":
		out.State, out.Reason = "failed", plan.refused
		return out
	case !plan.runs():
		out.State, out.Reason = "held", plan.decision.Level.String()
		return out
	case !rc.mayExecute(plan.decision):
		out.State, out.Reason = "skipped", "dry run: the sandbox policy is not read-only, so the start was judged and not executed"
		return out
	}
	fail := func(err error) sandboxOutcome {
		out.State, out.Reason = "failed", err.Error()
		return out
	}
	collector := newResultCollector(resultRaw, resultResolved)
	binding, err := d.Endpoints.Bind(ctx, ToolEndpointRequest{
		Context: rc, Step: name, Declarations: p.pin.decls, Toolbox: d.Toolbox, Judge: d.Judge, Memory: d.Memory,
		AllowedTools: s.Tools, ReadOnly: out.ReadOnly, Lifetime: s.lifetime(),
		Group: group, Local: collector.tools(p.input),
	})
	if err != nil {
		return fail(fmt.Errorf("open the tool endpoint: %w", err))
	}
	defer func() { _ = binding.Close() }()

	started, err := d.startJudgedSandbox(ctx, rc.OrgID(), binding.Token(), model, plan)
	if err != nil {
		return fail(err)
	}
	out.Class, out.Image, out.SandboxID = started.ActionClass, started.Image, started.SandboxID
	released := false
	defer func() {
		if !released {
			_, _ = d.releaseSandbox(ctx, started.SandboxID)
		}
	}()

	inst, ok := d.Sandboxes.SandboxInstance(started.SandboxID)
	if !ok {
		return fail(errors.New("the sandbox is no longer running"))
	}
	wait(ctx, &out, inst, collector, s.lifetime())
	out.Output, out.Structured = collector.returned()
	out.Calls, out.Findings, out.OutcomeUnknown = binding.Calls(), binding.Findings(), binding.OutcomeUnknown()
	switch {
	case ctx.Err() != nil:
		out.State, out.Reason = "failed", "the step was cancelled"
	case out.Output != nil || len(out.Structured) > 0:
		out.State = "returned"
	default:
		out.State = "failed"
		out.Reason = cmp.Or(out.Reason, "the agent exited without returning a result: "+out.Exit)
	}
	released = true
	wsRes, releaseErr := d.releaseSandbox(ctx, started.SandboxID)
	if err := d.applySandboxWorkspace(ctx, rc, p, repo, hasRepo, out, plan.decision.Key, wsRes, releaseErr); err != nil {
		return fail(err)
	}
	return out
}

func (d Deps) startJudgedSandbox(ctx context.Context, orgID, token string, model governance.Model, plan sandboxPlan) (sandbox.StartResult, error) {
	startCtx := sandbox.WithRuntimeEndpoints(connectors.WithScope(ctx, connectors.Scope{OrgID: orgID}), sandbox.RuntimeEndpoints{
		ToolEndpoint:   &sandbox.ServiceEndpoint{Name: "archie-tools", URL: d.EndpointURL, Token: token},
		ModelProviders: []sandbox.ModelEndpoint{modelEndpoint(model)},
	})
	var (
		raw string
		err error
	)
	if plan.approval != nil {
		raw, err = d.Judge.ExecuteApproved(startCtx, plan.decision, *plan.approval, plan.decision.Action.Input, plan.decision.Key)
	} else {
		raw, err = d.Judge.Execute(startCtx, plan.decision, plan.decision.Action.Input, plan.decision.Key)
	}
	if err != nil {
		return sandbox.StartResult{}, fmt.Errorf("start the sandbox: %w", err)
	}
	var started sandbox.StartResult
	if err := json.Unmarshal([]byte(raw), &started); err != nil {
		return sandbox.StartResult{}, fmt.Errorf("read the sandbox start: %w", err)
	}
	return started, nil
}

func (d Deps) applySandboxWorkspace(ctx context.Context, rc *Context, p *progress, repo Repository, hasRepo bool, out sandboxOutcome, key string, wsRes sandbox.WorkspaceResult, releaseErr error) error {
	if out.State != "returned" || out.ReadOnly || !hasRepo || d.Repos == nil || p.workspace == nil {
		return nil
	}
	if releaseErr != nil {
		return fmt.Errorf("collect sandbox workspace: %w", releaseErr)
	}
	if wsRes.Format == sandbox.WorkspaceFormatNone {
		return nil
	}
	if err := d.Repos.ApplyWorkspace(ctx, RepoApplyWorkspaceRequest{
		RunID: rc.RunID(), OrgID: rc.OrgID(), Repository: repo,
		Workspace: *p.workspace, Result: wsRes, Key: key,
	}); err != nil {
		return fmt.Errorf("apply sandbox workspace changes: %w", err)
	}
	return nil
}

// wait blocks until the agent returns its result, the sandbox exits, the
// lifetime ends or the step is cancelled, and records how it ended in out.
func wait(ctx context.Context, out *sandboxOutcome, inst sandbox.Instance, c *resultCollector, lifetime time.Duration) {
	timer := time.NewTimer(lifetime)
	defer timer.Stop()
	select {
	case <-c.done:
		// Give the process a moment to exit by itself, so the exit is on record.
		grace := time.NewTimer(sandboxExitGrace)
		defer grace.Stop()
		select {
		case <-inst.Exited():
			out.Exit = cmp.Or(inst.ExitDetail(), "exited")
		case <-grace.C:
			out.Exit = "released after its result was returned"
		case <-ctx.Done():
		}
	case <-inst.Exited():
		out.Exit = cmp.Or(inst.ExitDetail(), "exited")
	case <-timer.C:
		out.Exit, out.Reason = "released at the end of its lifetime", "the sandbox ran out of time"
	case <-ctx.Done():
		out.Exit = "released because the step was cancelled"
	}
}

// releaseSandbox removes the sandbox even when the step's context is gone.
func (d Deps) releaseSandbox(ctx context.Context, id string) (sandbox.WorkspaceResult, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sandboxReleaseLimit)
	defer cancel()
	return d.Sandboxes.ReleaseSandbox(ctx, id)
}

// sandboxResult is the step's result: what each agent returned, marked as
// untrusted with where it came from, beside the facts about how it ran.
func sandboxResult(rc *Context, p *progress, name string, structured bool, outcomes []sandboxOutcome) (StepResult, error) {
	agents := make([]any, 0, len(outcomes))
	var returned, failed int
	for _, o := range outcomes {
		switch o.State {
		case "returned":
			returned++
		case "failed":
			failed++
		}
		p.stopped = p.stopped || o.OutcomeUnknown
		agent := map[string]any{
			"index": o.Index, "angle": o.Angle, "task": o.Task, "state": o.State, "reason": o.Reason,
			"class": o.Class, "exit": o.Exit, "tool_calls": len(o.Calls), "refused_calls": len(o.Findings),
		}
		if o.Output != nil {
			text, err := json.Marshal(o.Output, json.Deterministic(true))
			if err != nil {
				return StepResult{}, fmt.Errorf("step %q: encode output: %w", name, err)
			}
			agent["output"] = MarkSandboxOutput(o.Task, rc.RunID().String(), name, string(text))
			agent["provenance"] = Provenance{
				Kind: ProvenanceSandboxOutput, Source: o.Task, Trust: connectors.TrustUntrusted,
				RunID: rc.RunID().String(), Step: name,
			}
		} else if len(o.Structured) > 0 {
			agent["output"] = MarkSandboxOutput(o.Task, rc.RunID().String(), name, string(o.Structured))
			agent["provenance"] = Provenance{
				Kind: ProvenanceSandboxOutput, Source: o.Task, Trust: connectors.TrustUntrusted,
				RunID: rc.RunID().String(), Step: name,
			}
		}
		agents = append(agents, agent)
	}
	if returned == 0 && failed > 0 {
		return StepResult{}, fmt.Errorf("step %q: no sandboxed agent returned a result: %s", name, firstFailure(outcomes))
	}
	if structured && len(outcomes) == 1 && len(outcomes[0].Structured) > 0 {
		var fields map[string]any
		if err := json.Unmarshal(outcomes[0].Structured, &fields); err != nil {
			return StepResult{}, fmt.Errorf("step %q: decode structured result: %w", name, err)
		}
		summary, _ := fields["summary"].(string)
		if strings.TrimSpace(summary) == "" {
			summary = "sandboxed agent returned a structured result"
		}
		return StepResult{Summary: summary, Result: fields}, nil
	}
	return StepResult{
		Summary: fmt.Sprintf("%d of %d sandboxed agents returned a result", returned, len(outcomes)),
		Result:  map[string]any{"agents": agents, "returned": returned, "failed": failed},
	}, nil
}

func firstFailure(outcomes []sandboxOutcome) string {
	for _, o := range outcomes {
		if o.State == "failed" {
			return o.Reason
		}
	}
	return "none started"
}
