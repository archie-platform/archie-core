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

const decideDoc = `inputs: {event: {type: object}}
steps:
  - id: diagnose
    type: run.notify
    settings: {title: "disk full on {{ inputs.event.fields.host }}"}
  - id: verdict
    decide:
      question: "Is this worth acting on?"
      evidence: "{{ steps.diagnose.summary }}"
      routes:
        act:
          description: the diagnosis is clear and a fix is known
          steps:
            - {id: acted, type: run.notify, settings: {title: "acting on {{ steps.diagnose.summary }}"}}
        wait:
          description: the evidence is thin
          forward: true
  - {type: workflow.finish, settings: {detail: "route {{ steps.verdict.result.route }}"}}
`

// TestDecideStepRoutesAndReplays guards the decide step on the engine: the
// route the decider chose runs, a route that only moves forward runs nothing,
// the exchange with the model is recorded in the trail, and a resumed run takes
// the recorded route without asking the model again. Asking again could pick
// another route after the first one's steps had already run.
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
			doc, err := ParseDocument(decideDoc)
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

// TestSavingChecksDecideSteps guards the decide step's save-time contract: a
// document that leaves out what the model needs, reads what it cannot see, or
// names a route the engine can't run yet is refused when it is saved, so the
// model is never offered a route that would fail at run time.
func TestSavingChecksDecideSteps(t *testing.T) {
	const head = "inputs: {kind: {type: string}}\nsteps:\n  - id: first\n    type: run.notify\n"
	tests := []struct {
		name string
		step string
		want []string
	}{
		{
			name: "a decide step with a branch and a forward route is accepted",
			step: `  - id: pick
    decide:
      question: "{{ inputs.kind }}?"
      evidence: "{{ steps.first.summary }}"
      routes:
        a: {description: do it, steps: [{type: run.notify, settings: {title: "{{ steps.first.summary }}"}}]}
        b: {description: skip, forward: true}
`,
		},
		{
			name: "a decide step with no question, one route and no description is refused",
			step: `  - decide:
      routes:
        a: {forward: true}
`,
			want: []string{"a decide step needs a question", "needs at least two routes", "a route needs a description"},
		},
		{
			name: "a route is either forward or has steps",
			step: `  - decide:
      question: q
      routes:
        a: {description: d, forward: true, steps: [{type: run.notify}]}
        b: {description: d}
`,
			want: []string{`route "a" is either forward or has steps, not both`, `route "b" needs forward: true or steps`},
		},
		{
			name: "references to steps the decide step cannot see are refused",
			step: `  - decide:
      question: "{{ steps.late.summary }}"
      evidence: "{{ inputs.other }}"
      routes:
        a: {description: d, forward: true}
        b: {description: d, forward: true}
`,
			want: []string{`no earlier step has id "late"`, `the workflow declares no input "other"`},
		},
		{
			name: "a result field the decide step does not declare is refused",
			step: `  - id: pick
    decide:
      question: q
      routes:
        a: {description: d, forward: true}
        b: {description: d, forward: true}
  - {type: run.notify, settings: {title: "{{ steps.pick.result.score }}"}}
`,
			want: []string{`step "pick"'s result has no field "score"`},
		},
		{
			name: "routes the engine cannot run yet are refused",
			step: `  - decide:
      question: q
      routes:
        a: {description: d, back: first}
        b: {description: d, parallel: {x: []}}
        c: {description: d, fan_out: {agents: 3}}
        d: {description: d, plan: true}
`,
			want: []string{
				"returning to an earlier step is not supported yet",
				"parallel branches are not supported yet",
				"fanning out to several agents is not supported yet",
				"routing to planning is not supported yet",
			},
		},
		{
			name: "a step in a route is checked like any step",
			step: `  - decide:
      question: q
      routes:
        a: {description: d, steps: [{type: nonsense}]}
        b: {description: d, forward: true}
`,
			want: []string{`unknown type "nonsense"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseDocument(head + tt.step)
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatalf("ParseDocument: %v", err)
				}
				return
			}
			var invalid *InvalidError
			if !errors.As(err, &invalid) {
				t.Fatalf("ParseDocument error = %v, want the problems %q", err, tt.want)
			}
			for _, want := range tt.want {
				found := slices.ContainsFunc(invalid.Problems, func(p Problem) bool { return strings.Contains(p.String(), want) })
				if !found {
					t.Errorf("problems = %v, want one containing %q", invalid.Problems, want)
				}
			}
		})
	}
}
