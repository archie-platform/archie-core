package runs

import (
	_ "embed" // the curator pass workflow document
	json "encoding/json/v2"
	"strings"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
)

// CuratorWorkflow is the workflow a schedule starts to run the curator pass.
const CuratorWorkflow = "curator-pass"

//go:embed workflows/curator-pass.js
var curatorDocument string

// CuratorDocument defines the workflow that ships with the binary for the
// curator pass: one read-only agent step that reviews what the organisation's
// systems show and reports what needs a person's attention. A schedule mapped
// to it is what makes it a pass, and its instructions are prompts.CuratorPass,
// so the pass is reviewed as text rather than read out of code.
func CuratorDocument() string { return curatorDocumentWithPrompt() }

func curatorDocumentWithPrompt() string {
	raw, _ := json.Marshal(strings.TrimSpace(prompts.CuratorPass()))
	return strings.Replace(curatorDocument, `"__CURATOR_MISSION__"`, string(raw), 1)
}
