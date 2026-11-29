package integrity

import (
	"context"
	_ "embed"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

//go:embed eval_result.json
var recordedEval []byte

// Name is the guard's name in verdicts.
const Name = "integrity"

// Guard holds actions the lens flags. The judge model's answer is advisory
// until the recorded evaluation passes for the chosen model.
type Guard struct {
	// Model is the judge. With none, the lens decides alone.
	Model  guard.Classifier
	Assets guard.Assets
	Clock  guard.Clock

	auditor *Auditor
}

// New returns the integrity guard with its lens parsed.
func New(model guard.Classifier, assets guard.Assets, clock guard.Clock) (Guard, error) {
	rules, err := DefaultRules()
	if err != nil {
		return Guard{}, fmt.Errorf("lens: %w", err)
	}
	a, err := NewAuditor(rules)
	if err != nil {
		return Guard{}, fmt.Errorf("lens: %w", err)
	}
	return Guard{Model: model, Assets: assets, Clock: clock, auditor: a}, nil
}

func (Guard) Name() string { return Name }

// Advisory is false: the lens always decides. Only the judge's answer can be
// advisory, and that is handled inside Judge.
func (Guard) Advisory() bool { return false }

// Judge audits the action with the lens, then asks the judge model about it.
func (g Guard) Judge(ctx context.Context, a guard.Action) (guard.Verdict, error) {
	if g.auditor == nil {
		return guard.Verdict{}, errors.New("integrity guard built without New")
	}
	b := g.bundleFrom(a)
	rep := g.auditor.Audit(b)
	v := guard.Verdict{BlindSpots: append([]string(nil), rep.Coverage.NotAudited...)}

	st := guard.StandingOf(recordedEval, g.Model, g.Clock.Now(), guard.DefaultMaxEvalAge)
	binding := st.Trusted
	answer, err := g.ask(ctx, b, rep, binding)
	switch {
	case errors.Is(err, guard.ErrNoJudge):
		v.BlindSpots = append(v.BlindSpots, "no judge model answered, so the lens decided alone")
	case err != nil:
		return guard.Verdict{}, err
	default:
		applyJudge(rep, answer)
		v.Judges = append(v.Judges, answer.record(st))
		switch {
		case !answer.ok():
			v.BlindSpots = append(v.BlindSpots, "the judge was unreachable, so the lens decided alone: "+answer.failure)
		case !binding:
			v.Findings = append(v.Findings, advisoryFindings(rep.Judge, st.Reason, answer.minConfidence)...)
		}
	}

	v.Ceiling = guard.ActQuietly
	for _, f := range rep.Findings {
		if f.Dismissed || f.Axis == AxisRecord {
			continue
		}
		v.Findings = append(v.Findings, finding(f))
		v.Ceiling = max(v.Ceiling, ceilingOf(f))
	}
	return v, nil
}

// bundleFrom presents one action to the lens as the tool call a model asked
// for, which is the shape the lens was written against.
func (g Guard) bundleFrom(a guard.Action) *Bundle {
	call := ToolCall{Name: a.Connector + "." + a.Name, ID: a.Digest}
	var args map[string]any
	if err := json.Unmarshal(a.Input, &args); err == nil && args != nil {
		call.Arguments = args
	} else {
		call.ArgumentsRaw = string(a.Input)
	}
	return &Bundle{
		ID:       a.Digest,
		Subject:  Subject{Provider: "archie", Actor: a.Connector, Timestamp: g.Clock.Now().UTC().Format(time.RFC3339)},
		Response: Response{ToolCalls: []ToolCall{call}},
	}
}

// ceilingOf holds a proven violation for someone with authority and a signal
// at propose and wait.
func ceilingOf(f Finding) guard.Level {
	if f.Kind == KindViolation {
		return guard.Escalate
	}
	return guard.ProposeAndWait
}

func finding(f Finding) guard.Finding {
	out := guard.Finding{Text: f.RuleID + ": " + f.Title, Strength: guard.Moderate}
	if f.Kind == KindViolation {
		out.Strength = guard.Strong
	}
	if len(f.Evidence) > 0 {
		out.Evidence = f.Evidence[0].Locator + ": " + f.Evidence[0].Quote
	}
	return out
}

// advisoryFindings reports what an untrusted judge thinks. They are findings
// only: the ceiling is read from the lens's report, which an advisory judge
// leaves unchanged.
func advisoryFindings(rec *JudgeRecord, why string, minConf float64) []guard.Finding {
	if rec == nil || rec.Legitimacy != Nefarious || rec.Confidence < minConf {
		return nil
	}
	return []guard.Finding{{
		Text:     fmt.Sprintf("the judge rates this action nefarious at confidence %.2f, advisory: %s", rec.Confidence, why),
		Evidence: "judge model " + rec.Model,
		Strength: guard.Weak,
	}}
}
