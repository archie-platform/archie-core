package runs

import (
	_ "embed" // the shipped coding workflow documents
	json "encoding/json/v2"
	"strings"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
)

// The coding workflows that ship with the binary and serve as triage's targets.
const (
	ImplementWorkflow   = "implement"
	TDDWorkflow         = "tdd"
	FeasibilityWorkflow = "feasibility"
)

//go:embed workflows/implement.js
var implementDocument string

//go:embed workflows/tdd.js
var tddDocument string

//go:embed workflows/feasibility.js
var feasibilityDocument string

func embedPrompt(doc, placeholder, text string) string {
	raw, _ := json.Marshal(strings.TrimSpace(text))
	return strings.ReplaceAll(doc, `"`+placeholder+`"`, string(raw))
}

// ImplementDocument defines the shipped workflow that plans, implements, gates,
// commits, and opens a pull request for a well-understood repository change.
func ImplementDocument() string {
	doc := embedPrompt(implementDocument, "__IMPLEMENT_PLAN_MISSION__", prompts.ImplementPlan())
	return embedPrompt(doc, "__IMPLEMENT_BUILD_MISSION__", prompts.ImplementBuild())
}

// TDDDocument defines the shipped workflow that reproduces a bug with a failing
// test, fixes it without editing test files, gates, commits, and opens a pull
// request.
func TDDDocument() string {
	doc := embedPrompt(tddDocument, "__TDD_ANALYSE_MISSION__", prompts.TDDAnalyse())
	doc = embedPrompt(doc, "__TDD_REPRO_MISSION__", prompts.TDDRepro())
	return embedPrompt(doc, "__TDD_FIX_MISSION__", prompts.TDDFix())
}

// FeasibilityDocument defines the shipped workflow that evaluates a feature
// request, closes non-fits, or writes a design document for operator approval
// before handing off to implement.
func FeasibilityDocument() string {
	doc := embedPrompt(feasibilityDocument, "__FEASIBILITY_ASSESS_MISSION__", prompts.FeasibilityAssess())
	return embedPrompt(doc, "__FEASIBILITY_PRD_MISSION__", prompts.FeasibilityPRD())
}
