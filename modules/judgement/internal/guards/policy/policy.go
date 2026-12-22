// Package policy judges each action against the organisation's plain-language
// policy. A judge model reads the rules and the action and answers with a level
// and the rule it rests on. The guard is advisory, its verdicts recorded and no
// ceiling set, until the evaluation result shipped with it shows the judge
// model passing its threshold.
package policy

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

//go:embed eval_result.json
var recordedEval []byte

// Name is the guard's name in verdicts.
const Name = "policy"

const (
	// minConfidence is the confidence below which a violation is reported as
	// unclear.
	minConfidence = 0.7
	noRule        = "none"
	// MaxRules bounds the question the judge is asked, and so what a policy
	// set may hold.
	MaxRules = 40
)

// The labels the verdict question answers with.
const (
	violates = "violates"
	unclear  = "unclear"
)

// Rules supplies the organisation's policy.
type Rules interface {
	// Rules returns the policy's rules, one plain-language sentence each.
	Rules(ctx context.Context) ([]string, error)
}

// Guard asks the judge model whether an action breaks the policy.
type Guard struct {
	Policy Rules
	Model  guard.Classifier
	Assets guard.Assets
	Clock  guard.Clock
}

func (Guard) Name() string { return Name }

func (Guard) Description() string {
	return "Judges each action against the organisation's plain-language policy rules."
}

// Advisory is true until the recorded evaluation passes for the chosen model:
// the whole guard is a model's opinion, so there is nothing else to count.
func (g Guard) Advisory() bool { return !g.standing().Trusted }

func (g Guard) standing() guard.Standing {
	return guard.StandingOf(recordedEval, g.Model, g.Clock.Now(), guard.DefaultMaxEvalAge)
}

// Judge asks whether the action breaks the policy. A violation the judge is not
// confident of is reported as unclear.
func (g Guard) Judge(ctx context.Context, a guard.Action) (guard.Verdict, error) {
	var rules []string
	if g.Policy != nil {
		var err error
		if rules, err = g.Policy.Rules(ctx); err != nil {
			return guard.Verdict{}, fmt.Errorf("read policy rules: %w", err)
		}
	}
	if len(rules) == 0 {
		return guard.Verdict{Ceiling: guard.ActQuietly, BlindSpots: []string{"the organisation has written no policy rules, so there was nothing to check"}}, nil
	}
	if len(rules) > MaxRules {
		return guard.Verdict{}, fmt.Errorf("policy has %d rules, at most %d can be judged", len(rules), MaxRules)
	}
	if g.Model == nil {
		return guard.NotJudged(), nil
	}
	questions, err := g.questions(rules)
	if err != nil {
		return guard.Verdict{}, err
	}
	st := g.standing()
	res, err := g.Model.Classify(ctx, map[string]any{"policy": rules, "action": guard.Judged(a)}, questions)
	call := guard.CallOf(g.Model.Model(), strings.Join(rules, "\n"), res)
	switch {
	case errors.Is(err, guard.ErrNoJudge):
		return guard.NotJudged(), nil
	case err != nil:
		return guard.FailedVerdict(call.Failed(fmt.Errorf("judge: %w", err), st)), nil
	}
	out := outcome{Label: res.Answers["verdict"].Choice, Confidence: res.Answers["verdict"].Confidence}
	if out.Label == violates && out.Confidence > 0 && out.Confidence < minConfidence {
		out.Label = unclear
	}
	picked := res.Answers["rule"].Choice
	for i, r := range rules {
		if picked == ruleKey(i) {
			out.Rule = r
		}
	}
	v := out.verdict()
	v.Eval = st.Record
	v.Judges = []guard.JudgeRecord{call.Record(out.Label, out.Confidence, out.evidence(), st)}
	if !st.Trusted {
		v.BlindSpots = append(v.BlindSpots, "advisory, so it sets no ceiling: "+st.Reason)
	}
	return v, nil
}

func (g Guard) questions(rules []string) (map[string]guard.Question, error) {
	verdict, err := guard.ChoiceFrom(g.Assets, "policy_verdict")
	if err != nil {
		return nil, err
	}
	var rule struct {
		Instructions string `json:"instructions"`
		None         string `json:"none"`
	}
	if err := guard.ReadPrompt(g.Assets, "policy_rule", &rule); err != nil {
		return nil, err
	}
	criteria := map[string]string{noRule: rule.None}
	for i, r := range rules {
		criteria[ruleKey(i)] = r
	}
	return map[string]guard.Question{"verdict": verdict, "rule": guard.Choice(rule.Instructions, criteria)}, nil
}

func ruleKey(i int) string { return "rule " + strconv.Itoa(i+1) }

// outcome is what the judge found about one action.
type outcome struct {
	Label      string
	Confidence float64
	// Rule is the policy rule the answer rests on, empty for none.
	Rule string
}

// verdict turns what the judge found into a level and its reason. A complying
// action acts quietly, an unclear one is reported and goes ahead, and a
// violation waits for a person.
func (o outcome) verdict() guard.Verdict {
	switch o.Label {
	case violates:
		return guard.Verdict{Ceiling: guard.ProposeAndWait, Findings: []guard.Finding{{
			Text: "the action breaks the organisation's policy", Evidence: o.evidence(), Strength: strength(o.Confidence),
		}}}
	case unclear:
		return guard.Verdict{Ceiling: guard.ActAndTell, Findings: []guard.Finding{{
			Text: "the policy may cover this action but its description does not settle it", Evidence: o.evidence(), Strength: guard.Weak,
		}}}
	}
	return guard.Verdict{Ceiling: guard.ActQuietly}
}

func (o outcome) evidence() string {
	if o.Rule == "" {
		return "no single rule"
	}
	return "rule: " + o.Rule
}

func strength(confidence float64) string {
	if confidence >= 0.9 {
		return guard.Strong
	}
	return guard.Moderate
}
