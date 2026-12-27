package runs

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
)

// RepositoryMode says whether a workflow works on a repository.
type RepositoryMode string

const (
	// RepositoryRequired gives the run a worktree of a repository. It is the
	// default, so a workflow that declares none keeps working on one.
	RepositoryRequired RepositoryMode = "required"
	// RepositoryOptional runs with a worktree when the run names a repository,
	// and without one when it doesn't.
	RepositoryOptional RepositoryMode = "optional"
	// RepositoryNone runs with no repository.
	RepositoryNone RepositoryMode = "none"
)

// InputSpec declares one workflow input.
type InputSpec struct {
	Type     string `json:"type"`
	Required bool   `json:"required,omitzero"`
}

// OutputSpec declares one workflow output, in the input type vocabulary.
type OutputSpec struct {
	Type     string `json:"type"`
	Required bool   `json:"required,omitzero"`
}

// Interface is what a workflow declares to whatever starts it: the inputs it
// takes, whether it works on a repository, who it acts as, and the
// instructions every agent step of a run follows.
type Interface struct {
	Inputs     map[string]InputSpec  `json:"inputs,omitzero"`
	Outputs    map[string]OutputSpec `json:"outputs,omitzero"`
	Repository RepositoryMode        `json:"repository,omitzero"`
	// Profile names the agent profile a run's sandbox is built from.
	Profile string `json:"profile,omitzero"`
	// Identity names the identity every run of this workflow acts as,
	// whatever started it.
	Identity string `json:"identity,omitzero"`
	// Instructions are the workflow's layer of the instructions every agent
	// step of a run follows.
	Instructions string `json:"instructions,omitzero"`
}

// Uses declares the capabilities a workflow script may invoke at runtime. Both
// save-time validation (connector checks, R57 action-class ceiling, workflow
// call pinning, model policy) and runtime enforcement read it.
type Uses struct {
	Agents         []string `json:"agents,omitzero"`
	ReadOnlyAgents []string `json:"read_only_agents,omitzero"`
	Actions        []string `json:"actions,omitzero"`
	Channels       []string `json:"channels,omitzero"`
	Workflows      []string `json:"workflows,omitzero"`
	Repo           []string `json:"repo,omitzero"`
	Memory         bool     `json:"memory,omitzero"`
	Sandbox        bool     `json:"sandbox,omitzero"`
	Decide         bool     `json:"decide,omitzero"`
	Proposals      bool     `json:"proposals,omitzero"`
}

var (
	inputName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	inputTypes = []string{"string", "number", "bool", "object", "array", "any"}
)

// problems rejects an unknown repository mode, a malformed input or output
// name and an unknown input or output type.
func (w Interface) problems() []Problem {
	var out []Problem
	switch w.Repository {
	case "", RepositoryRequired, RepositoryOptional, RepositoryNone:
	default:
		out = append(out, Problem{Path: "repository", Message: fmt.Sprintf("%q must be none, optional or required", w.Repository)})
	}
	for _, name := range sortedKeys(w.Inputs) {
		spec := w.Inputs[name]
		if !inputName.MatchString(name) {
			out = append(out, Problem{Path: "inputs." + name, Message: "an input name is a letter or underscore followed by letters, digits or underscores"})
		}
		if !slices.Contains(inputTypes, spec.Type) {
			out = append(out, Problem{Path: "inputs." + name + ".type", Message: fmt.Sprintf("%q must be one of %s", spec.Type, strings.Join(inputTypes, ", "))})
		}
	}
	for _, name := range sortedKeys(w.Outputs) {
		spec := w.Outputs[name]
		if !inputName.MatchString(name) {
			out = append(out, Problem{Path: "outputs." + name, Message: "an output name is a letter or underscore followed by letters, digits or underscores"})
		}
		if !slices.Contains(inputTypes, spec.Type) {
			out = append(out, Problem{Path: "outputs." + name + ".type", Message: fmt.Sprintf("%q must be one of %s", spec.Type, strings.Join(inputTypes, ", "))})
		}
	}
	return out
}

func (u Uses) problems() []Problem {
	var out []Problem
	out = append(out, checkModelAliases("uses.agents", u.Agents)...)
	out = append(out, checkModelAliases("uses.read_only_agents", u.ReadOnlyAgents)...)
	if err := distinct("uses.actions", u.Actions); err != nil {
		out = append(out, Problem{Path: "uses.actions", Message: err.Error()})
	} else {
		for _, a := range u.Actions {
			conn, name, ok := strings.Cut(a, ":")
			if !ok || conn == "" || name == "" || strings.TrimSpace(conn) != conn || strings.TrimSpace(name) != name {
				out = append(out, Problem{Path: "uses.actions", Message: fmt.Sprintf("action %q must be connector:name", a)})
			}
		}
	}
	if err := distinct("uses.channels", u.Channels); err != nil {
		out = append(out, Problem{Path: "uses.channels", Message: err.Error()})
	}
	if err := distinct("uses.workflows", u.Workflows); err != nil {
		out = append(out, Problem{Path: "uses.workflows", Message: err.Error()})
	}
	if err := distinct("uses.repo", u.Repo); err != nil {
		out = append(out, Problem{Path: "uses.repo", Message: err.Error()})
	} else {
		for _, op := range u.Repo {
			if !slices.Contains(validRepoOps, op) {
				out = append(out, Problem{Path: "uses.repo", Message: fmt.Sprintf("unknown repository operation %q (want one of %s)", op, strings.Join(validRepoOps, ", "))})
			}
		}
	}
	return out
}

func checkModelAliases(path string, aliases []string) []Problem {
	var out []Problem
	if err := distinct(path, aliases); err != nil {
		return []Problem{{Path: path, Message: err.Error()}}
	}
	for _, a := range aliases {
		if err := governance.ValidateAgentModelAlias(a); err != nil {
			out = append(out, Problem{Path: path, Message: err.Error()})
		}
	}
	return out
}

func (u Uses) modelAliases() []string {
	var out []string
	if u.Sandbox && len(u.Agents) == 0 {
		out = append(out, "")
	}
	for _, raw := range slices.Concat(u.Agents, u.ReadOnlyAgents) {
		alias := modelAlias(raw)
		if !slices.Contains(out, alias) {
			out = append(out, alias)
		}
	}
	return out
}

func (u Uses) connectors() []string {
	seen := make(map[string]struct{})
	for _, a := range u.Actions {
		if conn, _, ok := strings.Cut(a, ":"); ok && conn != "" {
			seen[conn] = struct{}{}
		}
	}
	for _, ch := range u.Channels {
		if ch != "" {
			seen[ch] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func (u Uses) actionClasses() []string {
	seen := make(map[string]struct{})
	if len(u.Agents) > 0 || u.Sandbox {
		seen["agent:run"] = struct{}{}
	}
	for _, a := range u.Actions {
		if a != "" {
			seen[a] = struct{}{}
		}
	}
	for _, ch := range u.Channels {
		if ch != "" {
			seen[ch+":"+connectors.DeliveryChatMessage] = struct{}{}
		}
	}
	for _, op := range u.Repo {
		if op != "" {
			seen["repo:"+op] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func (u Uses) allowsAgent(alias string, readOnly bool) bool {
	want := modelAlias(alias)
	for _, a := range u.Agents {
		if modelAlias(a) == want {
			return true
		}
	}
	if readOnly {
		for _, a := range u.ReadOnlyAgents {
			if modelAlias(a) == want {
				return true
			}
		}
	}
	return false
}

func (u Uses) allowsAction(connector, name string) bool {
	return slices.Contains(u.Actions, connector+":"+name)
}

func (u Uses) allowsChannel(channel string) bool {
	return slices.Contains(u.Channels, channel)
}

func (u Uses) allowsWorkflow(name string) bool {
	return slices.Contains(u.Workflows, name)
}

func (u Uses) allowsRepo(op string) bool {
	return slices.Contains(u.Repo, op)
}

func (u Uses) allowsSandbox(alias string) bool {
	if !u.Sandbox {
		return false
	}
	if len(u.Agents) == 0 {
		return modelAlias(alias) == ""
	}
	return u.allowsAgent(alias, false)
}

// mode returns the declared repository mode, defaulting to required.
func (w Interface) mode() RepositoryMode {
	if w.Repository == "" {
		return RepositoryRequired
	}
	return w.Repository
}

// unsupported says why a run of this workflow can't start yet: it names an
// identity or a profile, and nothing in the binary acts as one or builds one.
func (w Interface) unsupported() error {
	switch {
	case w.Identity != "":
		return fmt.Errorf("the workflow acts as identity %q, and runs can't act as an identity yet", w.Identity)
	case w.Profile != "":
		return fmt.Errorf("the workflow runs under profile %q, and runs can't use an agent profile yet", w.Profile)
	}
	return nil
}

// checkInputs rejects values that don't satisfy the declared inputs: a
// required input that is missing or null, or a value whose type is not the
// declared one. A value for an undeclared input is left alone, since a
// trigger passes the whole event whether a workflow reads it.
func (w Interface) checkInputs(values map[string]any) error {
	for _, name := range sortedKeys(w.Inputs) {
		spec := w.Inputs[name]
		v, ok := values[name]
		if spec.Required && (!ok || v == nil) {
			return fmt.Errorf("input %q is required", name)
		}
		if got := valueType(v); ok && v != nil && !typeAccepts(spec.Type, got) {
			return fmt.Errorf("input %q is %s, want %s", name, got, spec.Type)
		}
	}
	return nil
}

// checkOutputs rejects the outputs a run wrote when a required output is
// missing or null, or a value's type is not the declared one. Null counts as
// not written.
func (w Interface) checkOutputs(values map[string]any) error {
	for _, name := range sortedKeys(w.Outputs) {
		spec := w.Outputs[name]
		v := values[name]
		if v == nil {
			if spec.Required {
				return fmt.Errorf("output %q is required and the run never wrote it", name)
			}
			continue
		}
		if got := valueType(v); !typeAccepts(spec.Type, got) {
			return fmt.Errorf("output %q is %s, want %s", name, got, spec.Type)
		}
	}
	return nil
}

// requires lists the required inputs not among supplied.
func (w Interface) requires(supplied ...string) []string {
	var out []string
	for _, name := range sortedKeys(w.Inputs) {
		if w.Inputs[name].Required && !slices.Contains(supplied, name) {
			out = append(out, name)
		}
	}
	return out
}

// typeAccepts reports whether a value of type got may feed an input declared
// as want.
func typeAccepts(want, got string) bool {
	return want == "any" || got == "any" || want == got
}

// valueType names the JSON type of a decoded value in the input type
// vocabulary.
func valueType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "bool"
	case float64, float32, int, int32, int64:
		return "number"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
