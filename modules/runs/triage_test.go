package runs

import (
	"slices"
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
)

// TestTriageDocumentParses guards the triage workflow the binary installs: the
// vocabulary must accept it, its mission must be the triage prompt, and a
// classifier's verdict must render the owner, repo, issue number and labels the
// GitHub connector acts on. A reference that stops rendering would label the
// wrong issue, or none.
func TestTriageDocumentParses(t *testing.T) {
	doc, err := ParseDocument(TriageDocument())
	if err != nil {
		t.Fatalf("parse the triage workflow: %v", err)
	}
	if len(doc.Steps) != 5 {
		t.Fatalf("steps = %d, want classify, label, tell, handoff and finish", len(doc.Steps))
	}
	var classify agentSettings
	if err := decodeSettings(doc.Steps[0].Settings, &classify); err != nil {
		t.Fatalf("read the classify step: %v", err)
	}
	if !strings.Contains(classify.Mission, strings.TrimSpace(prompts.Triage())) {
		t.Fatal("the classify step's mission is not the triage prompt")
	}

	values := scope(
		map[string]any{"repository": map[string]any{"owner": "acme", "repo": "app", "issue_number": 7, "title": "the cart is dropped"}},
		map[string]StepResult{"classify": {Result: map[string]any{
			"needs_code_change": true,
			"workflow":          "tdd",
			"labels":            []any{"bug", "checkout"},
			"reasons":           "Reachable with a test.",
		}}},
	)
	for _, want := range []struct{ step, name string }{
		{step: "label", name: "add_labels"},
		{step: "tell", name: "comment_issue"},
	} {
		step, ok := stepNamed(doc, want.step)
		if !ok {
			t.Fatalf("no step %q", want.step)
		}
		var s actionSettings
		if err := decodeSettings(renderSettings(step.Settings, values), &s); err != nil {
			t.Fatalf("%s: %v", want.step, err)
		}
		if s.Connector != "github" || s.Name != want.name {
			t.Errorf("%s runs %s %s, want github %s", want.step, s.Connector, s.Name, want.name)
		}
		if s.Input["owner"] != "acme" || s.Input["repo"] != "app" {
			t.Errorf("%s names %v/%v, want the repository the run holds", want.step, s.Input["owner"], s.Input["repo"])
		}
		if got := s.Input["number"]; got != 7 && got != "7" {
			t.Errorf("%s names issue %v, want 7", want.step, got)
		}
	}
	step, _ := stepNamed(doc, "label")
	var s actionSettings
	if err := decodeSettings(renderSettings(step.Settings, values), &s); err != nil {
		t.Fatal(err)
	}
	labels, _ := s.Input["labels"].([]any)
	if !slices.Equal(labels, []any{"bug", "checkout"}) {
		t.Errorf("labels = %v, want the classifier's own", s.Input["labels"])
	}
}

// stepNamed returns the step with id.
func stepNamed(doc Document, id string) (Step, bool) {
	i := slices.IndexFunc(doc.Steps, func(s Step) bool { return s.ID == id })
	if i < 0 {
		return Step{}, false
	}
	return doc.Steps[i], true
}
