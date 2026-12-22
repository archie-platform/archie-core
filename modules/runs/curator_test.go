package runs

import (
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
	want := strings.NewReplacer(`\`, `\\`, "`", "\\`", "${", `\${`).Replace(strings.TrimSpace(prompts.CuratorPass()))
	if !strings.Contains(body, want) {
		t.Fatal("the review step's mission does not contain the curator pass prompt")
	}
}
