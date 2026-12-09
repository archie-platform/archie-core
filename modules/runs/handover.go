package runs

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/deliveries"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// maxCallDepth bounds how deep calls nest. A workflow that calls itself is
// stopped at runtime when it hits this limit.
const maxCallDepth = 5

// maxCallWait is how long a waiting call waits for its child before the
// step fails.
const maxCallWait = 7 * 24 * time.Hour

// callSettings start another workflow as a child run.
type callSettings struct {
	ID       string         `json:"id,omitzero"`
	Workflow string         `json:"workflow" jsonschema:"the workflow to start as a child run"`
	Inputs   map[string]any `json:"inputs,omitzero" jsonschema:"inputs passed to the child workflow"`
	Wait     bool           `json:"wait,omitzero" jsonschema:"wait for the child run to finish before continuing"`
}

func (s callSettings) valid() error {
	if strings.TrimSpace(s.Workflow) == "" {
		return errors.New("workflow is required")
	}
	return nil
}

// runCall starts the child, and with wait true suspends the run until the
// child ends. The child is keyed by this run and step, so a replay or a
// restart finds the child it already started. The child's ending signals this
// run, which holds no worker while it waits.
func runCall(_ Deps, rc *Context, _ *progress, name string, s callSettings) (StepResult, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, err
	}
	if rc.Dry() {
		_, err := rc.Step("call-skipped", func(context.Context, string) (string, error) {
			return s.Workflow, nil
		})
		return StepResult{Summary: "would start " + s.Workflow}, err
	}
	if rc.run.CallDepth+1 > maxCallDepth {
		return StepResult{}, fmt.Errorf("call depth %d would pass the limit of %d", rc.run.CallDepth+1, maxCallDepth)
	}
	inputs := s.Inputs
	if inputs == nil {
		inputs = map[string]any{}
	}
	signal := callSignal(name)
	child, err := rc.Step("call-start:"+name, func(ctx context.Context, _ string) (uuid.UUID, error) {
		return rc.startRun(ctx, "call:"+rc.run.ID.String()+":"+name, s.Workflow, inputs, signal, rc.run.CallDepth+1)
	})
	if err != nil {
		return StepResult{}, fmt.Errorf("start %q: %w", s.Workflow, err)
	}
	if !s.Wait {
		return StepResult{
			Summary: fmt.Sprintf("started %q (run %s); no wait", s.Workflow, child),
			Result:  map[string]any{"run_id": child.String()},
		}, nil
	}
	payload, err := rc.Wait(signal, maxCallWait)
	if err != nil {
		return StepResult{}, err
	}
	res, err := calleeResult(s.Workflow, child, payload)
	if err != nil {
		return StepResult{}, err
	}
	return StepResult{
		Summary: res.Summary,
		Result:  map[string]any{"run_id": child.String(), "summary": res.Summary, "outputs": res.Result},
	}, nil
}

// callSignal is the key a call's child signals when it ends.
func callSignal(name string) string { return "call:" + name }

type calleeEnding struct {
	State   string         `json:"state"`
	Detail  string         `json:"detail"`
	Error   string         `json:"error"`
	Outputs jsontext.Value `json:"outputs"`
}

func calleeResult(workflow string, child uuid.UUID, payload jsontext.Value) (StepResult, error) {
	var end calleeEnding
	if err := json.Unmarshal(payload, &end); err != nil {
		return StepResult{}, fmt.Errorf("decode the ending of %q: %w", workflow, err)
	}
	if end.State != store.StateSucceeded {
		return StepResult{}, fmt.Errorf("callee %q (run %s) ended %s: %s", workflow, child, end.State, firstText(end.Error, end.Detail))
	}
	var fields map[string]any
	_ = json.Unmarshal(end.Outputs, &fields)
	return StepResult{Summary: fmt.Sprintf("%q (run %s) finished", workflow, child), Result: fields}, nil
}

// startRun queues a run of another workflow for this run, idempotent on key.
func (rc *Context) startRun(ctx context.Context, key, workflow string, input map[string]any, signal string, depth int) (uuid.UUID, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return uuid.Nil, fmt.Errorf("encode input: %w", err)
	}
	id, err := rc.callTarget(ctx, workflow)
	if err != nil {
		return uuid.Nil, err
	}
	n, err := rc.resolve(ctx, StartRequest{OrgID: rc.run.OrgID, WorkflowID: id, Input: raw})
	if err != nil {
		return uuid.Nil, err
	}
	n.StartKey, n.ParentSignal, n.CallDepth = key, signal, depth
	return rc.work.StartFor(ctx, rc.token, rc.run.ID, n)
}

func (rc *Context) callTarget(ctx context.Context, name string) (uuid.UUID, error) {
	w, err := rc.work.Workflow(ctx, rc.run.OrgID, rc.run.WorkflowID, rc.run.Version)
	if err != nil {
		return uuid.Nil, fmt.Errorf("read version %d of the calling workflow: %w", rc.run.Version, err)
	}
	id, ok := w.Calls[name]
	if !ok {
		return uuid.Nil, fmt.Errorf("version %d resolved no workflow named %q when it was published", rc.run.Version, name)
	}
	return id, nil
}

// handoffSettings end the run and start another workflow with the given or current input.
type handoffSettings struct {
	ID       string         `json:"id,omitzero"`
	Workflow string         `json:"workflow" jsonschema:"the workflow the task is requeued under"`
	Inputs   map[string]any `json:"inputs,omitzero" jsonschema:"optional inputs for the next workflow; defaults to current inputs"`
	Detail   string         `json:"detail,omitzero" jsonschema:"why the task was handed off"`
}

func (s handoffSettings) valid() error {
	if strings.TrimSpace(s.Workflow) == "" {
		return errors.New("workflow is required")
	}
	return nil
}

// runHandoff completes the run and starts a run of the target workflow. A dry
// run records the handoff without starting anything.
func runHandoff(_ Deps, rc *Context, p *progress, name string, s handoffSettings) (StepResult, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, err
	}
	target := strings.TrimSpace(s.Workflow)
	detail := s.Detail
	if detail == "" {
		detail = "handed off to " + target
	}
	inputs := s.Inputs
	if inputs == nil {
		inputs = p.inputs
	}
	if rc.Dry() {
		if _, err := rc.Step("handoff-skipped", func(context.Context, string) (string, error) { return target, nil }); err != nil {
			return StepResult{}, err
		}
	} else if _, err := rc.Step("handoff:"+name, func(ctx context.Context, _ string) (uuid.UUID, error) {
		return rc.startRun(ctx, "handoff:"+rc.run.ID.String()+":"+name, target, inputs, "", rc.run.CallDepth)
	}); err != nil {
		return StepResult{}, fmt.Errorf("hand off to %q: %w", target, err)
	}
	rc.End(store.StateSucceeded, detail)
	return StepResult{Summary: detail}, nil
}

// approveSettings put a plan to an operator and end the run until they decide.
type approveSettings struct {
	ID       string `json:"id,omitzero"`
	Plan     string `json:"plan,omitzero" jsonschema:"what the operator decides on; the next workflow reads it as task.plan"`
	Document any    `json:"document,omitzero" jsonschema:"structured plan fields (title, problem, solution, files, acceptance, non_goals, diff_estimate, risks)"`
	Then     string `json:"then" jsonschema:"the workflow the task runs once approved"`
}

func (s approveSettings) valid() error {
	if (strings.TrimSpace(s.Plan) == "" && s.Document == nil) || strings.TrimSpace(s.Then) == "" {
		return errors.New("plan or document, and then, are required")
	}
	return nil
}

type handover struct {
	Plan     string        `json:"plan"`
	Document *planDocument `json:"document,omitzero"`
	Then     string        `json:"then"`
}

// runApprove delivers the plan and ends the run waiting for approval. A dry
// run records the plan without delivering it.
func runApprove(d Deps, rc *Context, _ *progress, name string, s approveSettings) (StepResult, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, err
	}
	doc, err := readPlanDocument(s.Document)
	if err != nil {
		return StepResult{}, err
	}
	plan := s.Plan
	if doc != nil {
		plan = doc.markdown()
	}
	if strings.TrimSpace(plan) == "" {
		return StepResult{}, errors.New("the plan is empty")
	}
	_, err = rc.Step("approve:"+name, func(ctx context.Context, key string) (handover, error) {
		out := handover{Plan: plan, Document: doc, Then: strings.TrimSpace(s.Then)}
		if rc.Dry() {
			return out, nil
		}
		return out, d.Notifier.Notify(ctx, deliveries.Notification{
			RunID: rc.RunID(), Key: key, Title: "Plan awaiting approval", Body: plan,
		})
	})
	if err != nil {
		return StepResult{}, err
	}
	const detail = "plan delivered, awaiting go/no-go"
	rc.End(store.StateWaitingApproval, detail)
	return StepResult{Summary: detail}, nil
}
