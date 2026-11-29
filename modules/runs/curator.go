package runs

import (
	_ "embed" // the curator pass workflow document
	"strings"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
)

// CuratorWorkflow is the workflow a schedule starts to run the curator pass.
const CuratorWorkflow = "curator-pass"

//go:embed workflows/curator-pass.yaml
var curatorDocument string

// curatorMission marks where the pass's instructions go: on its own line, at
// the mission block's indentation.
const curatorMission = "MISSION"

// curatorIndent indents the pass's instructions to the mission block.
const curatorIndent = "        "

// CuratorDocument defines the workflow that ships with the binary for the
// curator pass: one read-only agent step that reviews what the organisation's
// systems show and reports what needs a person's attention. A schedule mapped
// to it is what makes it a pass, and its instructions are prompts.CuratorPass,
// so the pass is reviewed as text rather than read out of code.
func CuratorDocument() string {
	mission := strings.ReplaceAll(strings.TrimSpace(prompts.CuratorPass()), "\n", "\n"+curatorIndent)
	return strings.Replace(curatorDocument, curatorMission, mission, 1)
}
