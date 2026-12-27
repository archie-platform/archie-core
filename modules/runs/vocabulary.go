package runs

import (
	"context"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/samcharles93/ai-sdk/codemode"

	"github.com/archie-platform/archie-core/modules/deliveries"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// Primitive names exposed to workflow scripts on globalThis.tools.
const (
	primAgent           = "agent"
	primSandbox         = "sandbox"
	primAction          = "action"
	primApprovalWait    = "approval_wait"
	primDecide          = "decide"
	primSleep           = "sleep"
	primNotify          = "notify"
	primSendMessage     = "send_message"
	primCallWorkflow    = "call_workflow"
	primHandoff         = "handoff"
	primApprovePlan     = "approve_plan"
	primProposalActions = "proposal_actions"
	primFinish          = "finish"
	primSetOutput       = "set_output"
	primRepoPrepare     = "repo_prepare"
	primRepoGate        = "repo_gate"
	primRepoCommit      = "repo_commit"
	primRepoOpenPR      = "repo_open_pr"
)

// WorkflowPrimitive describes one tools.* primitive available to workflow scripts.
type WorkflowPrimitive struct {
	Name         string             `json:"name"`
	Title        string             `json:"title"`
	Description  string             `json:"description"`
	InputSchema  *jsonschema.Schema `json:"input_schema"`
	OutputSchema *jsonschema.Schema `json:"output_schema,omitzero"`
}

func definePrimitive[In, Out any](name, title, desc string) WorkflowPrimitive {
	inSchema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(fmt.Sprintf("primitive %s input schema: %v", name, err))
	}
	outSchema, err := jsonschema.For[Out](nil)
	if err != nil {
		panic(fmt.Sprintf("primitive %s output schema: %v", name, err))
	}
	return WorkflowPrimitive{
		Name: name, Title: title, Description: desc,
		InputSchema: inSchema, OutputSchema: outSchema,
	}
}

type stepSummaryResult struct {
	Summary string         `json:"summary"`
	Result  map[string]any `json:"result,omitzero"`
}

type approvalWaitOutput struct {
	Summary  string            `json:"summary"`
	Approved *bool             `json:"approved,omitzero"`
	Outcomes []approvalOutcome `json:"outcomes,omitzero"`
}

type decideOutput struct {
	Route         string             `json:"route"`
	Confidence    float64            `json:"confidence,omitzero"`
	Probabilities map[string]float64 `json:"probabilities,omitzero"`
}

type callWorkflowOutput struct {
	RunID   string         `json:"run_id"`
	Summary string         `json:"summary,omitzero"`
	Outputs map[string]any `json:"outputs,omitzero"`
}

type summaryOutput struct {
	Summary string `json:"summary"`
}

type emptyOutput struct{}

type outputSetSettings struct {
	Name  string `json:"name" jsonschema:"declared workflow output name"`
	Value any    `json:"value" jsonschema:"value matching the declared output type"`
}

type outputSetResult struct {
	Recorded bool `json:"recorded"`
}

var workflowPrimitives = []WorkflowPrimitive{
	definePrimitive[agentSettings, stepSummaryResult](primAgent, "Run an agent", "Runs an agent in-process with codemode connector tools."),
	definePrimitive[sandboxAgentSettings, stepSummaryResult](primSandbox, "Run sandboxed agents", "Runs one sandboxed agent per angle with judged tool access."),
	definePrimitive[actionSettings, stepSummaryResult](primAction, "Run a connector action", "Submits a connector action to judgement and executes it if allowed unattended."),
	definePrimitive[approvalSettings, approvalWaitOutput](primApprovalWait, "Wait for approval", "Asks a person to approve held actions or an explicit sequence of actions."),
	definePrimitive[decideSettings, decideOutput](primDecide, "Decide route", "Asks the organisation's decision model to pick one declared route."),
	definePrimitive[sleepSettings, emptyOutput](primSleep, "Wait", "Durably suspends the workflow for 1s to 24h."),
	definePrimitive[notifySettings, summaryOutput](primNotify, "Report findings", "Records incident history if enabled and sends a run notification."),
	definePrimitive[messageSettings, summaryOutput](primSendMessage, "Send message", "Sends a text message to a chat on a declared channel."),
	definePrimitive[callSettings, callWorkflowOutput](primCallWorkflow, "Call workflow", "Starts another workflow as a child run and optionally waits for its outputs."),
	definePrimitive[handoffSettings, summaryOutput](primHandoff, "Hand off", "Ends the run and starts another workflow."),
	definePrimitive[approveSettings, summaryOutput](primApprovePlan, "Approve plan", "Delivers a plan for approval and suspends until decided."),
	definePrimitive[proposalActions, summaryOutput](primProposalActions, "Run proposal actions", "Executes the actions of an approved proposal in order."),
	definePrimitive[finishSettings, summaryOutput](primFinish, "Finish", "Ends the run with an explicit status and detail."),
	definePrimitive[outputSetSettings, outputSetResult](primSetOutput, "Set output", "Writes a declared workflow output value."),
	definePrimitive[repoPrepareSettings, repoPrepareOutput](primRepoPrepare, "Prepare repository", "Prepares a repository workspace and optional declared tooling for the run."),
	definePrimitive[repoGateSettings, repoGateOutput](primRepoGate, "Run repository gate", "Runs the repository's quality gate commands against the run workspace."),
	definePrimitive[repoCommitSettings, repoCommitOutput](primRepoCommit, "Commit changes", "Commits workspace changes outside the model and optionally pushes the branch."),
	definePrimitive[repoOpenPRSettings, repoOpenPROutput](primRepoOpenPR, "Open pull request", "Opens or updates a pull request for the run's pushed branch."),
}

// Primitives returns the closed workflow primitive vocabulary in declaration order.
func Primitives() []WorkflowPrimitive {
	out := make([]WorkflowPrimitive, len(workflowPrimitives))
	copy(out, workflowPrimitives)
	return out
}

// PrimitiveDeclarations returns TypeScript declarations for all workflow primitives.
func PrimitiveDeclarations() string {
	specs := make([]codemode.ToolSpec, 0, len(workflowPrimitives))
	for _, p := range workflowPrimitives {
		inRaw, _ := json.Marshal(p.InputSchema)
		outRaw, _ := json.Marshal(p.OutputSchema)
		specs = append(specs, codemode.ToolSpec{
			Name:         p.Name,
			Description:  p.Description,
			InputSchema:  stdjson.RawMessage(inRaw),
			OutputSchema: stdjson.RawMessage(outRaw),
		})
	}
	decls, _ := codemode.RenderDeclarations(specs, 0)
	return decls
}

type agentSettings struct {
	ID         string         `json:"id,omitzero"`
	Mission    string         `json:"mission" jsonschema:"the task the agent should perform"`
	Input      any            `json:"input,omitzero" jsonschema:"optional input payload handed to the agent; defaults to run inputs"`
	Memory     bool           `json:"memory,omitzero" jsonschema:"retrieve previous incidents for the target and store new findings"`
	ReadOnly   bool           `json:"read_only,omitzero" jsonschema:"restrict the agent to read-only tools"`
	ExtraRules string         `json:"extra_rules,omitzero" jsonschema:"appended to the agent's system prompt"`
	Model      string         `json:"model,omitzero" jsonschema:"organisation model alias; omit to use the default"`
	Result     map[string]any `json:"result,omitzero" jsonschema:"JSON Schema for the structured object the agent must return"`
}

func (s agentSettings) valid() error {
	if strings.TrimSpace(s.Mission) == "" {
		return errors.New("an agent needs a mission")
	}
	if err := governance.ValidateAgentModelAlias(s.Model); err != nil {
		return err
	}
	if s.Result != nil {
		if _, _, err := s.resultSchema(); err != nil {
			return fmt.Errorf("result: %w", err)
		}
	}
	return nil
}

type actionSettings struct {
	ID        string         `json:"id,omitzero"`
	Connector string         `json:"connector" jsonschema:"the connector name"`
	Name      string         `json:"name" jsonschema:"the action name"`
	Input     map[string]any `json:"input,omitzero" jsonschema:"the action input object"`
}

func (s actionSettings) valid() error {
	if s.Connector == "" || s.Name == "" {
		return errors.New("an action needs a connector and a name")
	}
	return nil
}

type approvalSettings struct {
	ID      string           `json:"id,omitzero"`
	Actions []actionSettings `json:"actions,omitzero" jsonschema:"explicit sequence of actions to judge and approve together; omit to settle actions held so far"`
}

func (s approvalSettings) valid() error {
	for i, a := range s.Actions {
		if err := a.valid(); err != nil {
			return fmt.Errorf("actions[%d]: %w", i, err)
		}
	}
	return nil
}

type notifySettings struct {
	ID    string `json:"id,omitzero"`
	Title string `json:"title,omitzero" jsonschema:"notification title override"`
}

const maxSleep = 24 * time.Hour

type sleepSettings struct {
	ID  string `json:"id,omitzero"`
	For string `json:"for" jsonschema:"a duration between 1s and 24h, such as 30s"`
}

func (s sleepSettings) valid() error {
	if d, err := time.ParseDuration(s.For); err != nil || d <= 0 || d > maxSleep {
		return errors.New("for is a duration between 1s and 24h, such as 30s")
	}
	return nil
}

func (s sleepSettings) duration() time.Duration {
	d, _ := time.ParseDuration(s.For)
	return d
}

func actionInput(s actionSettings) (jsontext.Value, error) {
	input := s.Input
	if input == nil {
		input = map[string]any{}
	}
	in, err := json.Marshal(input, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encode input: %w", err)
	}
	return in, nil
}

func ranStep(level string, out approvalOutcome) StepResult {
	return StepResult{
		Summary: firstText(out.Error, out.Result, out.State),
		Result:  map[string]any{"level": level, "state": out.State, "result": out.Result, "error": out.Error, "unknown": out.Unknown},
	}
}

func runAction(d Deps, rc *Context, p *progress, name string, s actionSettings) (StepResult, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, err
	}
	in, err := actionInput(s)
	if err != nil {
		return StepResult{}, fmt.Errorf("step %q: %w", name, err)
	}
	decision, err := rc.Step("judge:"+name, func(ctx context.Context, key string) (judgement.Decision, error) {
		return d.Judge.Assess(ctx, rc.request(key, s.Connector, s.Name, in))
	})
	if err != nil {
		return StepResult{}, err
	}
	level := decision.Level.String()
	if !decision.Level.Runs() || !rc.mayExecute(decision) {
		if !decision.Level.Runs() && decision.Level != judgement.Never {
			p.needsSettle = true
		}
		return StepResult{Summary: level, Result: map[string]any{"level": level}}, nil
	}
	out := approvalOutcome{
		Action: decision.Action.Connector + " " + decision.Action.Name,
		Target: decision.Action.Target.Kind + ":" + decision.Action.Target.ID,
		State:  "ran", digest: decision.Action.Digest,
	}
	out.Result, out.Error, out.Unknown, err = runJudged(rc, d.Judge, decision, nil)
	if err != nil {
		return StepResult{}, err
	}
	p.outcomes = append(p.outcomes, out)
	p.stopped = p.stopped || out.Unknown
	return ranStep(level, out), nil
}

func runApprovalWait(d Deps, rc *Context, p *progress, name string, s approvalSettings) (StepResult, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, err
	}
	if len(s.Actions) > 0 {
		return d.approveAndRunSequence(rc, p, name, s.Actions)
	}
	out, err := d.settle(rc, p)
	if err != nil {
		return StepResult{}, err
	}
	p.needsSettle = false
	return StepResult{
		Summary: outcomeLines(out),
		Result:  map[string]any{"outcomes": out},
	}, nil
}

func (d Deps) settle(rc *Context, p *progress) ([]approvalOutcome, error) {
	var (
		out []approvalOutcome
		err error
	)
	if rc.Dry() {
		out, err = settleDry(rc, d.Judge, d.Settings, p.settled)
	} else {
		out, err = settleProposals(rc, d.Judge, d.Approver, d.Settings, p.settled)
	}
	if err != nil {
		return nil, err
	}
	for _, o := range out {
		p.settled[o.digest] = true
	}
	p.outcomes = append(p.outcomes, out...)
	return out, nil
}

func runNotify(d Deps, rc *Context, p *progress, _ string, s notifySettings) (StepResult, error) {
	if p.memory && !p.remembered && !p.stopped && !rc.Dry() {
		review, err := remember(rc, d.Memory, d.Judge, p.outcomes, p.pin.threshold)
		if err != nil {
			return StepResult{}, err
		}
		p.review, p.remembered = review, true
	}
	n := func(key string) deliveries.Notification {
		return findings(rc.RunID(), key, p.agent, s.Title, p.outcomes, p.review)
	}
	if rc.Dry() {
		sent, err := rc.Step("notify", func(_ context.Context, key string) (deliveries.Notification, error) {
			return n(key), nil
		})
		return StepResult{Summary: sent.Title}, err
	}
	_, err := rc.Step("notify", func(ctx context.Context, key string) (bool, error) {
		return true, d.Notifier.Notify(ctx, n(key))
	})
	return StepResult{Summary: n("").Title}, err
}

func runSleep(_ Deps, rc *Context, _ *progress, _ string, s sleepSettings) (StepResult, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, err
	}
	if rc.Dry() {
		_, err := rc.Step("sleep-skipped", func(context.Context, string) (string, error) {
			return s.For, nil
		})
		return StepResult{}, err
	}
	return StepResult{}, rc.Sleep(s.duration())
}

var finishStatuses = map[string]string{
	"completed":        store.StateSucceeded,
	"parked":           store.StateParked,
	"waiting_approval": store.StateWaitingApproval,
	"declined":         store.StateDeclined,
}

type finishSettings struct {
	ID     string `json:"id,omitzero"`
	Status string `json:"status,omitzero" jsonschema:"how the run ends: completed (the default), parked, waiting_approval or declined"`
	Detail string `json:"detail,omitzero" jsonschema:"what the operator reads about the outcome"`
}

func (s finishSettings) valid() error {
	if s.Status != "" {
		if _, ok := finishStatuses[s.Status]; !ok {
			return fmt.Errorf("status is completed, parked, waiting_approval or declined, not %q", s.Status)
		}
	}
	return nil
}

func (s finishSettings) state() string {
	if s.Status == "" {
		return store.StateSucceeded
	}
	return finishStatuses[s.Status]
}

func runFinish(_ Deps, rc *Context, _ *progress, _ string, s finishSettings) (StepResult, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, err
	}
	rc.End(s.state(), s.Detail)
	return StepResult{Summary: s.Detail}, nil
}
