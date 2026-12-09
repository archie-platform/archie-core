package runs

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// scriptedDecider answers each question with the next route it holds and
// records what it was asked and how often.
type scriptedDecider struct {
	routes []string
	asked  []DecisionRequest
	err    error
}

func (d *scriptedDecider) Decide(_ context.Context, req DecisionRequest) (Decision, error) {
	d.asked = append(d.asked, req)
	if d.err != nil {
		return Decision{}, d.err
	}
	route := d.routes[min(len(d.asked), len(d.routes))-1]
	return Decision{
		Source: DecisionSource, Route: route, Confidence: 0.9, Model: "fake",
		Request: jsontext.Value(`{"model":"fake"}`), Response: jsontext.Value(`{"content":"fake"}`),
	}, nil
}

const decideDoc = `workflow({
  inputs: { event: { type: "object" } },
  repository: "none",
  uses: { decide: true },
}, async (inputs) => {
  const diag = await tools.notify({
    id: "diagnose",
    title: "disk full on " + inputs.event.fields.host,
  });
  const verdict = await tools.decide({
    id: "verdict",
    question: "Is this worth acting on?",
    evidence: diag.summary,
    routes: {
      act: "the diagnosis is clear and a fix is known",
      wait: "the evidence is thin",
    },
  });
  if (verdict.route === "act") {
    await tools.notify({
      id: "acted",
      title: "acting on " + diag.summary,
    });
  }
  await tools.finish({ detail: "route " + verdict.route });
});`

// TestDecideStepRoutesAndReplays guards the decide primitive on the engine:
// the route the decider chose runs, another route moves on, the exchange with
// the model is recorded in the trail, and a resumed run takes the recorded
// route without asking the model again.
func TestDecideStepRoutesAndReplays(t *testing.T) {
	input := jsontext.Value(`{"event":{"fields":{"host":"web-1"}}}`)
	tests := []struct {
		name       string
		route      string
		decideErr  error
		wantNotice string
		wantDetail string
		wantState  string
	}{
		{name: "a branch route runs its steps", route: "act", wantNotice: "acting on disk full on web-1", wantDetail: "route act"},
		{name: "a forward route runs nothing and the run goes on", route: "wait", wantDetail: "route wait"},
		{name: "an invented route parks the run", route: "escalate", wantState: store.StateParked, wantDetail: `chose "escalate"`},
		{name: "a decider that fails parks the run", decideErr: errors.New("model unreachable"), wantState: store.StateParked, wantDetail: "model unreachable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc, err := ParseDocument(t.Context(), decideDoc)
			if err != nil {
				t.Fatalf("ParseDocument: %v", err)
			}
			decider := &scriptedDecider{routes: []string{tt.route}, err: tt.decideErr}
			told := &notices{}
			deps := Deps{Settings: onePersonPath{}, Toolbox: anyBox{}, Judge: &actionJudge{}, Approver: &askCounter{}, Notifier: told, Decider: decider}
			wf := deps.Compile(doc)
			work := &callWork{}
			run := store.Run{ID: uuid.New()}
			rc := newContext(t.Context(), work, run, uuid.New(), nil)
			if _, err := wf(rc, input); err != nil {
				t.Fatalf("run error = %v", err)
			}
			wantState := tt.wantState
			if wantState == "" {
				wantState = store.StateSucceeded
			}
			if rc.ending == nil || rc.ending.State != wantState || !strings.Contains(rc.ending.Detail, tt.wantDetail) {
				t.Fatalf("ending = %+v, want %s with detail containing %q", rc.ending, wantState, tt.wantDetail)
			}
			if len(decider.asked) != 1 {
				t.Fatalf("decider asked %d times, want 1", len(decider.asked))
			}
			asked := decider.asked[0]
			if asked.Evidence != "disk full on web-1" || asked.Routes["wait"] != "the evidence is thin" || len(asked.Routes) != 2 {
				t.Fatalf("decider was asked %+v", asked)
			}
			var notes []string
			for _, n := range told.sent {
				notes = append(notes, n.Title)
			}
			if tt.wantNotice != "" && !slices.Contains(notes, tt.wantNotice) {
				t.Fatalf("notices = %q, want one titled %q", notes, tt.wantNotice)
			}
			if wantState != store.StateSucceeded {
				return
			}
			recorded := recordedDecision(t, work.steps)
			if recorded.Route != tt.route || recorded.Source != DecisionSource || len(recorded.Request) == 0 || len(recorded.Response) == 0 {
				t.Fatalf("recorded decision = %+v, want the %s route with the model's request and response", recorded, tt.route)
			}

			// The run restarts with a decider that would choose differently.
			other := &scriptedDecider{routes: []string{"never"}}
			deps.Decider = other
			after := &notices{}
			deps.Notifier = after
			rc = newContext(t.Context(), work, run, uuid.New(), slices.Clone(work.steps))
			if _, err := deps.Compile(doc)(rc, input); err != nil {
				t.Fatalf("resumed run error = %v", err)
			}
			if len(other.asked) != 0 {
				t.Fatalf("the resumed run asked the decider %d times, want 0", len(other.asked))
			}
			if rc.ending == nil || !strings.Contains(rc.ending.Detail, tt.wantDetail) {
				t.Fatalf("resumed ending = %+v, want detail containing %q", rc.ending, tt.wantDetail)
			}
			if len(after.sent) != 0 {
				t.Fatalf("the resumed run sent %d notices again", len(after.sent))
			}
		})
	}
}

func recordedDecision(t *testing.T, steps []store.Step) Decision {
	t.Helper()
	for _, s := range steps {
		if strings.HasPrefix(s.Name, "decide:") {
			var d Decision
			if err := json.Unmarshal(s.Output, &d); err != nil {
				t.Fatal(err)
			}
			return d
		}
	}
	t.Fatal("no decision was recorded")
	return Decision{}
}
