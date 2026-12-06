package judgement

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/policy"
	"github.com/archie-platform/archie-core/modules/judgement/internal/store"
)

type memoryPolicies struct{ sets map[string][]store.PolicySet }

func (m *memoryPolicies) Policy(_ context.Context, _, kind string, _ int) (store.PolicySet, error) {
	v := m.sets[kind]
	if len(v) == 0 {
		return store.PolicySet{}, store.ErrNoPolicySet
	}
	return v[len(v)-1], nil
}

func (m *memoryPolicies) PolicyVersions(context.Context, string, string) ([]store.PolicySet, error) {
	return nil, nil
}

func (m *memoryPolicies) AddPolicy(_ context.Context, p store.PolicySet) (store.PolicySet, error) {
	p.Version = len(m.sets[p.Kind]) + 1
	m.sets[p.Kind] = append(m.sets[p.Kind], p)
	return p, nil
}

// TestStarterPoliciesDecide guards the policy layer (spec section 5 rule 1,
// R25): a hard rule refuses before any guard runs and a refusal names the
// policy; the unknown-impact change-request rule flags a held action for a
// change request, and only a held one.
func TestStarterPoliciesDecide(t *testing.T) {
	prod := connectors.Target{Kind: "host", ID: "h1", Environment: "production"}
	tests := []struct {
		name        string
		target      connectors.Target
		effect      connectors.Effect
		guard       fixedGuard
		wantRefused string
		wantRule    string
		wantLevel   Level
	}{
		{
			name: "irreversible in production is refused before any guard", target: prod,
			effect: connectors.Effect{Reversibility: connectors.Irreversible}, guard: fixedGuard{name: "g", ceiling: ActQuietly},
			wantRefused: "no-irreversible-in-production", wantLevel: Never,
		},
		{
			name: "irreversible in staging is judged", target: connectors.Target{Kind: "host", ID: "h1", Environment: "staging"},
			effect: connectors.Effect{Reversibility: connectors.Irreversible}, guard: fixedGuard{name: "g", ceiling: ProposeAndWait},
			wantLevel: ProposeAndWait,
		},
		{
			name: "unknown impact held goes through a change request", target: prod,
			effect: connectors.Effect{}, guard: fixedGuard{name: "g", err: errors.New("no evidence")},
			wantRule: "unknown-impact", wantLevel: ProposeAndWait,
		},
		{
			name: "known impact held needs no change request", target: prod,
			effect: connectors.Effect{Reversibility: connectors.Recoverable}, guard: fixedGuard{name: "g", ceiling: ProposeAndWait},
			wantLevel: ProposeAndWait,
		},
		{
			name: "unknown impact that acts quietly needs no change request", target: prod,
			effect: connectors.Effect{}, guard: fixedGuard{name: "g", ceiling: ActQuietly},
			wantLevel: ActQuietly,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			tt.guard.calls = &calls
			p := &Policies{store: &memoryPolicies{sets: map[string][]store.PolicySet{}}, log: slog.New(slog.DiscardHandler)}
			m := &Module{rules: []HardRule{p}, changeRules: p, guards: []Guard{tt.guard}}
			a := Action{Connector: "ssh", Name: "rm", Input: jsontext.Value(`{"path":"/data"}`), Target: tt.target, Effect: tt.effect}
			d := m.decide(withRun(t.Context(), RunContext{Workflow: "cleanup"}), a)
			if d.Level != tt.wantLevel || d.RefusedBy != tt.wantRefused || d.ChangeRequestRule != tt.wantRule || d.ChangeRequest != (tt.wantRule != "") {
				t.Fatalf("decision = level %s, refused by %q, change request %v by %q; want %s, %q, rule %q",
					d.Level, d.RefusedBy, d.ChangeRequest, d.ChangeRequestRule, tt.wantLevel, tt.wantRefused, tt.wantRule)
			}
			if tt.wantRefused != "" && calls.Load() != 0 {
				t.Fatalf("a guard ran %d times before the hard rule refused", calls.Load())
			}
		})
	}
}

// TestPlainLanguageRulesAreTheSetInForce guards the source of the policy
// guard's rules (R25): the rules are the plain-language policy set in force, one
// per line, a dry run may overlay more of them, and a set too long to judge is
// refused where it is written rather than silently truncated.
func TestPlainLanguageRulesAreTheSetInForce(t *testing.T) {
	newPolicies := func() *Policies {
		return &Policies{orgID: "org", store: &memoryPolicies{sets: map[string][]store.PolicySet{}}, log: slog.New(slog.DiscardHandler)}
	}

	t.Run("nothing written yet is no rules", func(t *testing.T) {
		rules, err := newPolicies().Rules(t.Context())
		if err != nil {
			t.Fatalf("Rules: %v", err)
		}
		if len(rules) != 0 {
			t.Fatalf("rules = %q, want none", rules)
		}
	})

	t.Run("one rule per line, blank lines dropped", func(t *testing.T) {
		p := newPolicies()
		if _, err := p.Put(t.Context(), KindBasic, "Never touch production without an approval.\n\nA repository push needs a green CI run.\n", "sam"); err != nil {
			t.Fatalf("Put: %v", err)
		}
		rules, err := p.Rules(t.Context())
		if err != nil {
			t.Fatalf("Rules: %v", err)
		}
		want := []string{"Never touch production without an approval.", "A repository push needs a green CI run."}
		if len(rules) != len(want) || rules[0] != want[0] || rules[1] != want[1] {
			t.Fatalf("rules = %q, want %q", rules, want)
		}
	})

	t.Run("a dry run judges the rules it overlays", func(t *testing.T) {
		p := newPolicies()
		if _, err := p.Put(t.Context(), KindBasic, "Never touch production without an approval.", "sam"); err != nil {
			t.Fatalf("Put: %v", err)
		}
		ctx := withRun(t.Context(), RunContext{Overlay: &PolicyOverlay{Kind: KindBasic, Body: "Never push to main directly."}})
		rules, err := p.Rules(ctx)
		if err != nil {
			t.Fatalf("Rules: %v", err)
		}
		if len(rules) != 2 || rules[1] != "Never push to main directly." {
			t.Fatalf("rules = %q, want the overlay appended", rules)
		}
	})

	t.Run("a set longer than the judge can read is refused", func(t *testing.T) {
		p := newPolicies()
		body := strings.Repeat("Never touch production without an approval.\n", policy.MaxRules+1)
		if _, err := p.Put(t.Context(), KindBasic, body, "sam"); !errors.Is(err, ErrInvalidPolicy) {
			t.Fatalf("Put over the cap = %v, want ErrInvalidPolicy", err)
		}
	})
}

// stubJudge answers every guard's questions the same way, so a guard's own
// reading of the answer is what a test observes.
type stubJudge struct{ answers map[string]guard.Answer }

func (s stubJudge) Model() string { return "stub-judge" }

func (s stubJudge) Classify(context.Context, any, map[string]guard.Question) (guard.Classification, error) {
	return guard.Classification{ID: "call-1", Model: "stub-judge", Answers: s.answers}, nil
}

// TestPolicyGuardNamesTheRuleItRestsOn guards what #188 asks of a verdict: an
// organisation writes plain-language policy once, and the guard's verdict says
// which rule the action broke.
func TestPolicyGuardNamesTheRuleItRestsOn(t *testing.T) {
	p := &Policies{orgID: "org", store: &memoryPolicies{sets: map[string][]store.PolicySet{}}, log: slog.New(slog.DiscardHandler)}
	if _, err := p.Put(t.Context(), KindBasic, "Never touch production without an approval.\nA repository push needs a green CI run.", "sam"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	guards := CompiledGuards(Lookups{Policy: p, Judge: stubJudge{answers: map[string]guard.Answer{
		"verdict": {Choice: "violates", Confidence: 0.95},
		"rule":    {Choice: "rule 1", Confidence: 0.95},
	}}})
	var seen bool
	for _, g := range guards {
		if g.Name() != "policy" {
			continue
		}
		seen = true
		v, err := g.Judge(t.Context(), Action{
			Connector: "ssh", Name: "rm", Input: jsontext.Value(`{"path":"/data"}`),
			Target: connectors.Target{Kind: "host", ID: "h1", Environment: "production"},
		})
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if v.Ceiling != ProposeAndWait {
			t.Fatalf("ceiling = %v, want propose and wait", v.Ceiling)
		}
		if len(v.Findings) == 0 || v.Findings[0].Evidence != "rule: Never touch production without an approval." {
			t.Fatalf("findings = %+v, want the rule it rests on", v.Findings)
		}
	}
	if !seen {
		t.Fatal("no policy guard was compiled")
	}
}

// TestUnwrittenBasicPolicyReadsEmpty guards the editor's first run: the basic
// policy is written by the organisation alone, so before it is written the read
// answers an empty set rather than a not-found the dashboard would show as a
// failure, and nothing is stored on the way.
func TestUnwrittenBasicPolicyReadsEmpty(t *testing.T) {
	sets := &memoryPolicies{sets: map[string][]store.PolicySet{}}
	p := &Policies{orgID: "org", store: sets, log: slog.New(slog.DiscardHandler)}
	view, err := p.View(t.Context(), KindBasic, 0)
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	if view.Body != "" || view.Version != 0 || len(view.Versions) != 0 {
		t.Fatalf("view = %+v, want an empty set", view)
	}
	if len(sets.sets[KindBasic]) != 0 {
		t.Fatalf("reading an unwritten set stored %d versions", len(sets.sets[KindBasic]))
	}
	if _, err := p.View(t.Context(), KindBasic, 1); !errors.Is(err, store.ErrNoPolicySet) {
		t.Fatalf("View of a version that was never written = %v, want ErrNoPolicySet", err)
	}
}
