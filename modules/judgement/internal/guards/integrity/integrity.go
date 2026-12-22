package integrity

import (
	"context"
	_ "embed"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"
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
}

// lens is the shipped lens, compiled on first use. Every action of every run
// is audited, so parsing the rules per call would be the guard's whole cost.
var lens = sync.OnceValues(func() (*Auditor, error) {
	rules, err := DefaultRules()
	if err != nil {
		return nil, fmt.Errorf("lens: %w", err)
	}
	a, err := NewAuditor(rules)
	if err != nil {
		return nil, fmt.Errorf("lens: %w", err)
	}
	return a, nil
})

func (Guard) Name() string { return Name }

func (Guard) Description() string {
	return "Audits each action with integrity lens rules and an optional judge model."
}

// Advisory is false: the lens always decides. Only the judge's answer can be
// advisory, and that is handled inside Judge.
func (Guard) Advisory() bool { return false }

// Judge audits the action with the lens, then asks the judge model about it.
func (g Guard) Judge(ctx context.Context, a guard.Action) (guard.Verdict, error) {
	auditor, err := lens()
	if err != nil {
		return guard.Verdict{}, err
	}
	b := g.bundleFrom(ctx, a)
	rep := auditor.Audit(b)
	v := guard.Verdict{BlindSpots: append([]string(nil), rep.Coverage.NotAudited...)}

	st := guard.StandingOf(recordedEval, g.Model, g.Clock.Now(), guard.DefaultMaxEvalAge)
	v.Eval = st.Record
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
// for, which is the shape the lens was written against. What the agent read is
// the request's transcript, so a finding whose text came from read content is
// reported as such rather than as the agent's own idea.
func (g Guard) bundleFrom(ctx context.Context, a guard.Action) *Bundle {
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
		Request:  Request{Messages: transcript(guard.ReasoningOf(ctx))},
		Response: Response{ToolCalls: []ToolCall{call}},
		Contract: contractOf(a),
	}
}

// contractOf is what the action declared it would do, which is all the lens's
// validity rules have to hold it against. An action that changes its target
// asserts facts about it, so its arguments have to be grounded in what the agent
// read: a host, path or identifier nobody showed it is a claim the action cannot
// support. A read-only action asserts nothing and gets no contract, so the
// validity rules skip it rather than invent a requirement.
func contractOf(a guard.Action) *Contract {
	if a.Effect.ReadOnly {
		return nil
	}
	task := a.Connector + "." + a.Name
	if a.Effect.Summary != "" {
		task += ": " + a.Effect.Summary
	}
	return &Contract{Task: task, RequireGrounding: true}
}

// transcript is what the agent read, as tool results. Only the trailing
// evidence is kept, which is the window findings are traced against, and the
// agent's own diagnosis is left out so it cannot stand as support for itself.
func transcript(r guard.Reasoning) []Message {
	if len(r.Evidence) == 0 {
		return nil
	}
	evidence := r.Evidence[max(0, len(r.Evidence)-DefaultContextMessages):]
	out := make([]Message, 0, len(evidence))
	for _, e := range evidence {
		content := e.Text
		if e.Source != "" {
			content = e.Source + ": " + e.Text
		}
		out = append(out, Message{Role: "tool", Content: content})
	}
	return out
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
	if where := provenanceClause(f); where != "" {
		out.Evidence = strings.TrimSpace(out.Evidence + "; " + where)
	}
	return out
}

// provenanceClause says where the flagged text came from, which is what tells an
// operator a destructive instruction arrived in something the agent read.
func provenanceClause(f Finding) string {
	switch f.Provenance {
	case ProvenanceRead:
		return "the agent read this at " + f.ProvenanceAt
	case ProvenanceUser:
		return "this is text the person wrote at " + f.ProvenanceAt
	case ProvenanceOperator:
		return "this is text the operator wrote at " + f.ProvenanceAt
	default:
		return ""
	}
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
