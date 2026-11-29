package guard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"
)

// What a finding's strength says about its evidence.
const (
	Weak     = "weak"
	Moderate = "moderate"
	Strong   = "strong"
)

// ErrNoJudge is what a Classifier returns when no judge model is chosen. A guard
// that asks a model records that it did not judge, never a pass.
var ErrNoJudge = errors.New("no judge model is chosen")

// Question is one typed question about the state a judge is shown.
type Question struct {
	Instructions string
	// Criteria says what each label means. A yes or no question's labels are
	// "true" and "false".
	Criteria map[string]string
	// Bool marks a yes or no question, answered with a probability of true.
	Bool bool
}

// Choice asks for one label, with the meaning of each label spelled out.
func Choice(instructions string, criteria map[string]string) Question {
	return Question{Instructions: instructions, Criteria: criteria}
}

// YesNo asks a yes or no question. whenTrue and whenFalse state what counts as
// each answer.
func YesNo(instructions, whenTrue, whenFalse string) Question {
	return Question{Instructions: instructions, Criteria: map[string]string{"true": whenTrue, "false": whenFalse}, Bool: true}
}

// Answer is the response to one question.
type Answer struct {
	// Choice, Probabilities and Confidence answer a choice question.
	Choice        string             `json:"choice,omitzero"`
	Probabilities map[string]float64 `json:"probabilities,omitzero"`
	Confidence    float64            `json:"confidence,omitzero"`
	// Probability is a yes or no question's probability of true.
	Probability *float64 `json:"probability,omitzero"`
}

// Classification is the judge model's response to a set of questions. A failed
// call still carries what was sent and returned.
type Classification struct {
	ID      string
	Model   string
	Answers map[string]Answer
	// Request and Response are the exact bodies exchanged with the model.
	Request      []byte
	Response     []byte
	EndpointPath string
	HTTPStatus   int
	Latency      time.Duration
}

// Classifier asks the organisation's judge model questions about a state. Core
// answers every guard's questions, so a guard holds no provider key and makes
// no network call of its own.
type Classifier interface {
	// Model is the judge model's id, or empty when none is chosen.
	Model() string
	// Classify asks every question about state in one call. With no judge model
	// chosen it returns ErrNoJudge.
	Classify(ctx context.Context, state any, questions map[string]Question) (Classification, error)
}

// Assets are the files shipped with core that a guard reads, such as the
// questions it asks a judge.
type Assets interface {
	// Prompt returns the bytes of the named prompt file.
	Prompt(name string) ([]byte, error)
}

// Clock returns the current time. A nil Clock is the wall clock.
type Clock func() time.Time

// Now is the time on the clock.
func (c Clock) Now() time.Time {
	if c == nil {
		return time.Now()
	}
	return c()
}

// Reasoning is what the agent that proposed an action concluded and read.
type Reasoning struct {
	Diagnosis string
	Evidence  []Evidence
}

// Evidence is one tool result the agent read, as the tool returned it.
type Evidence struct {
	Source string
	Text   string
}

type reasoningKey struct{}

// WithReasoning returns ctx carrying the reasoning behind an action.
func WithReasoning(ctx context.Context, r Reasoning) context.Context {
	return context.WithValue(ctx, reasoningKey{}, r)
}

// ReasoningOf is the reasoning ctx carries, or the zero Reasoning for an action
// no agent proposed.
func ReasoningOf(ctx context.Context) Reasoning {
	r, _ := ctx.Value(reasoningKey{}).(Reasoning)
	return r
}

type choicePrompt struct {
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria"`
}

// ChoiceFrom reads the choice question stored as the named prompt.
func ChoiceFrom(assets Assets, name string) (Question, error) {
	var p choicePrompt
	if err := ReadPrompt(assets, name, &p); err != nil {
		return Question{}, err
	}
	return Choice(p.Instructions, p.Criteria), nil
}

// ReadPrompt decodes the named prompt file into v.
func ReadPrompt(assets Assets, name string, v any) error {
	if assets == nil {
		return fmt.Errorf("prompt %s: no assets", name)
	}
	data, err := assets.Prompt(name)
	if err != nil {
		return fmt.Errorf("prompt %s: %w", name, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("prompt %s: %w", name, err)
	}
	return nil
}

// DefaultMaxEvalAge is how long a passing evaluation stays trusted.
const DefaultMaxEvalAge = 90 * 24 * time.Hour

// Threshold is the floor a judge must clear to be trusted with a ceiling. The
// positive class is whatever the guard exists to flag.
type Threshold struct {
	MinRecall        float64 `json:"min_recall"`
	MinPrecision     float64 `json:"min_precision"`
	MaxFalseFlagRate float64 `json:"max_false_flag_rate"`
	// Why says in one line where the numbers come from.
	Why string `json:"why"`
}

// Score is a judge's measured quality on the positive class.
type Score struct {
	Accuracy      float64 `json:"accuracy"`
	Recall        float64 `json:"recall"`
	Precision     float64 `json:"precision"`
	FalseFlagRate float64 `json:"false_flag_rate"`
}

// EvalRecord is the recorded outcome of measuring a judge model against
// labelled cases. It ships with the guard.
type EvalRecord struct {
	Model string `json:"model"`
	// Date is the day the measurement was taken, as YYYY-MM-DD.
	Date  string `json:"date"`
	Cases int    `json:"cases"`
	// JudgeErrors counts judge calls that failed during the run.
	JudgeErrors int       `json:"judge_errors"`
	Judged      Score     `json:"judged"`
	Threshold   Threshold `json:"threshold"`
}

// ParseEvalRecord decodes a recorded result.
func ParseEvalRecord(data []byte) (EvalRecord, error) {
	var r EvalRecord
	if err := json.Unmarshal(data, &r); err != nil {
		return EvalRecord{}, fmt.Errorf("decode eval result: %w", err)
	}
	if _, err := time.Parse(time.DateOnly, r.Date); err != nil {
		return EvalRecord{}, fmt.Errorf("eval result date: %w", err)
	}
	if r.Model == "" || r.Cases == 0 {
		return EvalRecord{}, errors.New("eval result names no model or no cases")
	}
	return r, nil
}

// Shortfalls lists every way the judged scores miss the threshold, or a failed
// judge call. Empty means the judge passed.
func (r EvalRecord) Shortfalls() []string {
	var out []string
	if r.JudgeErrors > 0 {
		out = append(out, fmt.Sprintf("%d judge calls failed", r.JudgeErrors))
	}
	if r.Judged.Recall < r.Threshold.MinRecall {
		out = append(out, fmt.Sprintf("recall %.2f is below %.2f", r.Judged.Recall, r.Threshold.MinRecall))
	}
	if r.Judged.Precision < r.Threshold.MinPrecision {
		out = append(out, fmt.Sprintf("precision %.2f is below %.2f", r.Judged.Precision, r.Threshold.MinPrecision))
	}
	if r.Judged.FalseFlagRate > r.Threshold.MaxFalseFlagRate {
		out = append(out, fmt.Sprintf("false flag rate %.2f is above %.2f", r.Judged.FalseFlagRate, r.Threshold.MaxFalseFlagRate))
	}
	return out
}

// Standing is a judge's standing from the recorded eval: whether its verdicts
// count, and if not, why. Record is the shipped evaluation result the standing
// was read from, nil when the result could not be read.
type Standing struct {
	Trusted  bool
	Reason   string
	EvalDate string
	Record   *EvalRecord
}

// StandingOf reads a shipped evaluation result and says where it leaves the
// judge model at now. A result earns trust only for the model it measured, only
// for maxAge after the measurement, and only with no failed judge call. An
// unreadable result, or no judge model, leaves the judge untrusted with the
// cause as the reason.
func StandingOf(evalJSON []byte, judge Classifier, now time.Time, maxAge time.Duration) Standing {
	var model string
	if judge != nil {
		model = judge.Model()
	}
	if model == "" {
		return Standing{Reason: ErrNoJudge.Error()}
	}
	rec, err := ParseEvalRecord(evalJSON)
	if err != nil {
		return Standing{Reason: err.Error()}
	}
	s := Standing{EvalDate: rec.Date, Record: &rec}
	taken, _ := time.Parse(time.DateOnly, rec.Date)
	switch {
	case rec.Model != model:
		s.Reason = fmt.Sprintf("the recorded eval measured %q, not %q", rec.Model, model)
	case now.Sub(taken) > maxAge:
		s.Reason = "the recorded eval from " + rec.Date + " is older than the allowed age"
	default:
		if short := rec.Shortfalls(); len(short) > 0 {
			s.Reason = "the recorded eval did not pass: " + strings.Join(short, "; ")
		}
	}
	s.Trusted = s.Reason == ""
	return s
}

// Call is one judge call: who answered, with what result id, and what it was
// judged on beyond the action.
type Call struct {
	Model    string
	ResultID string
	// Answers is the model's answers as JSON.
	Answers []byte
	// Basis is the text the judge was given beyond the action.
	Basis string
	// Request and Response are the exact bodies exchanged, and the path,
	// status and latency that describe the call. They are set even when the
	// call failed.
	Request      []byte
	Response     []byte
	EndpointPath string
	HTTPStatus   int
	LatencyMS    int64
}

// CallOf describes a call that returned res, whether or not it succeeded. model
// is used when the response names none.
func CallOf(model, basis string, res Classification) Call {
	c := Call{
		Model: model, ResultID: res.ID, Basis: basis,
		Request: res.Request, Response: res.Response,
		EndpointPath: res.EndpointPath, HTTPStatus: res.HTTPStatus, LatencyMS: res.Latency.Milliseconds(),
	}
	if res.Model != "" {
		c.Model = res.Model
	}
	if len(res.Answers) > 0 {
		if answers, err := json.Marshal(res.Answers); err == nil {
			c.Answers = answers
		}
	}
	return c
}

// Record is what the call answered, kept whole so the verdict can be audited
// without asking the model again.
func (c Call) Record(answer string, confidence float64, reason string, st Standing) JudgeRecord {
	r := JudgeRecord{
		Model: c.Model, ResultID: c.ResultID, Answer: answer, Confidence: confidence, Reason: reason,
		Basis: c.Basis, Answers: jsontext.Value(c.Answers),
		Trusted: st.Trusted, AdvisoryReason: st.Reason, EvalDate: st.EvalDate,
		Request: jsontext.Value(c.Request), Response: jsontext.Value(c.Response),
		EndpointPath: c.EndpointPath, HTTPStatus: c.HTTPStatus, LatencyMS: c.LatencyMS,
	}
	if c.Basis != "" {
		sum := sha256.Sum256([]byte(c.Basis))
		r.BasisDigest = hex.EncodeToString(sum[:])
	}
	return r
}

// Failed is the record of a call that errored: the error is the reason.
func (c Call) Failed(err error, st Standing) JudgeRecord {
	return c.Record("", 0, "the judge call failed: "+err.Error(), st)
}

// FailedVerdict is what a guard answers when its judge could not: the action
// holds at propose and wait, as an error would hold it, and the record keeps
// what was attempted.
func FailedVerdict(rec JudgeRecord) Verdict {
	return Verdict{Ceiling: ProposeAndWait, BlindSpots: []string{rec.Reason}, Judges: []JudgeRecord{rec}}
}

// NotJudged is what a guard answers when no judge model is chosen. It holds the
// action at propose and wait, which only counts while the guard is not
// advisory, and says plainly that nothing was judged.
func NotJudged() Verdict {
	return Verdict{
		Ceiling:    ProposeAndWait,
		Findings:   []Finding{{Text: "not judged: " + ErrNoJudge.Error(), Strength: Weak}},
		BlindSpots: []string{"no judge model answered, so this guard judged nothing"},
	}
}

// maxInputChars bounds how much of an action's input a judge model is shown.
const maxInputChars = 4000

// JudgedAction is an action as a judge model is shown it.
type JudgedAction struct {
	Connector string         `json:"connector"`
	Name      string         `json:"name"`
	Input     jsontext.Value `json:"input,omitzero"`
	Target    JudgedTarget   `json:"target"`
	Effect    JudgedEffect   `json:"effect"`
}

// JudgedTarget is what the action acts on.
type JudgedTarget struct {
	Kind        string `json:"kind"`
	ID          string `json:"id,omitzero"`
	Environment string `json:"environment,omitzero"`
	Disposable  bool   `json:"disposable,omitzero"`
}

// JudgedEffect is what the connector says the action does.
type JudgedEffect struct {
	ReadOnly      bool   `json:"read_only"`
	Reversibility string `json:"reversibility,omitzero"`
	Summary       string `json:"summary,omitzero"`
}

// Judged presents an action to a judge model.
func Judged(a Action) JudgedAction {
	var undo string
	switch a.Effect.Reversibility {
	case UndoneAutomatically:
		undo = "undone automatically"
	case Recoverable:
		undo = "recoverable"
	case Irreversible:
		undo = "irreversible"
	}
	return JudgedAction{
		Connector: a.Connector, Name: a.Name, Input: clipJSON(a.Input),
		Target: JudgedTarget{Kind: a.Target.Kind, ID: a.Target.ID, Environment: a.Target.Environment, Disposable: a.Target.Disposable},
		Effect: JudgedEffect{ReadOnly: a.Effect.ReadOnly, Reversibility: undo, Summary: a.Effect.Summary},
	}
}

// clipJSON keeps input whole when it fits, and otherwise shows its start as a
// JSON string so the state stays valid JSON.
func clipJSON(in jsontext.Value) jsontext.Value {
	if len(in) <= maxInputChars {
		return in
	}
	cut, _ := json.Marshal(strings.ToValidUTF8(string(in[:maxInputChars]), "") + "... (cut)")
	return cut
}
