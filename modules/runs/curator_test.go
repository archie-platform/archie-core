package runs

import (
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
)

// TestCuratorDocumentParses guards the curator pass workflow the binary
// installs: a document the vocabulary refuses fails the boot that installs it,
// and a mission the prompt never reached turns the pass into a one-word
// instruction.
func TestCuratorDocumentParses(t *testing.T) {
	doc, err := ParseDocument(CuratorDocument())
	if err != nil {
		t.Fatalf("parse the curator pass workflow: %v", err)
	}
	if len(doc.Steps) != 1 {
		t.Fatalf("steps = %d, want the one review step", len(doc.Steps))
	}
	var settings agentSettings
	if err := decodeSettings(doc.Steps[0].Settings, &settings); err != nil {
		t.Fatalf("read the step's settings: %v", err)
	}
	if !strings.Contains(settings.Mission, strings.TrimSpace(prompts.CuratorPass())) {
		t.Fatal("the review step's mission is not the curator pass prompt")
	}
}
