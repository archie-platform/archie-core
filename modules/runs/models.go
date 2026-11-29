package runs

import (
	"context"
	"slices"

	"gopkg.in/yaml.v3"
)

// modelReference is the part of a workflow body that names a model: an agent
// step's settings.
type modelReference struct {
	Steps []modelStep `yaml:"steps"`
}

type modelStep struct {
	Type     string `yaml:"type"`
	Settings struct {
		Model string `yaml:"model"`
	} `yaml:"settings"`
	Switch *struct {
		Cases map[string][]modelStep `yaml:"cases"`
	} `yaml:"switch"`
	Decide *struct {
		Routes map[string]struct {
			Steps []modelStep `yaml:"steps"`
		} `yaml:"routes"`
	} `yaml:"decide"`
}

// names reports whether the step, or a step in one of its switch cases or decide routes, gives
// an agent the model.
func (s modelStep) names(alias string) bool {
	if (s.Type == typeAgent || s.Type == typeSandbox) && sameModelAlias(s.Settings.Model, alias) {
		return true
	}
	if s.Switch != nil {
		for _, steps := range s.Switch.Cases {
			if slices.ContainsFunc(steps, func(c modelStep) bool { return c.names(alias) }) {
				return true
			}
		}
	}
	if s.Decide != nil {
		for _, route := range s.Decide.Routes {
			if slices.ContainsFunc(route.Steps, func(c modelStep) bool { return c.names(alias) }) {
				return true
			}
		}
	}
	return false
}

// defaultModelAlias is what a step that names no model uses. It is also the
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

// namesModel reports whether a workflow body gives an agent step the named
// model. A body that isn't a workflow names nothing.
func namesModel(body, alias string) bool {
	var doc modelReference
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		return false
	}
	return slices.ContainsFunc(doc.Steps, func(s modelStep) bool { return s.names(alias) })
}

// WorkflowsUsingModel returns the names of the saved workflows that give an
// agent step the named model, in name order. The caller is a setting that
// would otherwise make them fail at their agent step.
func (e *Engine) WorkflowsUsingModel(ctx context.Context, orgID, alias string) ([]string, error) {
	values, err := e.wf.Workflows(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, w := range values {
		if namesModel(w.Body, alias) {
			out = append(out, w.Name)
		}
	}
	slices.Sort(out)
	return out, nil
}
