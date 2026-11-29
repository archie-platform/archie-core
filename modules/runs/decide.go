package runs

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/samcharles93/ai-sdk/decide"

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
	record := &exchange{base: http.DefaultTransport}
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
	out := record.decision(model.Model)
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

// maxExchangeBytes bounds the response body kept in the record.
const maxExchangeBytes = 4 << 20

// exchange records the last request and response body that passed through it.
// It never reads headers, so a credential is not recorded.
type exchange struct {
	base http.RoundTripper

	mu       sync.Mutex
	request  []byte
	response []byte
	path     string
	status   int
}

func (e *exchange) RoundTrip(req *http.Request) (*http.Response, error) {
	var sent []byte
	if req.Body != nil {
		body, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("read the decision request: %w", err)
		}
		sent = body
		req = req.Clone(req.Context())
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	}
	e.mu.Lock()
	e.request, e.path, e.response, e.status = sent, req.URL.Path, nil, 0
	e.mu.Unlock()

	resp, err := e.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxExchangeBytes+1))
	_ = resp.Body.Close()
	if readErr == nil && len(body) > maxExchangeBytes {
		readErr = fmt.Errorf("the decision response is larger than %d bytes", maxExchangeBytes)
	}
	e.mu.Lock()
	e.response, e.status = body, resp.StatusCode
	e.mu.Unlock()
	if readErr != nil {
		return nil, fmt.Errorf("read the decision response: %w", readErr)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

func (e *exchange) decision(model string) Decision {
	e.mu.Lock()
	defer e.mu.Unlock()
	return Decision{
		Source: DecisionSource, Model: model, Request: e.request, Response: e.response,
		EndpointPath: e.path, HTTPStatus: e.status,
	}
}

// renderText replaces the references in a string with their values in this run.
func renderText(text string, values map[string]any) string {
	return referencePattern.ReplaceAllStringFunc(text, func(token string) string {
		return stringify(lookupPath(values, referencePattern.FindStringSubmatch(token)[1]))
	})
}

// runDecide asks the decider once and runs the chosen route. The answer is
// recorded under the step, so a resumed run takes the same route without
// asking the model again, and the steps the route already finished replay from
// the journal.
func (d Deps) runDecide(rc *Context, p *progress, dc *DecideStep, name string, values map[string]any) (StepResult, error) {
	if d.Decider == nil {
		return StepResult{}, errors.New("no decision model is available to answer decide steps")
	}
	req := DecisionRequest{
		Question: renderText(dc.Question, values),
		Evidence: renderText(dc.Evidence, values),
		Routes:   make(map[string]string, len(dc.Routes)),
	}
	for route, r := range dc.Routes {
		req.Routes[route] = r.Description
	}
	decision, err := rc.Step("decide:"+name, func(ctx context.Context, _ string) (Decision, error) {
		got, err := d.Decider.Decide(ctx, req)
		if err != nil {
			return Decision{}, err
		}
		if _, ok := dc.Routes[got.Route]; !ok {
			return Decision{}, fmt.Errorf("the decider chose %q, which is not a route of the step", got.Route)
		}
		return got, nil
	})
	if err != nil {
		return StepResult{}, err
	}
	route := dc.Routes[decision.Route]
	if len(route.Steps) > 0 {
		if err := d.runBranch(rc, p, route.Steps, name, decision.Route); err != nil {
			return StepResult{}, fmt.Errorf("route %s: %w", decision.Route, err)
		}
	}
	return StepResult{
		Summary: "decided " + decision.Route,
		Result:  map[string]any{"route": decision.Route, "confidence": decision.Confidence},
	}, nil
}
