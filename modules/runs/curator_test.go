package runs

import (
	json "encoding/json/v2"
	"slices"
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
)

// TestCuratorDocumentParses guards the curator pass workflow the binary
// installs: a document the parser refuses fails the boot that installs it, and a
// mission the prompt never reached turns the pass into a one-word instruction.
func TestCuratorDocumentParses(t *testing.T) {
	body := CuratorDocument()
	doc, err := ParseDocument(t.Context(), body)
	if err != nil {
		t.Fatalf("parse the curator pass workflow: %v", err)
	}
	if !slices.Equal(doc.Uses.ReadOnlyAgents, []string{"default"}) || doc.Repository != RepositoryNone {
		t.Fatalf("uses = %+v, repository = %q, want read_only_agents=[default] and repository=none", doc.Uses, doc.Repository)
	}
	wantLiteral, err := json.Marshal(strings.TrimSpace(prompts.CuratorPass()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, string(wantLiteral)) {
		t.Fatal("the review step's mission does not contain the curator pass prompt")
	}
}
