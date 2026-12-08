package runs

import (
	_ "embed" // the triage workflow document
	"strings"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
)

// TriageWorkflow is the workflow that classifies a raised issue, labels it and
// routes it to the workflow that builds what it asks for.
const TriageWorkflow = "triage"

//go:embed workflows/triage.yaml
var triageDocument string

// triageMission marks where the classify step's instructions go: on its own
// line, at the mission block's indentation.
const triageMission = "MISSION"

// triageIndent indents the instructions to the mission block.
const triageIndent = "        "

// TriageDocument defines the workflow that ships with the binary for triage:
// one read-only agent step decides whether an issue needs a code change and
// which workflow suits it, the labels and the verdict go back onto the issue
// through the GitHub connector, and the run hands off when there is code to
// write. Its instructions are prompts.Triage, so the mission is reviewed as
// text rather than read out of code.
func TriageDocument() string {
	mission := strings.ReplaceAll(strings.TrimSpace(prompts.Triage()), "\n", "\n"+triageIndent)
	return strings.Replace(triageDocument, triageMission, mission, 1)
}
