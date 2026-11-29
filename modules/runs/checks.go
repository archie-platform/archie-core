package runs

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// checker collects the problems found in a document.
type checker struct {
	problems []Problem
	// outputs are the workflow's declared outputs.
	outputs map[string]OutputSpec
}

func (c *checker) add(path, format string, args ...any) {
	c.problems = append(c.problems, Problem{Path: path, Message: fmt.Sprintf(format, args...)})
}

func (d Document) validate() []Problem {
	c := &checker{problems: d.problems(), outputs: d.Outputs}
	if len(d.Steps) == 0 {
		c.add("steps", "a workflow needs steps")
	}
	earlier := newRefScope(d.Inputs)
	for i, s := range d.Steps {
		c.step(fmt.Sprintf("steps[%d]", i), s, d.mode(), earlier)
	}
	c.covers("steps", d.Steps)
	return c.problems
}

// covers checks that an approval covers steps that come after it, so they can
// be judged when it asks, and that judgement can judge them: connector.action
// steps, each covered by one approval only and none of them reading another
// step the same approval covers.
func (c *checker) covers(prefix string, steps []Step) {
	covered := make(map[string]int, len(steps))
	for i, s := range steps {
		if s.Type != typeApproval {
			continue
		}
		var settings approvalSettings
		if decodeSettings(s.Settings, &settings) != nil {
			continue
		}
		together := make(map[string]bool, len(settings.Covers))
		for _, id := range settings.Covers {
			together[id] = true
		}
		for j, id := range settings.Covers {
			at := fmt.Sprintf("%s[%d].settings.covers[%d]", prefix, i, j)
			target, k := stepAfter(steps, i, id)
			switch {
			case k < 0:
				c.add(at, "no step after this one has id %q", id)
				continue
			case target.Type != typeAction:
				c.add(at, "step %q is %s, and an approval covers connector.action steps only", id, target.Type)
				continue
			}
			if other, twice := covered[id]; twice {
				c.add(at, "step %q is already covered by the approval at %s[%d]", id, prefix, other)
			}
			covered[id] = i
			// The approval judges every step it covers when it asks, so one that
			// reads another of them has no value to judge yet.
			for _, ref := range stepRefs(target.Settings) {
				if together[ref] {
					c.add(fmt.Sprintf("%s[%d].settings", prefix, k), "step %q reads step %q, which the same approval covers and which hasn't run yet when it asks", id, ref)
				}
			}
		}
	}
}

// stepAfter returns the step after the approval at from that has this id, and
// its index in steps, or -1.
func stepAfter(steps []Step, from int, id string) (Step, int) {
	for i := from + 1; i < len(steps); i++ {
		if id != "" && steps[i].ID == id {
			return steps[i], i
		}
	}
	return Step{}, -1
}

// step validates one step against the vocabulary and the steps before it, and
// adds the id it declares to earlier.
func (c *checker) step(at string, s Step, mode RepositoryMode, earlier *refScope) {
	if err := checkStepID(s.ID, earlier); err != nil {
		c.add(at+".id", "%s", err)
	}
	c.controls(at, s, earlier)
	switch {
	case s.Switch != nil:
		c.switchStep(at, s, mode, earlier)
	case s.Decide != nil:
		c.decideStep(at, s, mode, earlier)
	case s.Parallel != nil:
		c.add(at+".parallel", "parallel steps are not supported yet")
	default:
		c.typed(at, s, mode, earlier)
	}
	if s.ID != "" {
		earlier.steps[s.ID] = resultFields(s)
	}
}

// switchStep validates each case like its own sequence: a case sees the steps
// before the switch and its own earlier steps, never another case's. Only one
// case runs, so every case's ids are visible after the switch, and an id may be
// declared in one case only.
func (c *checker) switchStep(at string, s Step, mode RepositoryMode, earlier *refScope) {
	if s.Type != "" || s.Settings.Kind != 0 || s.Parallel != nil || s.Decide != nil {
		c.add(at+".switch", "a switch step has cases, not a type, settings or parallel branches")
	}
	if len(s.Switch.Cases) == 0 {
		c.add(at+".switch.cases", "switch needs at least one case")
	}
	if err := checkReference(strings.TrimSpace(s.Switch.On), earlier); err != nil {
		c.add(at+".switch.on", "%s", err)
	}
	declared := map[string]map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(s.Switch.Cases)) {
		caseAt := at + ".switch.cases." + name
		steps := s.Switch.Cases[name]
		if name == "" || strings.Contains(name, "/") {
			c.add(caseAt, "case %q is empty or contains /", name)
		}
		if len(steps) == 0 {
			c.add(caseAt, "case %q has no steps", name)
		}
		c.branchSteps(caseAt, steps, mode, earlier, declared)
	}
	maps.Copy(earlier.steps, declared)
}

// branchSteps validates the steps of one branch as their own sequence and adds
// the ids they declare to declared. An id may be declared in one branch only.
func (c *checker) branchSteps(at string, steps []Step, mode RepositoryMode, earlier *refScope, declared map[string]map[string]bool) {
	seen := earlier.clone()
	for i, step := range steps {
		c.step(fmt.Sprintf("%s[%d]", at, i), step, mode, seen)
	}
	c.covers(at, steps)
	for id, fields := range seen.steps {
		if earlier.has(id) {
			continue
		}
		if _, twice := declared[id]; twice {
			c.add(at, "step id %q is declared in another branch too", id)
		}
		declared[id] = fields
	}
}

// decideStep validates the question and evidence, and each route like a switch
// case. The model can only choose a route the document declares, so a route the
// engine can't run yet is refused here rather than offered to the model.
func (c *checker) decideStep(at string, s Step, mode RepositoryMode, earlier *refScope) {
	if s.Type != "" || s.Settings.Kind != 0 || s.Parallel != nil || s.Switch != nil {
		c.add(at+".decide", "a decide step has routes, not a type, settings, switch cases or parallel branches")
	}
	d := s.Decide
	if strings.TrimSpace(d.Question) == "" {
		c.add(at+".decide.question", "a decide step needs a question")
	}
	c.text(at+".decide.question", d.Question, earlier)
	c.text(at+".decide.evidence", d.Evidence, earlier)
	if len(d.Routes) < 2 {
		c.add(at+".decide.routes", "a decide step needs at least two routes to choose between")
	}
	declared := map[string]map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(d.Routes)) {
		route := d.Routes[name]
		routeAt := at + ".decide.routes." + name
		if name == "" || strings.Contains(name, "/") {
			c.add(routeAt, "route %q is empty or contains /", name)
		}
		if strings.TrimSpace(route.Description) == "" {
			c.add(routeAt+".description", "a route needs a description that tells the model when to choose it")
		}
		c.unsupportedRoute(routeAt, route)
		switch {
		case route.Forward && len(route.Steps) > 0:
			c.add(routeAt, "route %q is either forward or has steps, not both", name)
		case !route.Forward && len(route.Steps) == 0:
			c.add(routeAt, "route %q needs forward: true or steps", name)
		}
		c.branchSteps(routeAt+".steps", route.Steps, mode, earlier, declared)
	}
	maps.Copy(earlier.steps, declared)
}

// unsupportedRoute refuses the routes the engine can't run yet.
func (c *checker) unsupportedRoute(at string, r Route) {
	for _, refused := range []struct {
		node yaml.Node
		name string
		why  string
	}{
		{r.Back, "back", "returning to an earlier step is not supported yet: a run only moves forward. Use a workflow.call step in steps to start a workflow"},
		{r.Parallel, "parallel", "parallel branches are not supported yet"},
		{r.FanOut, "fan_out", "fanning out to several agents is not supported yet. Use an agent.sandbox step in steps"},
		{r.Plan, "plan", "routing to planning is not supported yet"},
	} {
		if refused.node.Kind != 0 {
			c.add(at+"."+refused.name, "%s", refused.why)
		}
	}
}

// text checks the references in a string that is not a step's settings.
func (c *checker) text(at, value string, earlier *refScope) {
	for _, match := range referencePattern.FindAllStringSubmatch(value, -1) {
		if err := checkReference(match[1], earlier); err != nil {
			c.add(at, "%s", err)
		}
	}
}

// resultFields are the result fields a step's type declares, or nil when it
// declares none.
func resultFields(s Step) map[string]bool {
	if s.Decide != nil {
		return map[string]bool{"route": true, "confidence": true}
	}
	switch s.Type {
	case typeAgent:
		var settings agentSettings
		if decodeSettings(s.Settings, &settings) != nil {
			return nil
		}
		return settings.resultFields()
	case typeSandbox:
		return sandboxAgentSettings{}.resultFields()
	}
	return nil
}

// controls validates the common step settings: when, on_failure and retry.
func (c *checker) controls(at string, s Step, earlier *refScope) {
	if s.OnFailure != "" && s.OnFailure != onFailurePark && s.OnFailure != onFailureContinue {
		c.add(at+".on_failure", "park or continue, not %q", s.OnFailure)
	}
	if s.Retry != nil {
		if s.Retry.Attempts < 1 || s.Retry.Attempts > maxRetryAttempts {
			c.add(at+".retry.attempts", "attempts is 1 to %d, not %d", maxRetryAttempts, s.Retry.Attempts)
		}
		if _, err := retryBackoff(s.Retry); err != nil {
			c.add(at+".retry.backoff", "%s", err)
		}
	}
	if s.When == "" {
		return
	}
	cond, err := parseCondition(s.When)
	if err != nil {
		c.add(at+".when", "%s", err)
		return
	}
	if err := checkReference(cond.path, earlier); err != nil {
		c.add(at+".when", "%s", err)
	}
}

func (c *checker) typed(at string, s Step, mode RepositoryMode, earlier *refScope) {
	if s.Type == "" {
		c.add(at+".type", "a step needs a type")
		return
	}
	t, ok := stepTypes[s.Type]
	if !ok {
		c.add(at+".type", "unknown type %q", s.Type)
		return
	}
	if mode != RepositoryRequired && t.NeedsRepository {
		c.add(at+".type", "%q needs a repository, but the workflow's repository is %s", s.Type, mode)
	}
	for _, err := range checkReferences(s.Settings, earlier) {
		c.add(at+".settings", "%s", err)
	}
	c.callOutputs(at, s)
	err := t.check(s.Settings)
	var joined interface{ Unwrap() []error }
	switch {
	case errors.As(err, &joined):
		for _, e := range joined.Unwrap() {
			c.add(at+".settings", "%s", e)
		}
	case err != nil:
		c.add(at+".settings", "%s", err)
	}
}
