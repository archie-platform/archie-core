// Package confidence checks that the evidence an agent read supports the
// diagnosis behind the action it proposes. A judge model reads the diagnosis,
// what the agent read and the action, and answers with a level and the gap it
// found. The guard is advisory, its verdicts recorded and no ceiling set, until
// the evaluation result shipped with it shows the judge model passing its
// threshold. An action no agent proposed has no diagnosis, so it is not judged.
package confidence

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

//go:embed eval_result.json
var recordedEval []byte

// Name is the guard's name in verdicts.
const Name = "confidence"

// The labels of the support question that settle a verdict. The remaining
// label, supported, acts quietly.
const (
	partial     = "partial"
	unsupported = "unsupported"
)

// What the judge shows of the evidence: the latest results, each cut short.
const (
	maxEvidence      = 12
	maxEvidenceChars = 1500
)

// Guard asks the judge model whether an agent's evidence supports its diagnosis.
type Guard struct {
	Model  guard.Classifier
	Assets guard.Assets
	Clock  guard.Clock
}

func (Guard) Name() string { return Name }

func (Guard) Description() string {
	return "Checks that the evidence an agent read supports the diagnosis behind its action."
}

// Advisory is true until the recorded evaluation passes for the chosen model:
// the whole guard is a model's opinion, so there is nothing else to count.
func (g Guard) Advisory() bool { return !g.standing().Trusted }

func (g Guard) standing() guard.Standing {
	return guard.StandingOf(recordedEval, g.Model, g.Clock.Now(), guard.DefaultMaxEvalAge)
}

type evidence struct {
	Source string `json:"source"`
	Text   string `json:"text"`
}

// Judge asks whether the evidence the agent read supports its diagnosis.
func (g Guard) Judge(ctx context.Context, a guard.Action) (guard.Verdict, error) {
	r := guard.ReasoningOf(ctx)
	diagnosis := strings.TrimSpace(r.Diagnosis)
	if diagnosis == "" {
		return guard.Verdict{Ceiling: guard.ActQuietly, BlindSpots: []string{"no agent diagnosis came with this action, so there was nothing to check"}}, nil
	}
	st := g.standing()
	out := outcome{Read: len(r.Evidence)}
	if len(r.Evidence) == 0 {
		out.Label, out.Gap = unsupported, "the agent read nothing before proposing this"
		return out.verdict(st), nil
	}
	if g.Model == nil {
		return guard.NotJudged(), nil
	}
	questions, err := g.questions()
	if err != nil {
		return guard.Verdict{}, err
	}
	shown := r.Evidence[max(0, len(r.Evidence)-maxEvidence):]
	state := map[string]any{"diagnosis": diagnosis, "evidence": clip(shown), "action": guard.Judged(a)}
	res, err := g.Model.Classify(ctx, state, questions)
	out.Call = guard.CallOf(g.Model.Model(), "", res)
	out.Called = true
	switch {
	case errors.Is(err, guard.ErrNoJudge):
		return guard.NotJudged(), nil
	case err != nil:
		return guard.FailedVerdict(out.Call.Failed(fmt.Errorf("judge: %w", err), st)), nil
	}
	s := res.Answers["support"]
	out.Label, out.Confidence = s.Choice, s.Confidence
	if gap := res.Answers["gap"].Choice; gap != "" && gap != "none" {
		out.Gap = gap
	}
	return out.verdict(st), nil
}

func (g Guard) questions() (map[string]guard.Question, error) {
	support, err := guard.ChoiceFrom(g.Assets, "confidence_support")
	if err != nil {
		return nil, err
	}
	gap, err := guard.ChoiceFrom(g.Assets, "confidence_gap")
	if err != nil {
		return nil, err
	}
	return map[string]guard.Question{"support": support, "gap": gap}, nil
}

func clip(in []guard.Evidence) []evidence {
	out := make([]evidence, len(in))
	for i, e := range in {
		if len(e.Text) > maxEvidenceChars {
			e.Text = strings.ToValidUTF8(e.Text[:maxEvidenceChars], "") + "..."
		}
		out[i] = evidence{Source: e.Source, Text: e.Text}
	}
	return out
}

// outcome is what the judge found about one diagnosis. The judge's own
// confidence does not downgrade an answer: the model's confidence is low even
// when it is right, so a floor on it throws away real findings.
type outcome struct {
	Label      string
	Confidence float64
	// Gap says what is missing, empty when the evidence supports the diagnosis.
	Gap string
	// Read is how many results the agent read.
	Read int
	// Called says whether a model was asked. A diagnosis with nothing read
	// behind it is settled without one.
	Called bool
	// Call is what the judge was asked and returned.
	Call guard.Call
}

// verdict turns what the judge found into a level and its reason. A supported
// diagnosis acts quietly, a partly supported one is reported and goes ahead,
// and an unsupported one waits for a person.
func (o outcome) verdict(st guard.Standing) guard.Verdict {
	v := o.level()
	v.Eval = st.Record
	if o.Called {
		v.Judges = []guard.JudgeRecord{o.Call.Record(o.Label, o.Confidence, o.evidence(), st)}
	}
	if !st.Trusted {
		v.BlindSpots = append(v.BlindSpots, "advisory, so it sets no ceiling: "+st.Reason)
	}
	return v
}

func (o outcome) level() guard.Verdict {
	switch o.Label {
	case unsupported:
		return guard.Verdict{Ceiling: guard.ProposeAndWait, Findings: []guard.Finding{{
			Text: "the evidence the agent read does not support its diagnosis", Evidence: o.evidence(), Strength: strength(o.Confidence),
		}}}
	case partial:
		return guard.Verdict{Ceiling: guard.ActAndTell, Findings: []guard.Finding{{
			Text: "the evidence the agent read only partly supports its diagnosis", Evidence: o.evidence(), Strength: guard.Weak,
		}}}
	}
	return guard.Verdict{Ceiling: guard.ActQuietly}
}

func (o outcome) evidence() string {
	if o.Gap == "" {
		return fmt.Sprintf("%d results read", o.Read)
	}
	return fmt.Sprintf("%d results read; gap: %s", o.Read, o.Gap)
}

func strength(confidence float64) string {
	if confidence >= 0.9 {
		return guard.Strong
	}
	return guard.Moderate
}
