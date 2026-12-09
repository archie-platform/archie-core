package runs

import (
	"context"
	"slices"
)

// defaultModelAlias is what an agent that names no model uses. It is also the
// name the operator sees for it, so the two spell the same model.
const defaultModelAlias = "default"

// sameModelAlias reports whether two names mean one model.
func sameModelAlias(a, b string) bool {
	norm := func(s string) string {
		if s == "" {
			return defaultModelAlias
		}
		return s
	}
	return norm(a) == norm(b)
}

func modelAlias(alias string) string {
	if alias == defaultModelAlias {
		return ""
	}
	return alias
}

// namesModel reports whether a workflow body declares the named model alias in
// uses.agents or uses.read_only_agents.
func namesModel(ctx context.Context, body, alias string) bool {
	doc, err := ParseDocument(ctx, body)
	if err != nil {
		return false
	}
	for _, declared := range doc.Uses.modelAliases() {
		if sameModelAlias(declared, alias) {
			return true
		}
	}
	return false
}

// WorkflowsUsingModel returns the names of the saved workflows that declare the
// named model alias, in name order.
func (e *Engine) WorkflowsUsingModel(ctx context.Context, orgID, alias string) ([]string, error) {
	values, err := e.wf.Workflows(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, w := range values {
		if namesModel(ctx, w.Body, alias) {
			out = append(out, w.Name)
		}
	}
	slices.Sort(out)
	return out, nil
}
