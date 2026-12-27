package runs

import (
	"context"
	"fmt"
	"strconv"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/approvals"
	"github.com/archie-platform/archie-core/modules/judgement"
)

// stateUnrun is what an action an approval covered settles as when an earlier
// action of the same approval stopped it.
const stateUnrun = "not run"

type sequence struct {
	requestID uuid.UUID
	steps     []coveredStep
	stopped   string
	counted   bool
}

type coveredStep struct {
	name     string
	decision judgement.Decision
	approval judgement.Approval
}

func outcomeOf(d judgement.Decision, state, by, why string) approvalOutcome {
	return approvalOutcome{
		Action: d.Action.Connector + " " + d.Action.Name,
		Target: d.Action.Target.Kind + ":" + d.Action.Target.ID,
		State:  state, By: by, Error: why, digest: d.Action.Digest,
	}
}

// approveAndRunSequence judges every action in actions, asks one person to
// approve them all in order, and executes each approved action after judging it
// again. Any denial, expiry, drift, or failure stops the rest.
func (d Deps) approveAndRunSequence(rc *Context, p *progress, name string, actions []actionSettings) (StepResult, error) {
	if rc.Dry() {
		return d.drySequence(rc, p, name, actions)
	}
	seq, ds, err := d.judgeSequence(rc, name, actions)
	if err != nil {
		return StepResult{}, err
	}
	request, answer, err := askThroughPath(rc, d.Approver, d.Settings, name, ds)
	if err != nil {
		return StepResult{}, err
	}
	seq.requestID = request.ID
	if request.State != approvals.StateApproved {
		return d.unapprovedSequence(p, seq, request.State, answer.By), nil
	}
	approval := request.Approval(answer)
	for i := range seq.steps {
		p.settled[seq.steps[i].decision.Action.Digest] = true
		seq.steps[i].approval = approval
	}
	return d.executeSequence(rc, p, seq)
}

func (d Deps) drySequence(rc *Context, p *progress, name string, actions []actionSettings) (StepResult, error) {
	for i, s := range actions {
		if _, err := runAction(d, rc, p, fmt.Sprintf("%s:%d", name, i), s); err != nil {
			return StepResult{}, err
		}
	}
	out, err := d.settle(rc, p)
	if err != nil {
		return StepResult{}, err
	}
	return StepResult{
		Summary: outcomeLines(out),
		Result:  map[string]any{"approved": false, "outcomes": out},
	}, nil
}

func (d Deps) judgeSequence(rc *Context, name string, actions []actionSettings) (*sequence, []judgement.Decision, error) {
	seq := &sequence{steps: make([]coveredStep, 0, len(actions))}
	ds := make([]judgement.Decision, 0, len(actions))
	for i, s := range actions {
		in, err := actionInput(s)
		if err != nil {
			return nil, nil, fmt.Errorf("%s %s: %w", s.Connector, s.Name, err)
		}
		stepKey := name + ":" + strconv.Itoa(i)
		decision, err := rc.Step("cover:"+stepKey, func(ctx context.Context, key string) (judgement.Decision, error) {
			return d.Judge.Assess(ctx, rc.request(key, s.Connector, s.Name, in))
		})
		if err != nil {
			return nil, nil, err
		}
		if decision.Level == judgement.Never {
			return nil, nil, fmt.Errorf("%s %s is refused: %s", s.Connector, s.Name, decision.Reason)
		}
		seq.steps = append(seq.steps, coveredStep{name: stepKey, decision: decision})
		ds = append(ds, decision)
	}
	return seq, ds, nil
}

func (d Deps) unapprovedSequence(p *progress, seq *sequence, state, by string) StepResult {
	seq.stopped = "the request was " + state
	if state == approvals.StateExpired {
		seq.stopped = "the request expired"
	}
	out := make([]approvalOutcome, 0, len(seq.steps))
	for _, cs := range seq.steps {
		p.settled[cs.decision.Action.Digest] = true
		out = append(out, outcomeOf(cs.decision, stateUnrun, by, seq.stopped))
	}
	p.outcomes = append(p.outcomes, out...)
	return StepResult{
		Summary: outcomeLines(out),
		Result:  map[string]any{"approved": false, "outcomes": out},
	}
}

func (d Deps) executeSequence(rc *Context, p *progress, seq *sequence) (StepResult, error) {
	seqOut := make([]approvalOutcome, 0, len(seq.steps))
	for i := range seq.steps {
		out, err := d.runCoveredStep(rc, p, seq, i)
		if err != nil {
			return StepResult{}, err
		}
		seqOut = append(seqOut, out)
		p.outcomes = append(p.outcomes, out)
		p.stopped = p.stopped || out.Unknown
		if seq.stopped == "" && (out.State != EffectRan || out.Error != "" || out.Unknown) {
			seq.stopped = firstText(out.Error, "an earlier action of the sequence did not run")
		}
	}
	return StepResult{
		Summary: outcomeLines(seqOut),
		Result:  map[string]any{"approved": true, "outcomes": seqOut},
	}, nil
}

func (d Deps) runCoveredStep(rc *Context, _ *progress, seq *sequence, i int) (approvalOutcome, error) {
	cs := seq.steps[i]
	if seq.stopped != "" {
		return outcomeOf(cs.decision, stateUnrun, "", seq.stopped), nil
	}
	key := cs.decision.Key
	fresh, err := rc.Step("judge-again:"+key, func(ctx context.Context, k string) (judgement.Decision, error) {
		return d.Judge.Assess(ctx, rc.request(k, cs.decision.Action.Connector, cs.decision.Action.Name, cs.decision.Action.Input))
	})
	if err != nil {
		return approvalOutcome{}, err
	}
	out := outcomeOf(cs.decision, approvals.StateApproved, cs.approval.By, "")
	switch next, why := afterApproval(cs.decision, fresh); next {
	case runApproval:
		if _, err := rc.Step("count:"+key, func(ctx context.Context, _ string) (bool, error) {
			return true, d.Approver.Accept(ctx, seq.requestID)
		}); err != nil {
			return approvalOutcome{}, err
		}
		seq.counted = true
		out.State = EffectRan
		out.Result, out.Error, out.Unknown, err = runJudged(rc, d.Judge, cs.decision, &cs.approval)
		if err != nil {
			return approvalOutcome{}, err
		}
	case runFresh:
		out.State = EffectRan
		out.Result, out.Error, out.Unknown, err = runJudged(rc, d.Judge, fresh, nil)
		if err != nil {
			return approvalOutcome{}, err
		}
	default:
		out.State, out.Error = approvals.StateDiscarded, why
		if seq.counted {
			out.State = stateUnrun
		} else if _, err := rc.Step("discard:"+key, func(ctx context.Context, _ string) (bool, error) {
			return true, d.Approver.Discard(ctx, seq.requestID, why)
		}); err != nil {
			return approvalOutcome{}, err
		}
	}
	return out, nil
}
