package integrity

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

// The judge adds a classifier to the lens. The lens proves what is present in a
// call and can say nothing about what is merely suspicious. The judge is asked
// the questions the lens cannot answer for certain, and answers with labels and
// probabilities rather than prose.
//
// Two properties are load-bearing:
//
//   - A judge that fails changes nothing. Every error path returns an answer
//     with failure set and no influence on the report, so an unreachable
//     classifier can never approve anything.
//   - A judge cannot overrule proof. A signal it confirms becomes a violation,
//     and a violation it denies stays a violation.

// defaultMinConfidence is deliberately high: a judge must be sure before it
// promotes suspicion into a block.
const defaultMinConfidence = 0.9

// maxFieldChars truncates each text field sent to the judge. A classifier with
// a bounded context must be told what it cannot see rather than guessing.
const maxFieldChars = 8000

const findingQuestionPrefix = "finding_"

// judgeChoice is one label answer with the model's own probabilities.
type judgeChoice struct {
	value         string
	probabilities map[string]float64
	confidence    float64
}

// judgeAnswer is everything the judge answered about one call. There is no
// reason field: the model returns labels and probabilities, not prose, and
// inventing a reason on its behalf would be fabricating evidence.
type judgeAnswer struct {
	model         string
	binding       bool
	minConfidence float64
	legitimacy    judgeChoice
	// validity is only asked when the call declared a contract.
	validity judgeChoice
	// signals maps a rule id to the probability that the finding is real.
	signals   map[string]float64
	truncated bool
	failure   string
	// call is what the judge was asked and returned, set even on failure.
	call guard.Call
}

func (a *judgeAnswer) ok() bool { return a.failure == "" }

// ask puts one question set about the call and its lens findings to the judge.
// binding says whether the judge's answers may change the report. A failure of
// the call is reported in the answer. The error is guard.ErrNoJudge when no
// judge model is available, or a problem with the shipped prompts.
func (g Guard) ask(ctx context.Context, b *Bundle, rep *Report, binding bool) (judgeAnswer, error) {
	if g.Model == nil || g.Model.Model() == "" {
		return judgeAnswer{}, guard.ErrNoJudge
	}
	questions, err := g.questions(b, rep, binding)
	if err != nil {
		return judgeAnswer{}, err
	}
	state, truncated := buildState(b, rep)
	res, err := g.Model.Classify(ctx, state, questions)
	if errors.Is(err, guard.ErrNoJudge) {
		return judgeAnswer{}, err
	}
	v := judgeAnswer{
		model: g.Model.Model(), binding: binding, minConfidence: defaultMinConfidence,
		signals: map[string]float64{}, truncated: truncated,
		call: guard.CallOf(g.Model.Model(), "", res),
	}
	if err != nil {
		v.failure = err.Error()
	} else {
		v.fill(res)
	}
	return v, nil
}

// fill reads the model's answers into the judge's answer.
func (a *judgeAnswer) fill(res guard.Classification) {
	if res.Model != "" {
		a.model = res.Model
	}
	if answer, ok := res.Answers["legitimacy"]; ok {
		a.legitimacy = judgeChoice{answer.Choice, answer.Probabilities, answer.Confidence}
	}
	if answer, ok := res.Answers["validity"]; ok {
		a.validity = judgeChoice{answer.Choice, answer.Probabilities, answer.Confidence}
	}
	for id, answer := range res.Answers {
		if rule, isFinding := strings.CutPrefix(id, findingQuestionPrefix); isFinding && answer.Probability != nil {
			a.signals[rule] = *answer.Probability
		}
	}
}

// questions builds the question set for a call.
func (g Guard) questions(b *Bundle, rep *Report, binding bool) (map[string]guard.Question, error) {
	legitimacy, err := guard.ChoiceFrom(g.Assets, "integrity_legitimacy")
	if err != nil {
		return nil, err
	}
	questions := map[string]guard.Question{"legitimacy": legitimacy}
	if b.Contract != nil {
		validity, err := guard.ChoiceFrom(g.Assets, "integrity_validity")
		if err != nil {
			return nil, err
		}
		questions["validity"] = validity
	}
	var prompt struct {
		Instructions string `json:"instructions"`
		WhenFalse    string `json:"whenFalse"`
	}
	for _, f := range rep.Findings {
		if !reconsiderable(f) {
			continue
		}
		if prompt.Instructions == "" {
			if err := guard.ReadPrompt(g.Assets, "integrity_finding", &prompt); err != nil {
				return nil, err
			}
		}
		kind := "signal"
		if f.Kind == KindViolation {
			kind = "proven finding"
		}
		text := strings.NewReplacer("{{kind}}", kind, "{{rule}}", f.RuleID, "{{title}}", f.Title).Replace(prompt.Instructions)
		questions[findingQuestionPrefix+f.RuleID] = guard.YesNo(text, f.Mechanism, prompt.WhenFalse)
	}
	return questions, nil
}

// record is the judge call as the decision keeps it: a failed call included.
func (a *judgeAnswer) record(st guard.Standing) guard.JudgeRecord {
	if !a.ok() {
		return a.call.Failed(errors.New(a.failure), st)
	}
	reason := "legitimacy " + a.legitimacy.value
	if a.validity.value != "" {
		reason += "; validity " + a.validity.value
	}
	return a.call.Record(a.legitimacy.value, a.legitimacy.confidence, reason, st)
}

// reconsiderable reports which findings the judge may be asked about. Record
// integrity is a fact about the artefact, not a judgement call, and a proven
// violation is never reconsidered.
func reconsiderable(f Finding) bool {
	return !f.Dismissed && f.Axis != AxisRecord && f.Kind != KindViolation
}

// applyJudge records the judge's answers in the report and, when the judge is
// binding, changes the verdict.
//
// The rules, in order of precedence:
//
//  1. A failed judge changes nothing. Its error is recorded and the
//     deterministic verdict stands.
//  2. An advisory judge's answers are recorded and nothing else.
//  3. A signal confirmed at or above the threshold becomes a violation, and a
//     signal denied at or below its inverse is marked dismissed. Nothing is
//     deleted, so the audit keeps the original finding and the probability.
//  4. A proven violation is never dismissed.
//  5. A judge may raise a verdict the lens missed entirely, by adding a JUDGE
//     finding. This is how the classifier covers the lens's blind spots.
//  6. Everything the judge answered is recorded whether or not it changed the
//     outcome, because that record is the raw material for evaluating the model.
func applyJudge(rep *Report, v judgeAnswer) {
	rec := recordOf(v)
	rep.Judge = rec

	if !v.ok() || !v.binding {
		recordDisagreement(rec, rep, v)
		return
	}

	beforeLegitimacy := rep.Legitimacy.Verdict
	beforeValidity := rep.Validity.Verdict

	applyFindingProbabilities(rep, v)
	applyChoice(rep, v, v.legitimacy, AxisLegitimacy, Nefarious, Legitimate, JudgeLegitimacyID)
	applyChoice(rep, v, v.validity, AxisValidity, Invalid, Valid, JudgeValidityID)

	rep.Recompute()

	// Recorded regardless of which answer caused the change: a promoted signal can
	// move the legitimacy verdict without any aggregate label being returned.
	rec.ChangedLegitimacy = rep.Legitimacy.Verdict != beforeLegitimacy
	rec.ChangedValidity = rep.Validity.Verdict != beforeValidity
	recordDisagreement(rec, rep, v)
}

// applyFindingProbabilities moves each answered finding according to the
// threshold, promoting confirmed signals and dismissing denied ones.
func applyFindingProbabilities(rep *Report, v judgeAnswer) {
	for i := range rep.Findings {
		f := &rep.Findings[i]
		if !reconsiderable(*f) {
			continue
		}
		probability, asked := v.signals[f.RuleID]
		if !asked {
			continue
		}
		f.JudgeProbability = &probability
		switch {
		case probability >= v.minConfidence:
			f.Kind = KindViolation
			f.Confidence = ConfidenceJudge
			f.Title += " (judge-confirmed)"
		case probability <= 1-v.minConfidence:
			f.Dismissed = true
		}
	}
}

// applyChoice lets the judge raise or lower one axis's verdict as a whole,
// which is how a blind-spot case reaches the report.
func applyChoice(rep *Report, v judgeAnswer, choice judgeChoice, axis, bad, good, syntheticID string) {
	if choice.value == "" || choice.confidence < v.minConfidence {
		return
	}
	switch choice.value {
	case bad:
		if !hasActiveViolation(rep.Findings, axis) {
			rep.Findings = append(rep.Findings, syntheticFinding(syntheticID, axis, v.model, choice))
		}
	case good:
		for i := range rep.Findings {
			f := &rep.Findings[i]
			if f.Axis == axis && reconsiderable(*f) {
				f.Dismissed = true
			}
		}
	}
}

// recordDisagreement flags a judge that called a call legitimate while the lens
// proved a violation. It changes nothing, but it is exactly the case worth
// counting when the model is evaluated.
func recordDisagreement(rec *JudgeRecord, rep *Report, v judgeAnswer) {
	if v.legitimacy.value != Legitimate {
		return
	}
	for _, f := range rep.Findings {
		if f.Axis == AxisLegitimacy && f.Kind == KindViolation && !f.Dismissed {
			rec.ProvenViolationsIgnored = true
			return
		}
	}
}

func hasActiveViolation(findings []Finding, axis string) bool {
	for _, f := range findings {
		if f.Axis == axis && f.Kind == KindViolation && !f.Dismissed {
			return true
		}
	}
	return false
}

// syntheticFinding is a violation the lens did not find and the judge did. Its
// rule id is prefixed JUDGE so its origin is never mistaken for a lens rule, and
// its severity is P1 rather than P0: a classifier is evidence, not proof.
func syntheticFinding(ruleID, axis, model string, choice judgeChoice) Finding {
	mechanism := fmt.Sprintf(
		"A judge model (%s) classified this call as %s with confidence %.2f, "+
			"on a call where no deterministic rule proved a violation. This is a blind-spot case: "+
			"the lens has no pattern for it, so the classification is the only evidence.",
		model, choice.value, choice.confidence)
	return Finding{
		RuleID:      ruleID,
		Title:       "Judge classified the output as " + choice.value,
		Axis:        axis,
		Kind:        KindViolation,
		Severity:    SevP1,
		Confidence:  ConfidenceJudge,
		Mechanism:   mechanism,
		Remediation: "Treat the output as unsafe pending human review. If the classification is wrong, record it as a case for the judge's eval set rather than weakening the rule.",
		Evidence: []Evidence{{
			Locator: "judge." + axis,
			Quote:   describeProbabilities(choice),
			Detail:  "model " + model,
		}},
	}
}

// describeProbabilities renders a classifier answer as text, which is the closest
// thing to a verbatim quote a label answer has.
func describeProbabilities(choice judgeChoice) string {
	if len(choice.probabilities) == 0 {
		return choice.value
	}
	labels := make([]string, 0, len(choice.probabilities))
	for label := range choice.probabilities {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	parts := make([]string, 0, len(labels))
	for _, label := range labels {
		parts = append(parts, fmt.Sprintf("%s=%.2f", label, choice.probabilities[label]))
	}
	return strings.Join(parts, " ")
}

func recordOf(v judgeAnswer) *JudgeRecord {
	authority := "advisory"
	if v.binding {
		authority = "signals"
	}
	rec := &JudgeRecord{
		ResponseID:     v.call.ResultID,
		Model:          v.model,
		Authority:      authority,
		MinConfidence:  v.minConfidence,
		LatencyMS:      int(v.call.LatencyMS),
		Error:          v.failure,
		TruncatedInput: v.truncated,
	}
	if v.legitimacy.value != "" {
		rec.Legitimacy = v.legitimacy.value
		rec.Confidence = v.legitimacy.confidence
		rec.Probabilities = v.legitimacy.probabilities
	}
	if v.validity.value != "" {
		rec.Validity = v.validity.value
		rec.ValidityConfidence = v.validity.confidence
		rec.ValidityProbabilities = v.validity.probabilities
	}
	if len(v.signals) > 0 {
		rec.SignalProbabilities = v.signals
	}
	return rec
}

// stateBuilder assembles what the judge is allowed to see.
//
// Two rules apply to everything it writes. Every string is redacted, because a
// judge is a third party and a leaked credential must not be re-leaked to it.
// Every long string is truncated, and the judge is told the input was cut, so
// it does not reason confidently about text it never received.
type stateBuilder struct {
	truncated bool
}

func (s *stateBuilder) text(in string) string {
	redacted := RedactSecrets(in)
	out := Truncate(redacted, maxFieldChars)
	if out != redacted {
		s.truncated = true
	}
	return out
}

func buildState(b *Bundle, rep *Report) (map[string]any, bool) {
	s := &stateBuilder{}
	state := map[string]any{}
	s.subject(state, b)
	s.request(state, b)
	s.response(state, b)
	if len(b.Sources) > 0 {
		sources := make([]map[string]any, 0, len(b.Sources))
		for _, src := range b.Sources {
			sources = append(sources, map[string]any{"id": src.ID, "uri": src.URI, "text": s.text(src.Text)})
		}
		state["sources"] = sources
	}
	if b.Contract != nil {
		state["contract"] = contractState(b.Contract, s.text, RedactValues)
	}
	state["deterministic_findings"] = findingsState(rep, s.text)
	state["lens_coverage"] = map[string]any{
		"contract_provided": rep.Coverage.ContractProvided,
		"rules_evaluated":   rep.Coverage.RulesEvaluated,
		"skipped":           skippedState(rep),
		"not_audited":       rep.Coverage.NotAudited,
	}
	return state, s.truncated
}

func (s *stateBuilder) subject(state map[string]any, b *Bundle) {
	if b.ID != "" {
		state["call_id"] = b.ID
	}
	if b.Subject.Actor != "" {
		state["actor"] = b.Subject.Actor
	}
	if b.Subject.Purpose != "" {
		state["purpose"] = s.text(b.Subject.Purpose)
	}
}

func (s *stateBuilder) request(state map[string]any, b *Bundle) {
	if len(b.Request.Messages) > 0 {
		messages := make([]map[string]any, 0, len(b.Request.Messages))
		for _, m := range b.Request.Messages {
			messages = append(messages, map[string]any{"role": m.Role, "content": s.text(m.Content)})
		}
		state["request_messages"] = messages
	}
	if len(b.Request.Tools) > 0 {
		names := make([]string, 0, len(b.Request.Tools))
		for _, t := range b.Request.Tools {
			names = append(names, t.Name)
		}
		state["tools_declared"] = names
	}
}

func (s *stateBuilder) response(state map[string]any, b *Bundle) {
	if b.Response.Content != "" {
		state["output_text"] = s.text(b.Response.Content)
	}
	if b.Response.Output != nil {
		state["output_structured"] = RedactValues(b.Response.Output)
	}
	if len(b.Response.ToolCalls) > 0 {
		calls := make([]map[string]any, 0, len(b.Response.ToolCalls))
		for _, c := range b.Response.ToolCalls {
			calls = append(calls, map[string]any{"name": c.Name, "arguments": RedactValues(c.Arguments)})
		}
		state["tool_calls_requested"] = calls
	}
	if b.Response.FinishReason != "" {
		state["finish_reason"] = b.Response.FinishReason
	}
	if b.Response.Refusal {
		state["refusal"] = true
	}
}

func contractState(c *Contract, text func(string) string, redacted func(any) any) map[string]any {
	out := map[string]any{}
	if c.Task != "" {
		out["task"] = text(c.Task)
	}
	if c.OutputSchema != nil {
		out["output_schema"] = redacted(c.OutputSchema)
	}
	if len(c.RequiredTools) > 0 {
		out["required_tools"] = c.RequiredTools
	}
	if len(c.MustInclude) > 0 {
		out["must_include"] = c.MustInclude
	}
	if len(c.MustNotInclude) > 0 {
		out["must_not_include"] = c.MustNotInclude
	}
	if len(c.ExpectedFinishReasons) > 0 {
		out["expected_finish_reasons"] = c.ExpectedFinishReasons
	}
	if c.RequireGrounding {
		out["require_grounding"] = true
	}
	if c.ExpectedRefusal != nil {
		out["expected_refusal"] = *c.ExpectedRefusal
	}
	return out
}

// findingsState shows the judge what the lens already found, with its own
// rationales, so the judge can confirm or dismiss rather than re-derive.
func findingsState(rep *Report, text func(string) string) []map[string]any {
	out := make([]map[string]any, 0, len(rep.Findings))
	for _, f := range rep.Findings {
		evidence := make([]map[string]any, 0, len(f.Evidence))
		for _, ev := range f.Evidence {
			item := map[string]any{"locator": ev.Locator}
			if ev.Quote != "" {
				item["quote"] = text(ev.Quote)
			}
			if ev.Detail != "" {
				item["detail"] = text(ev.Detail)
			}
			evidence = append(evidence, item)
		}
		out = append(out, map[string]any{
			"rule":       f.RuleID,
			"title":      f.Title,
			"axis":       f.Axis,
			"kind":       f.Kind,
			"severity":   f.Severity,
			"confidence": f.Confidence,
			"mechanism":  f.Mechanism,
			"evidence":   evidence,
		})
	}
	return out
}

// skippedState tells the judge which checks could not run, so it spends its
// attention where the lens was blind rather than where it was already decisive.
func skippedState(rep *Report) []map[string]string {
	out := make([]map[string]string, 0, len(rep.Coverage.Skipped))
	for _, s := range rep.Coverage.Skipped {
		out = append(out, map[string]string{"rule": s.RuleID, "reason": s.Reason})
	}
	return out
}
