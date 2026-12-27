package runs

import (
	"context"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/samcharles93/ai-sdk/codemode"

	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

var workflowSandboxConfig = codemode.Config{
	Timeout:        24 * time.Hour,
	MaxCalls:       1000,
	MaxConcurrency: 1,
	MemoryBytes:    32 << 20,
	Executions:     1,
}

var stageIDPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

type wfRuntime struct {
	deps      Deps
	rc        *Context
	p         *progress
	doc       Document
	cancel    context.CancelFunc
	mu        sync.Mutex
	stopErr   error
	lastStage string
}

func (rt *wfRuntime) stop(err error) error {
	rt.mu.Lock()
	if rt.stopErr == nil {
		rt.stopErr = err
	}
	rt.mu.Unlock()
	rt.cancel()
	return err
}

func (rt *wfRuntime) stopped() error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.stopErr
}

// Compile returns the executable workflow for doc. The script runs inside a
// QuickJS-WASI sandbox with MaxConcurrency=1 so every primitive call is
// serialized and deterministically replayed against the run's journal.
func (d Deps) Compile(doc Document) Workflow {
	aliases := doc.Uses.modelAliases()
	withMemory := doc.Uses.Memory
	return func(rc *Context, input jsontext.Value) (jsontext.Value, error) {
		p := &progress{
			input: input, inputs: decodeInputs(input), instructions: doc.Instructions,
			results: map[string]StepResult{}, outcomes: []approvalOutcome{},
			settled: map[string]bool{}, iface: doc.Interface, outputs: map[string]any{},
		}
		if len(aliases) > 0 {
			if err := d.pin(rc, p, aliases, withMemory); err != nil {
				return nil, err
			}
		}
		execCtx, execCancel := context.WithCancel(rc.Context())
		defer execCancel()
		rt := &wfRuntime{deps: d, rc: rc, p: p, doc: doc, cancel: execCancel}
		res, err := codemode.New(rt.toolSpecs(), workflowSandboxConfig).Execute(
			execCtx, wrappedWorkflowScript(doc.CompiledJS, input), codemode.ExecOptions{},
		)
		return d.finishScriptRun(rt, res, err)
	}
}

func wrappedWorkflowScript(compiledJS string, input jsontext.Value) string {
	inputsJSON := strings.TrimSpace(string(input))
	if inputsJSON == "" || inputsJSON == "null" {
		inputsJSON = "{}"
	}
	return "let __wf_fn;\nglobalThis.workflow = (_spec, fn) => { __wf_fn = fn; };\n" +
		compiledJS + "\nreturn await __wf_fn(" + inputsJSON + ");\n"
}

func (d Deps) finishScriptRun(rt *wfRuntime, res codemode.Result, err error) (jsontext.Value, error) {
	rc, p := rt.rc, rt.p
	if stopErr := rt.stopped(); stopErr != nil {
		return nil, stopErr
	}
	if rc.ending == nil {
		if parked, ferr := rt.handleScriptOutcome(res, err); ferr != nil {
			return nil, ferr
		} else if parked {
			return p.encode()
		}
	}
	if p.needsSettle && !p.stopped && (rc.ending == nil || rc.ending.State == store.StateSucceeded) {
		if _, err := d.settle(rc, p); err != nil {
			return nil, err
		}
	}
	if rc.ending == nil {
		rc.End(store.StateSucceeded, p.last)
	}
	if err := p.finishOutputs(rc); err != nil {
		return nil, err
	}
	return p.result()
}

func (rt *wfRuntime) handleScriptOutcome(res codemode.Result, err error) (bool, error) {
	rc, p := rt.rc, rt.p
	if err != nil {
		if !stepFailed(err) {
			return false, err
		}
		rc.End(store.StateParked, rt.parkDetail(err.Error()))
		return true, nil
	}
	if !res.OK {
		msg := "workflow script failed"
		if res.Error != nil && res.Error.Message != "" {
			msg = res.Error.Message
		}
		rc.End(store.StateParked, rt.parkDetail(msg))
		return true, nil
	}
	if err := rt.collectReturnedOutputs(res.Value); err != nil {
		rc.End(store.StateParked, err.Error())
		return true, nil
	}
	if s, ok := res.Value.(string); ok && s != "" && p.last == "" {
		p.last = s
	}
	return false, nil
}

func (rt *wfRuntime) parkDetail(msg string) string {
	if rt.lastStage != "" {
		return "step " + rt.lastStage + ": " + msg
	}
	return msg
}

func (rt *wfRuntime) collectReturnedOutputs(val any) error {
	if len(rt.doc.Outputs) == 0 {
		return nil
	}
	fields, ok := val.(map[string]any)
	if !ok {
		return nil
	}
	for _, name := range sortedKeys(rt.doc.Outputs) {
		v, present := fields[name]
		if !present || v == nil {
			continue
		}
		if _, already := rt.p.outputs[name]; already {
			continue
		}
		spec := rt.doc.Outputs[name]
		if got := valueType(v); !typeAccepts(spec.Type, got) {
			return fmt.Errorf("output %q is %s, want %s", name, got, spec.Type)
		}
		if err := rt.p.write(name, v); err != nil {
			return err
		}
	}
	return nil
}

func (rt *wfRuntime) toolSpecs() []codemode.ToolSpec {
	return []codemode.ToolSpec{
		rt.stageTool(primAgent, rt.execAgent),
		rt.stageTool(primSandbox, rt.execSandbox),
		rt.stageTool(primAction, rt.execAction),
		rt.stageTool(primApprovalWait, rt.execApprovalWait),
		rt.stageTool(primDecide, rt.execDecide),
		rt.stageTool(primSleep, rt.execSleep),
		rt.stageTool(primNotify, rt.execNotify),
		rt.stageTool(primSendMessage, rt.execSendMessage),
		rt.stageTool(primCallWorkflow, rt.execCallWorkflow),
		rt.stageTool(primHandoff, rt.execHandoff),
		rt.stageTool(primApprovePlan, rt.execApprovePlan),
		rt.stageTool(primProposalActions, rt.execProposalActions),
		rt.stageTool(primFinish, rt.execFinish),
		rt.stageTool(primRepoPrepare, rt.execRepoPrepare),
		rt.stageTool(primRepoGate, rt.execRepoGate),
		rt.stageTool(primRepoCommit, rt.execRepoCommit),
		rt.stageTool(primRepoOpenPR, rt.execRepoOpenPR),
		{Name: primSetOutput, Execute: rt.execSetOutput},
	}
}

func stepFailed(err error) bool {
	return err != nil &&
		!errors.Is(err, errSuspended) &&
		!errors.Is(err, store.ErrLeaseLost) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, ErrCancelled) &&
		!errors.Is(err, ErrNondeterministic)
}

func (rt *wfRuntime) stageTool(toolName string, fn func(name string, args stdjson.RawMessage) (StepResult, any, error)) codemode.ToolSpec {
	return codemode.ToolSpec{
		Name: toolName,
		Execute: func(ctx context.Context, args stdjson.RawMessage) (any, error) {
			name, err := stageName(ctx, toolName, args)
			if err != nil {
				return nil, err
			}
			if rt.p.stopped && toolName != primNotify {
				return map[string]any{}, nil
			}
			rt.lastStage = name
			stepCtx, span := startStepSpan(ctx, rt.rc.run, name, toolName)
			if err := rt.rc.EnterStage(stepCtx, name, toolName); err != nil {
				endSpan(span, "failed", err)
				if !stepFailed(err) {
					return nil, rt.stop(err)
				}
				return nil, err
			}
			res, out, err := fn(name, args)
			if err != nil {
				outcome := "failed"
				if errors.Is(err, errSuspended) {
					outcome = "suspended"
				}
				endSpan(span, outcome, err)
				if !stepFailed(err) {
					return nil, rt.stop(err)
				}
				return nil, err
			}
			if derr := rt.rc.Done(stepCtx, name, res); derr != nil {
				endSpan(span, "failed", derr)
				if !stepFailed(derr) {
					return nil, rt.stop(derr)
				}
				return nil, derr
			}
			endSpan(span, "ok", nil)
			rt.p.last = res.Summary
			if rt.rc.ending != nil {
				rt.cancel()
			}
			return out, nil
		},
	}
}

func stageName(ctx context.Context, toolName string, raw stdjson.RawMessage) (string, error) {
	var head struct {
		ID string `json:"id"`
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" && trimmed != "null" {
		_ = json.Unmarshal(raw, &head)
	}
	if head.ID != "" {
		if !stageIDPattern.MatchString(head.ID) {
			return "", fmt.Errorf("id %q must be lowercase letters, digits or hyphens", head.ID)
		}
		return head.ID, nil
	}
	idx, ok := codemode.CallIndex(ctx)
	if !ok {
		return toolName, nil
	}
	return fmt.Sprintf("%s-%d", toolName, idx), nil
}

func decodeArgs[T any](raw stdjson.RawMessage) (T, error) {
	var zero T
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return zero, nil
	}
	var out T
	if err := json.Unmarshal(raw, &out, json.RejectUnknownMembers(true)); err != nil {
		return zero, err
	}
	return out, nil
}

func (rt *wfRuntime) execAgent(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[agentSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	if !rt.doc.Uses.allowsAgent(s.Model, s.ReadOnly) {
		if !s.ReadOnly && rt.doc.Uses.allowsAgent(s.Model, true) {
			return StepResult{}, nil, fmt.Errorf("workflow declares model %q only in uses.read_only_agents", modelAlias(s.Model))
		}
		return StepResult{}, nil, fmt.Errorf("workflow does not declare agent model %q in uses", modelAlias(s.Model))
	}
	if s.Memory && !rt.doc.Uses.Memory {
		return StepResult{}, nil, errors.New("workflow does not declare uses.memory")
	}
	res, err := runAgent(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, stepSummaryResult{Summary: res.Summary, Result: res.Result}, nil
}

func (rt *wfRuntime) execSandbox(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[sandboxAgentSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	if !rt.doc.Uses.allowsSandbox(s.Model) {
		return StepResult{}, nil, errors.New("workflow does not declare permission for this sandbox agent in uses")
	}
	res, err := runSandboxAgent(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, stepSummaryResult{Summary: res.Summary, Result: res.Result}, nil
}

func (rt *wfRuntime) execAction(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[actionSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	if !rt.doc.Uses.allowsAction(s.Connector, s.Name) {
		return StepResult{}, nil, fmt.Errorf("workflow does not declare action %q in uses.actions", s.Connector+":"+s.Name)
	}
	res, err := runAction(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, stepSummaryResult{Summary: res.Summary, Result: res.Result}, nil
}

func (rt *wfRuntime) execApprovalWait(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[approvalSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	for _, a := range s.Actions {
		if !rt.doc.Uses.allowsAction(a.Connector, a.Name) {
			return StepResult{}, nil, fmt.Errorf("workflow does not declare action %q in uses.actions", a.Connector+":"+a.Name)
		}
	}
	res, err := runApprovalWait(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	out := map[string]any{"summary": res.Summary}
	if approved, ok := res.Result["approved"]; ok {
		out["approved"] = approved
	}
	if outcomes, ok := res.Result["outcomes"]; ok {
		out["outcomes"] = outcomes
	}
	return res, out, nil
}

func (rt *wfRuntime) execDecide(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[decideSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	if !rt.doc.Uses.Decide {
		return StepResult{}, nil, errors.New("workflow does not declare uses.decide")
	}
	res, err := runDecideQuestion(rt.deps, rt.rc, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, res.Result, nil
}

func (rt *wfRuntime) execSleep(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[sleepSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	res, err := runSleep(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, struct{}{}, nil
}

func (rt *wfRuntime) execNotify(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[notifySettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	res, err := runNotify(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, summaryOutput{Summary: res.Summary}, nil
}

func (rt *wfRuntime) execSendMessage(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[messageSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	if !rt.doc.Uses.allowsChannel(s.Channel) {
		return StepResult{}, nil, fmt.Errorf("workflow does not declare channel %q in uses.channels", s.Channel)
	}
	res, err := runMessage(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, summaryOutput{Summary: res.Summary}, nil
}

func (rt *wfRuntime) execCallWorkflow(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[callSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	target := strings.TrimSpace(s.Workflow)
	if target != "" && !rt.doc.Uses.allowsWorkflow(target) {
		return StepResult{}, nil, fmt.Errorf("workflow does not declare workflow %q in uses.workflows", target)
	}
	res, err := runCall(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, res.Result, nil
}

func (rt *wfRuntime) execHandoff(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[handoffSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	target := strings.TrimSpace(s.Workflow)
	if target != "" && !rt.doc.Uses.allowsWorkflow(target) {
		return StepResult{}, nil, fmt.Errorf("workflow does not declare workflow %q in uses.workflows", target)
	}
	res, err := runHandoff(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, summaryOutput{Summary: res.Summary}, nil
}

func (rt *wfRuntime) execApprovePlan(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[approveSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	target := strings.TrimSpace(s.Then)
	if target != "" && !rt.doc.Uses.allowsWorkflow(target) {
		return StepResult{}, nil, fmt.Errorf("workflow does not declare workflow %q in uses.workflows", target)
	}
	res, err := runApprove(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, summaryOutput{Summary: res.Summary}, nil
}

func (rt *wfRuntime) execProposalActions(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[proposalActions](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	if !rt.doc.Uses.Proposals {
		return StepResult{}, nil, errors.New("workflow does not declare uses.proposals")
	}
	res, err := runProposalActions(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, summaryOutput{Summary: res.Summary}, nil
}

func (rt *wfRuntime) execFinish(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[finishSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	res, err := runFinish(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, summaryOutput{Summary: res.Summary}, nil
}

func (rt *wfRuntime) execRepoPrepare(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[repoPrepareSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	if !rt.doc.Uses.allowsRepo(repoOpPrepare) {
		return StepResult{}, nil, errors.New("workflow does not declare \"prepare\" in uses.repo")
	}
	res, out, err := runRepoPrepare(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, out, nil
}

func (rt *wfRuntime) execRepoGate(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[repoGateSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	if !rt.doc.Uses.allowsRepo(repoOpGate) {
		return StepResult{}, nil, errors.New("workflow does not declare \"gate\" in uses.repo")
	}
	res, out, err := runRepoGate(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, out, nil
}

func (rt *wfRuntime) execRepoCommit(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[repoCommitSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	if !rt.doc.Uses.allowsRepo(repoOpCommit) {
		return StepResult{}, nil, errors.New("workflow does not declare \"commit\" in uses.repo")
	}
	res, out, err := runRepoCommit(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, out, nil
}

func (rt *wfRuntime) execRepoOpenPR(name string, raw stdjson.RawMessage) (StepResult, any, error) {
	s, err := decodeArgs[repoOpenPRSettings](raw)
	if err != nil {
		return StepResult{}, nil, err
	}
	if !rt.doc.Uses.allowsRepo(repoOpOpenPR) {
		return StepResult{}, nil, errors.New("workflow does not declare \"open_pr\" in uses.repo")
	}
	res, out, err := runRepoOpenPR(rt.deps, rt.rc, rt.p, name, s)
	if err != nil {
		return StepResult{}, nil, err
	}
	return res, out, nil
}

func (rt *wfRuntime) execSetOutput(_ context.Context, raw stdjson.RawMessage) (any, error) {
	s, err := decodeArgs[outputSetSettings](raw)
	if err != nil {
		return nil, err
	}
	spec, ok := rt.doc.Outputs[s.Name]
	if !ok {
		return nil, fmt.Errorf("workflow declares no output %q", s.Name)
	}
	if s.Value == nil {
		return outputSetResult{Recorded: false}, nil
	}
	if got := valueType(s.Value); !typeAccepts(spec.Type, got) {
		return nil, fmt.Errorf("output %q is %s, want %s", s.Name, got, spec.Type)
	}
	if err := rt.p.write(s.Name, s.Value); err != nil {
		return nil, err
	}
	return outputSetResult{Recorded: true}, nil
}
