package judgement

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/samcharles93/ai-sdk/decide"

	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/confidence"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

// fakeDecisionSettings stands in for the organisation's decision model setting. Its
// decider sends one request through the transport it is given, as the real
// client does, with a credential in the header.
type fakeDecisionSettings struct {
	unset  bool
	server string
	answer decide.Response
}

func (f fakeDecisionSettings) DecisionModel(context.Context) (governance.Model, error) {
	if f.unset {
		return governance.Model{}, governance.ErrNoDecisionModel
	}
	return governance.Model{Model: "decision-1"}, nil
}

func (f fakeDecisionSettings) DecisionDecider(_ context.Context, transport http.RoundTripper) (governance.Decider, governance.Model, error) {
	if f.unset {
		return nil, governance.Model{}, governance.ErrNoDecisionModel
	}
	return func(ctx context.Context, req decide.Request) (decide.Response, error) {
		hr, err := http.NewRequestWithContext(ctx, http.MethodPost, f.server+"/systemone", strings.NewReader(req.Input))
		if err != nil {
			return decide.Response{}, err
		}
		hr.Header.Set("Authorization", "Bearer fake-test-credential") //nolint:gosec // a plainly fake value the test checks is never recorded
		resp, err := transport.RoundTrip(hr)
		if err != nil {
			return decide.Response{}, err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return decide.Response{}, errors.New("judge endpoint answered " + resp.Status)
		}
		return f.answer, nil
	}, governance.Model{Model: "decision-1"}, nil
}

// TestClassifierRecordsTheExchangeAndNoCredential guards the audit rule for judge
// calls: the decision keeps the body sent and the body returned, including for
// a call that failed, and never the credential that authenticated it.
func TestClassifierRecordsTheExchangeAndNoCredential(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr bool
	}{
		{"answered", http.StatusOK, false},
		{"endpoint failed", http.StatusBadGateway, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, `{"answers":"raw"}`)
			}))
			defer srv.Close()
			answer := decide.Response{Model: "decision-1-2026", Answers: []decide.Answer{
				{Name: "verdict", Type: decide.Choice, Confidence: 0.8, Choice: &decide.ChoiceAnswer{
					Choice:        decide.String("ok"),
					Probabilities: []decide.ChoiceProbability{{Value: decide.String("ok"), Probability: 0.8}},
				}},
			}}
			judge := NewClassifier(fakeDecisionSettings{server: srv.URL, answer: answer})
			questions := map[string]guard.Question{"verdict": guard.Choice("Is it fine?", map[string]string{"ok": "fine"})}

			res, err := judge.Classify(t.Context(), map[string]string{"action": "delete"}, questions)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Classify error = %v, want error %v", err, tt.wantErr)
			}
			if !strings.Contains(string(res.Request), "delete") || string(res.Response) != `{"answers":"raw"}` {
				t.Errorf("exchange = %q / %q, want the bodies sent and returned", res.Request, res.Response)
			}
			if res.HTTPStatus != tt.status || res.EndpointPath != "/systemone" {
				t.Errorf("status %d path %q, want %d /systemone", res.HTTPStatus, res.EndpointPath, tt.status)
			}
			for _, field := range [][]byte{res.Request, res.Response, []byte(res.EndpointPath), []byte(res.Model)} {
				if strings.Contains(string(field), "fake-test-credential") {
					t.Errorf("the record holds the credential: %q", field)
				}
			}
			if err == nil && res.Answers["verdict"].Choice != "ok" {
				t.Errorf("verdict = %+v, want choice ok", res.Answers["verdict"])
			}
		})
	}
}

// TestClassifierAnswersAreNeverSilence guards the guard verdict contract: with no
// decision model the call says so, and a response that leaves a question
// unanswered or refused is an error, never an empty answer a guard could read
// as a pass.
func TestClassifierAnswersAreNeverSilence(t *testing.T) {
	questions := map[string]guard.Question{"verdict": guard.Choice("Is it fine?", map[string]string{"ok": "fine"})}
	t.Run("no decision model", func(t *testing.T) {
		_, err := NewClassifier(fakeDecisionSettings{unset: true}).Classify(t.Context(), "state", questions)
		if !errors.Is(err, guard.ErrNoJudge) {
			t.Fatalf("error = %v, want guard.ErrNoJudge", err)
		}
	})
	for name, resp := range map[string]decide.Response{
		"missing answer": {},
		"refusal":        {Answers: []decide.Answer{{Name: "verdict", Type: decide.Refusal, Refusal: &decide.RefusalAnswer{}}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := answersOf(resp, questions); err == nil {
				t.Fatal("answersOf returned no error")
			}
		})
	}
}

// TestUnjudgedGuardStaysAdvisoryAndSaysSo guards the rule that a model-backed
// guard with no decision model records "not judged" and sets no ceiling, so the
// decision shows nothing was judged instead of passing the action.
func TestUnjudgedGuardStaysAdvisoryAndSaysSo(t *testing.T) {
	g := confidence.Guard{Model: NewClassifier(fakeDecisionSettings{unset: true}), Assets: guardPrompts{}}
	ctx := guard.WithReasoning(t.Context(), guard.Reasoning{
		Diagnosis: "the disk is full", Evidence: []guard.Evidence{{Source: "df", Text: "100% used"}},
	})
	v, err := g.Judge(ctx, Action{Connector: "host", Name: "delete-old-files"})
	if err != nil {
		t.Fatalf("Judge: %v", err)
	}
	if !g.Advisory() {
		t.Error("a guard with no decision model must be advisory")
	}
	if len(v.Findings) == 0 || !strings.HasPrefix(v.Findings[0].Text, "not judged") {
		t.Errorf("findings = %+v, want a not judged finding", v.Findings)
	}
}
