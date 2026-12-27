package runs

import (
	_ "embed" // the triage workflow document
	json "encoding/json/v2"
	"strings"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
)

// TriageWorkflow is the workflow that classifies a raised issue, labels it and
// routes it to the workflow that builds what it asks for.
const TriageWorkflow = "triage"

//go:embed workflows/triage.js
var triageDocument string

// TriageDocument defines the workflow that ships with the binary for triage:
// one read-only agent step decides whether an issue needs a code change and
// which workflow suits it, the labels and the verdict go back onto the issue
// through the GitHub connector, and issues that need a code change hand off to
// the chosen coding workflow. Its instructions are prompts.Triage, so the
// mission is reviewed as text rather than read out of code.
func TriageDocument() string {
	raw, _ := json.Marshal(strings.TrimSpace(prompts.Triage()))
	return strings.Replace(triageDocument, `"__TRIAGE_MISSION__"`, string(raw), 1)
}
