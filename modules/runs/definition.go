package runs

import (
	"bytes"
	"context"
	_ "embed" // the starter workflow documents
	stdjson "encoding/json"
	json "encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/evanw/esbuild/pkg/api"
	"github.com/samcharles93/ai-sdk/codemode"
)

//go:embed workflows/investigate.js
var investigateDocument string

// InvestigateDocument defines the default workflow for investigating an event,
// requesting approval for proposed actions and reporting the findings.
func InvestigateDocument() string { return investigateDocument }

// Document defines a workflow's interface, declared capability uses, and
// compiled JS handler.
type Document struct {
	Description string `json:"description,omitzero"`
	Interface
	Uses       Uses   `json:"uses,omitzero"`
	Source     string `json:"-"`
	CompiledJS string `json:"-"`
}

// Problem describes a validation issue at a field path.
type Problem struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (p Problem) String() string { return p.Path + ": " + p.Message }

// InvalidError contains the problems found during workflow validation.
type InvalidError struct {
	Problems []Problem `json:"problems"`
}

func (e *InvalidError) Error() string {
	parts := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		parts[i] = p.String()
	}
	return "invalid workflow: " + strings.Join(parts, "; ")
}

var parseSandboxConfig = codemode.Config{
	Timeout:     5 * time.Second,
	MaxCalls:    0,
	MemoryBytes: 8 << 20,
	Executions:  4,
}

const parsePrelude = `let __wf_count = 0;
let __wf_spec;
globalThis.workflow = (spec, fn) => {
  __wf_count++;
  if (__wf_count > 1) throw new Error("workflow() must be called once");
  if (!spec || typeof spec !== "object" || Array.isArray(spec)) {
    throw new Error("workflow() first argument must be a spec object");
  }
  if (typeof fn !== "function") {
    throw new Error("workflow() second argument must be an async handler function");
  }
  __wf_spec = spec;
};
`

const parseTrailer = `
if (__wf_count === 0) throw new Error("script must call workflow(spec, fn)");
return __wf_spec;
`

// ParseDocument strips TypeScript, evaluates the top-level workflow(spec, fn)
// registration without running the handler, and validates the interface and
// capability manifest.
func ParseDocument(ctx context.Context, body string) (Document, error) {
	if strings.TrimSpace(body) == "" {
		return Document{}, &InvalidError{Problems: []Problem{{Path: "script", Message: "a workflow needs a script"}}}
	}
	tr := api.Transform(body, api.TransformOptions{
		Loader: api.LoaderTS,
		Target: api.ES2022,
		Format: api.FormatDefault,
	})
	if len(tr.Errors) > 0 {
		return Document{}, &InvalidError{Problems: esbuildProblems(tr.Errors)}
	}
	compiled := string(tr.Code)
	res, err := codemode.New(nil, parseSandboxConfig).Execute(
		ctx,
		parsePrelude+compiled+parseTrailer,
		codemode.ExecOptions{},
	)
	if err != nil {
		return Document{}, &InvalidError{Problems: []Problem{{Path: "script", Message: err.Error()}}}
	}
	if !res.OK {
		msg := "invalid workflow script"
		if res.Error != nil && res.Error.Message != "" {
			msg = res.Error.Message
		}
		return Document{}, &InvalidError{Problems: []Problem{{Path: "script", Message: msg}}}
	}
	doc, err := decodeWorkflowSpec(res.Value)
	if err != nil {
		return Document{}, err
	}
	problems := slices.Concat(doc.problems(), doc.Uses.problems())
	if len(doc.Uses.Repo) > 0 && doc.mode() == RepositoryNone {
		problems = append(problems, Problem{Path: "uses.repo", Message: "repository operations cannot be declared when repository is none"})
	}
	if len(problems) > 0 {
		return Document{}, &InvalidError{Problems: problems}
	}
	doc.Source = body
	doc.CompiledJS = compiled
	return doc, nil
}

func decodeWorkflowSpec(v any) (Document, error) {
	raw, err := stdjson.Marshal(v)
	if err != nil {
		return Document{}, &InvalidError{Problems: []Problem{{Path: "spec", Message: fmt.Sprintf("encode workflow spec: %v", err)}}}
	}
	var doc Document
	if err := json.Unmarshal(raw, &doc, json.RejectUnknownMembers(true)); err != nil {
		return Document{}, &InvalidError{Problems: []Problem{{Path: "spec", Message: err.Error()}}}
	}
	return doc, nil
}

func esbuildProblems(errs []api.Message) []Problem {
	out := make([]Problem, 0, len(errs))
	for _, e := range errs {
		path := "script"
		if e.Location != nil && e.Location.Line > 0 {
			path = fmt.Sprintf("line %d", e.Location.Line)
		}
		out = append(out, Problem{Path: path, Message: e.Text})
	}
	return out
}

// Describe returns a plain-language summary of the workflow's purpose and
// declared capabilities.
func (d Document) Describe() []string {
	var out []string
	if desc := strings.TrimSpace(d.Description); desc != "" {
		out = append(out, desc)
	}
	if len(d.Uses.Agents) > 0 || len(d.Uses.ReadOnlyAgents) > 0 {
		out = append(out, "Runs an agent")
	}
	if d.Uses.Sandbox {
		out = append(out, "Runs sandboxed agents")
	}
	for _, a := range d.Uses.Actions {
		conn, name, _ := strings.Cut(a, ":")
		out = append(out, fmt.Sprintf("Runs %s %s", conn, name))
	}
	for _, ch := range d.Uses.Channels {
		out = append(out, "Sends messages on "+ch)
	}
	for _, wf := range d.Uses.Workflows {
		out = append(out, "Calls workflow "+wf)
	}
	if d.Uses.Decide {
		out = append(out, "Routes via decision model")
	}
	if d.Uses.Proposals {
		out = append(out, "Runs approved proposal actions")
	}
	for _, op := range d.Uses.Repo {
		switch op {
		case repoOpPrepare:
			out = append(out, "Prepares the repository workspace")
		case repoOpGate:
			out = append(out, "Runs the repository quality gate")
		case repoOpCommit:
			out = append(out, "Commits repository changes")
		case repoOpOpenPR:
			out = append(out, "Opens a pull request")
		}
	}
	return out
}

// Connectors returns the sorted distinct connector and channel names declared
// in uses.
func (d Document) Connectors() []string {
	return d.Uses.connectors()
}

// WorkflowTargets returns the workflow names declared in uses.workflows.
func (d Document) WorkflowTargets() []string {
	out := make([]string, 0, len(d.Uses.Workflows))
	for _, w := range d.Uses.Workflows {
		if trimmed := strings.TrimSpace(w); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// normalise ignores line-ending differences and surrounding whitespace when
// comparing workflow documents.
func normalise(body string) string {
	return string(bytes.TrimSpace([]byte(strings.ReplaceAll(body, "\r\n", "\n"))))
}
