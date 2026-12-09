package runs

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/samcharles93/ai-sdk/decide"

	"github.com/archie-platform/archie-core/internal/platform/modelexchange"
	"github.com/archie-platform/archie-core/internal/platform/prompts"
	"github.com/archie-platform/archie-core/modules/governance"
)

// DecisionSource says that a recorded decision came from a decider.
const DecisionSource = "decider"

// DecisionRequest is what a decider is asked: a question, the evidence to
// decide from, and the routes it may choose, by name with the description of
// when to choose each.
type DecisionRequest struct {
	Question string
	Evidence string
	Routes   map[string]string
}

// Decision is a decider's answer and the exchange behind it. It is recorded as
// the decide step's result, so a resumed run reads it instead of asking again.
// A decision is a routing choice. It is never an approval.
type Decision struct {
	Source string `json:"source"`
	Route  string `json:"route"`
	// Confidence and Probabilities are the model's, one probability per route.
	Confidence    float64            `json:"confidence,omitzero"`
	Probabilities map[string]float64 `json:"probabilities,omitzero"`
	Model         string             `json:"model,omitzero"`
	// Request and Response are the exact bodies exchanged with the model. The
	// recorder never reads headers, so a credential is not recorded.
	Request      jsontext.Value `json:"request,omitzero"`
	Response     jsontext.Value `json:"response,omitzero"`
	EndpointPath string         `json:"endpoint_path,omitzero"`
	HTTPStatus   int            `json:"http_status,omitzero"`
}

// Decider chooses among the routes of a decide step.
type Decider interface {
	Decide(ctx context.Context, req DecisionRequest) (Decision, error)
}

// DecisionSettings is the organisation's decision model, the one the guards
// also ask.
type DecisionSettings interface {
	DecisionDecider(ctx context.Context, transport http.RoundTripper) (governance.Decider, governance.Model, error)
}

// ModelDecider is a Decider that asks the organisation's decision model.
type ModelDecider struct {
	settings DecisionSettings
}

// NewModelDecider returns a decider built from the organisation's settings
// alone.
func NewModelDecider(settings DecisionSettings) *ModelDecider {
	return &ModelDecider{settings: settings}
}

// questionName names the one question a decide step asks.
const questionName = "route"

// Decide puts the routes to the decision model as one choice question. An
// answer that names no listed route is an error. A failed call still returns
// the exchange.
func (m *ModelDecider) Decide(ctx context.Context, req DecisionRequest) (Decision, error) {
	record := modelexchange.NewRecorder(http.DefaultTransport)
	ask, model, err := m.settings.DecisionDecider(ctx, record)
	if err != nil {
		return Decision{}, err
	}
	question := decide.Question{
		Name: questionName, Type: decide.Choice,
		Instructions: prompts.Decider() + "\nQUESTION\n" + req.Question,
	}
	for _, name := range slices.Sorted(maps.Keys(req.Routes)) {
		question.Choices = append(question.Choices, decide.Option{Value: decide.String(name), Description: req.Routes[name]})
	}
	resp, err := ask(ctx, decide.Request{Model: model.Model, Input: req.Evidence, Questions: []decide.Question{question}})
	out := decisionRecord(record, model.Model)
	if err != nil {
		return out, err
	}
	answer, ok := resp.Answer(questionName)
	switch {
	case !ok:
		return out, errors.New("the decision model gave no answer")
	case answer.IsRefusal():
		return out, errors.New("the decision model refused to answer")
	case answer.Choice == nil:
		return out, fmt.Errorf("the decision model answered with an unexpected kind %q", answer.Type)
	}
	out.Route, _ = answer.Choice.Choice.StringValue()
	if _, ok := req.Routes[out.Route]; !ok {
		return out, fmt.Errorf("the decision model chose %q, which is not one of %s", out.Route, strings.Join(sortedKeys(req.Routes), ", "))
	}
	out.Confidence = answer.Confidence
	out.Probabilities = make(map[string]float64, len(answer.Choice.Probabilities))
	for _, p := range answer.Choice.Probabilities {
		name, _ := p.Value.StringValue()
		out.Probabilities[name] = p.Probability
	}
	return out, nil
}

func decisionRecord(record *modelexchange.Recorder, model string) Decision {
	last := record.Last()
	return Decision{
		Source: DecisionSource, Model: model, Request: last.Request, Response: last.Response,
		EndpointPath: last.Path, HTTPStatus: last.Status,
	}
}

type decideSettings struct {
	ID       string            `json:"id,omitzero"`
	Question string            `json:"question" jsonschema:"what the decision model decides"`
	Evidence string            `json:"evidence,omitzero" jsonschema:"evidence shown to the decision model"`
	Routes   map[string]string `json:"routes" jsonschema:"named routes mapped to descriptions of when to choose each"`
}

func (s decideSettings) valid() error {
	if strings.TrimSpace(s.Question) == "" {
		return errors.New("question is required")
	}
	if len(s.Routes) < 2 {
		return errors.New("decide needs at least two routes")
	}
	for name, desc := range s.Routes {
		if strings.TrimSpace(name) == "" {
			return errors.New("route name must not be empty")
		}
		if strings.TrimSpace(desc) == "" {
			return fmt.Errorf("route %q needs a description", name)
		}
	}
	return nil
}

// runDecideQuestion asks the decider once and records its answer under the step,
// so a resumed run sees the same choice without asking the model again.
func runDecideQuestion(d Deps, rc *Context, name string, s decideSettings) (StepResult, error) {
	if d.Decider == nil {
		return StepResult{}, errors.New("no decision model is available to answer decide steps")
	}
	if err := s.valid(); err != nil {
		return StepResult{}, err
	}
	req := DecisionRequest{Question: s.Question, Evidence: s.Evidence, Routes: s.Routes}
	decision, err := rc.Step("decide:"+name, func(ctx context.Context, _ string) (Decision, error) {
		got, err := d.Decider.Decide(ctx, req)
		if err != nil {
			return Decision{}, err
		}
		if _, ok := s.Routes[got.Route]; !ok {
			return Decision{}, fmt.Errorf("the decider chose %q, which is not a route of the step", got.Route)
		}
		return got, nil
	})
	if err != nil {
		return StepResult{}, err
	}
	return StepResult{
		Summary: "decided " + decision.Route,
		Result: map[string]any{
			"route":         decision.Route,
			"confidence":    decision.Confidence,
			"probabilities": decision.Probabilities,
		},
	}, nil
}
