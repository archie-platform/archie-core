package judgement

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/archie-platform/archie-core/internal/platform/modelexchange"

	"github.com/samcharles93/ai-sdk/decide"

	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

// DecisionSettings supplies the organisation's decision model. The client is built
// from organisation settings only, so nothing in an action or an event can
// change where a decision request goes.
type DecisionSettings interface {
	DecisionModel(ctx context.Context) (governance.Model, error)
	DecisionDecider(ctx context.Context, transport http.RoundTripper) (governance.Decider, governance.Model, error)
}

const (
	// modelLookupTimeout bounds the settings read behind Model, which has no
	// context to take a deadline from.
	modelLookupTimeout = 5 * time.Second
)

// Classifier answers the compiled guards' questions with the organisation's decision
// model, and keeps what was sent and returned for the decision's record.
type Classifier struct {
	settings DecisionSettings
	now      func() time.Time
}

// NewClassifier returns a Judge reading the decision model from settings.
func NewClassifier(settings DecisionSettings) *Classifier {
	return &Classifier{settings: settings, now: time.Now}
}

var _ guard.Classifier = (*Classifier)(nil)

// Model is the chosen decision model's name, or empty when none is chosen or the
// settings can't be read.
func (j *Classifier) Model() string {
	ctx, cancel := context.WithTimeout(context.Background(), modelLookupTimeout)
	defer cancel()
	model, err := j.settings.DecisionModel(ctx)
	if err != nil {
		return ""
	}
	return model.Model
}

// Classify puts every question to the decision model in one call. With no judge
// model chosen it returns guard.ErrNoJudge. A call that fails still returns
// the request and response it exchanged.
func (j *Classifier) Classify(ctx context.Context, state any, questions map[string]guard.Question) (guard.Classification, error) {
	record := modelexchange.NewRecorder(http.DefaultTransport)
	decider, model, err := j.settings.DecisionDecider(ctx, record)
	switch {
	case errors.Is(err, governance.ErrNoDecisionModel):
		return guard.Classification{}, guard.ErrNoJudge
	case err != nil:
		return guard.Classification{}, fmt.Errorf("build the decision client: %w", err)
	}
	req, err := decideRequest(model.Model, state, questions)
	if err != nil {
		return guard.Classification{}, err
	}
	start := j.now()
	resp, callErr := decider(ctx, req)
	out := classification(record, model.Model, j.now().Sub(start))
	if callErr != nil {
		return out, callErr
	}
	if resp.Model != "" {
		out.Model = resp.Model
	}
	out.Answers, err = answersOf(resp, questions)
	return out, err
}

// decideRequest turns the guards' questions into one typed request. Questions
// are ordered by name so the same state asks the same thing every time.
func decideRequest(model string, state any, questions map[string]guard.Question) (decide.Request, error) {
	input, err := json.Marshal(state)
	if err != nil {
		return decide.Request{}, fmt.Errorf("encode the judged state: %w", err)
	}
	req := decide.Request{Model: model, Input: string(input)}
	for _, name := range slices.Sorted(maps.Keys(questions)) {
		req.Questions = append(req.Questions, decideQuestion(name, questions[name]))
	}
	return req, nil
}

func decideQuestion(name string, q guard.Question) decide.Question {
	if q.Bool {
		instructions := q.Instructions
		if q.Criteria["true"] != "" {
			instructions += "\nAnswer true when: " + q.Criteria["true"]
		}
		if q.Criteria["false"] != "" {
			instructions += "\nAnswer false when: " + q.Criteria["false"]
		}
		return decide.Question{Name: name, Type: decide.Predicate, Instructions: instructions}
	}
	out := decide.Question{Name: name, Type: decide.Choice, Instructions: q.Instructions}
	for _, label := range slices.Sorted(maps.Keys(q.Criteria)) {
		out.Choices = append(out.Choices, decide.Option{Value: decide.String(label), Description: q.Criteria[label]})
	}
	return out
}

// answersOf reads the response into one answer per question. A missing answer
// or a refusal is an error: a guard must not read silence as a pass.
func answersOf(resp decide.Response, questions map[string]guard.Question) (map[string]guard.Answer, error) {
	out := make(map[string]guard.Answer, len(questions))
	for name := range questions {
		a, ok := resp.Answer(name)
		switch {
		case !ok:
			return nil, fmt.Errorf("the decision model gave no answer to %q", name)
		case a.IsRefusal():
			return nil, fmt.Errorf("the decision model refused to answer %q", name)
		}
		answer := guard.Answer{Confidence: a.Confidence}
		switch {
		case a.Predicate != nil:
			p := a.Predicate.Probability
			answer.Probability = &p
		case a.Choice != nil:
			answer.Choice = valueText(a.Choice.Choice)
			answer.Probabilities = make(map[string]float64, len(a.Choice.Probabilities))
			for _, p := range a.Choice.Probabilities {
				answer.Probabilities[valueText(p.Value)] = p.Probability
			}
		default:
			return nil, fmt.Errorf("the decision model answered %q with an unexpected kind %q", name, a.Type)
		}
		out[name] = answer
	}
	return out, nil
}

func valueText(v decide.Value) string {
	if b, ok := v.BoolValue(); ok {
		return strconv.FormatBool(b)
	}
	s, _ := v.StringValue()
	return s
}

func classification(record *modelexchange.Recorder, model string, latency time.Duration) guard.Classification {
	last := record.Last()
	return guard.Classification{
		Model: model, Request: last.Request, Response: last.Response,
		EndpointPath: last.Path, HTTPStatus: last.Status, Latency: latency,
	}
}
