// Package prompts holds every instruction the binary sends to a model, one
// file each, so a prompt is reviewed as text rather than read out of code.
package prompts

import (
	"embed"
	"strings"
	"text/template"
	"time"
)

//go:embed guards/*.json
var guardFiles embed.FS

// Guard returns the questions a compiled guard asks the judge model, as the
// named JSON file under guards/.
func Guard(name string) ([]byte, error) { return guardFiles.ReadFile("guards/" + name + ".json") }

//go:embed agent.md
var agent string

//go:embed sandbox_agent.md
var sandboxAgent string

//go:embed sandbox_agent_task.md
var sandboxAgentTask string

//go:embed follow_through.md
var followThrough string

//go:embed record_cause.md
var recordCause string

//go:embed model-probe.md
var modelProbe string

//go:embed curator_pass.md
var curatorPass string

//go:embed triage.md
var triage string

//go:embed feasibility_assess.md
var feasibilityAssess string

//go:embed feasibility_prd.md
var feasibilityPRD string

//go:embed tdd_analyse.md
var tddAnalyse string

//go:embed tdd_repro.md
var tddRepro string

//go:embed tdd_fix.md
var tddFix string

//go:embed implement_plan.md
var implementPlan string

//go:embed implement_build.md
var implementBuild string

//go:embed first_run_drafting.md
var firstRunDrafting string

// FirstRunDrafting is the system prompt of the call that picks which starter
// controls and workflows suit what an organisation has connected.
func FirstRunDrafting() string { return firstRunDrafting }

//go:embed decider.md
var decider string

// Decider is the system prompt of a decide step. It tells the decision model to
// choose one of the workflow's routes and answer as JSON.
func Decider() string { return decider }

// FollowThrough is added to an agent's prompt when it described an action it
// didn't call.
func FollowThrough() string { return followThrough }

// Agent is how every agent step of a workflow works. The workflow's
// instructions and the step's mission follow it.
func Agent() string { return agent }

// SandboxAgent is how a sandboxed agent step works. The workflow's
// instructions and the step's mission follow it.
func SandboxAgent() string { return sandboxAgent }

// SandboxAgentTask is the user message a sandboxed agent starts from.
func SandboxAgentTask() string { return sandboxAgentTask }

// RecordCause is the system prompt of the turn that files an investigation's
// cause in Archie's memory.
func RecordCause() string { return recordCause }

// ModelProbe is the one question a saved model is tested with, so the operator
// learns the endpoint, model and key work before relying on them.
func ModelProbe() string { return modelProbe }

// CuratorPass is the mission of the curator pass workflow: what a scheduled
// pass reviews and what it reports, when no person asked for it.
func CuratorPass() string { return curatorPass }

// Triage is the mission of the triage workflow: whether a raised issue needs a
// code change, which workflow builds it, and the labels that report the verdict
// on the issue itself.
func Triage() string { return triage }

// FeasibilityAssess is the mission of feasibility's assessment step.
func FeasibilityAssess() string { return feasibilityAssess }

// FeasibilityPRD is the mission of feasibility's PRD authoring step.
func FeasibilityPRD() string { return feasibilityPRD }

// TDDAnalyse is the mission of tdd's read-only analysis step.
func TDDAnalyse() string { return tddAnalyse }

// TDDRepro is the mission of tdd's failing-test reproduction step.
func TDDRepro() string { return tddRepro }

// TDDFix is the mission of tdd's bug-fixing step.
func TDDFix() string { return tddFix }

// ImplementPlan is the mission of implement's read-only planning step.
func ImplementPlan() string { return implementPlan }

// ImplementBuild is the mission of implement's implementation step.
func ImplementBuild() string { return implementBuild }

//go:embed chat_system.tmpl
var chatSystem string

//go:embed soul.md
var soul string

//go:embed product_guide.md
var productGuide string

//go:embed session_title.md
var sessionTitle string

var chatTemplate = template.Must(template.New("chat").Funcs(template.FuncMap{"xml": EscapeXML}).Parse(chatSystem))

// EscapeXML replaces the bytes that would be read as markup inside a
// trust="data" block.
var EscapeXML = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace

// ChatTool is one tool as the chat prompt lists it.
type ChatTool struct {
	Name        string
	Description string
}

// ChatContext is what a chat turn's system prompt is filled from.
type ChatContext struct {
	Tools     []ChatTool
	Channel   string
	Page      string
	Model     string
	SessionID string
	Memory    string
	// Instructions are the organisation's standing instructions.
	Instructions string
	Now          time.Time
}

// ChatSystem is the chat agent's system prompt: its soul, the core rules, the
// product guide, its tools, what it remembers and where it is asked from.
func ChatSystem(c ChatContext) string {
	data := struct {
		ChatContext
		Soul, Date, ProductGuide string
	}{c, soul, c.Now.Format("2006-01-02"), productGuide}
	var b strings.Builder
	if err := chatTemplate.Execute(&b, data); err != nil {
		panic("prompts: render chat system: " + err.Error())
	}
	return strings.TrimSpace(b.String())
}

// SessionTitle instructs the model to title a conversation.
func SessionTitle() string { return sessionTitle }
