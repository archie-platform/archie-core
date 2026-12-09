package runs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// Capabilities reports what a connector declared when it last loaded. ok is
// false when the connector isn't accepted or has never loaded.
type Capabilities interface {
	Capabilities(ctx context.Context, connector string) (connectors.Capabilities, bool, error)
}

func (e *Engine) capabilitiesOf(ctx context.Context, connector string) (connectors.Capabilities, bool, error) {
	deps, err := e.steps()
	if err != nil {
		return connectors.Capabilities{}, false, err
	}
	if deps.Capabilities == nil {
		return connectors.Capabilities{}, false, nil
	}
	return deps.Capabilities.Capabilities(ctx, connector)
}

func (e *Engine) checkWorkflowCapabilities(ctx context.Context, doc Document) ([]Problem, error) {
	var problems []Problem
	for _, a := range doc.Uses.Actions {
		conn, name, _ := strings.Cut(a, ":")
		caps, ok, err := e.capabilitiesOf(ctx, conn)
		if err != nil {
			return nil, err
		}
		problems = append(problems, actionUseProblems(caps, ok, conn, name)...)
	}
	for _, ch := range doc.Uses.Channels {
		caps, ok, err := e.capabilitiesOf(ctx, ch)
		if err != nil {
			return nil, err
		}
		problems = append(problems, channelUseProblems(caps, ok, ch)...)
	}
	return problems, nil
}

func actionUseProblems(caps connectors.Capabilities, ok bool, conn, name string) []Problem {
	if !ok {
		return []Problem{{
			Path:    "uses.actions",
			Message: fmt.Sprintf("connector %q isn't accepted or has never loaded, so its actions aren't known", conn),
		}}
	}
	if _, declared := caps.Action(name); !declared {
		return []Problem{{
			Path:    "uses.actions",
			Message: fmt.Sprintf("connector %q declares no action %q", conn, name),
		}}
	}
	return nil
}

func channelUseProblems(caps connectors.Capabilities, ok bool, ch string) []Problem {
	if _, declares := caps.Delivery(connectors.DeliveryChatMessage); ok && declares {
		return nil
	}
	return []Problem{{
		Path:    "uses.channels",
		Message: fmt.Sprintf("channel %q isn't an accepted connector that sends messages to a chat", ch),
	}}
}

// RecheckConnector re-checks every saved workflow that references connector
// against caps, the declarations it now makes, and returns the problems found.
// It runs when a connector's declarations change, so a saved workflow can't
// silently keep calling something the connector no longer declares.
func (e *Engine) RecheckConnector(ctx context.Context, orgID, connector string, caps connectors.Capabilities) error {
	stored, err := e.wf.Workflows(ctx, orgID)
	if err != nil {
		return fmt.Errorf("list workflows: %w", err)
	}
	bodies := make(map[string]string, len(stored))
	for _, w := range stored {
		bodies[w.Name] = w.Body
	}
	problems := recheckWorkflows(ctx, bodies, connector, caps)
	if len(problems) > 0 {
		return &InvalidError{Problems: problems}
	}
	return nil
}

func recheckWorkflows(ctx context.Context, bodies map[string]string, connector string, caps connectors.Capabilities) []Problem {
	names := make([]string, 0, len(bodies))
	for name := range bodies {
		names = append(names, name)
	}
	slices.Sort(names)
	var problems []Problem
	for _, name := range names {
		doc, err := ParseDocument(ctx, bodies[name])
		if err != nil {
			continue
		}
		for _, a := range doc.Uses.Actions {
			conn, act, _ := strings.Cut(a, ":")
			if conn != connector {
				continue
			}
			for _, p := range actionUseProblems(caps, true, conn, act) {
				p.Path = name + "." + p.Path
				problems = append(problems, p)
			}
		}
		if slices.Contains(doc.Uses.Channels, connector) {
			for _, p := range channelUseProblems(caps, true, connector) {
				p.Path = name + "." + p.Path
				problems = append(problems, p)
			}
		}
	}
	return problems
}

// WorkflowActionClasses returns the distinct action classes a published workflow
// and any workflows it calls can start, used to judge publishing triggers or
// schedules that start it (R57).
func (e *Engine) WorkflowActionClasses(ctx context.Context, orgID string, id uuid.UUID) ([]string, error) {
	if e == nil || e.wf == nil {
		return nil, nil
	}
	seen := map[uuid.UUID]bool{}
	classes := map[string]struct{}{}
	if err := e.collectWorkflowActionClasses(ctx, orgID, id, seen, classes); err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(classes)), nil
}

func (e *Engine) collectWorkflowActionClasses(ctx context.Context, orgID string, id uuid.UUID, seen map[uuid.UUID]bool, classes map[string]struct{}) error {
	if id == uuid.Nil || seen[id] {
		return nil
	}
	seen[id] = true
	w, err := e.wf.Workflow(ctx, orgID, id, 0)
	if errors.Is(err, store.ErrNoWorkflow) {
		return nil
	}
	if err != nil {
		return err
	}
	if doc, perr := ParseDocument(ctx, w.Body); perr == nil {
		for _, c := range doc.Uses.actionClasses() {
			classes[c] = struct{}{}
		}
	}
	for _, calleeID := range w.Calls {
		if err := e.collectWorkflowActionClasses(ctx, orgID, calleeID, seen, classes); err != nil {
			return err
		}
	}
	return nil
}

// ActionClassesOfDocument returns the sorted action classes declared in a
// workflow script without requiring it to be published yet.
func ActionClassesOfDocument(ctx context.Context, body string) ([]string, error) {
	doc, err := ParseDocument(ctx, body)
	if err != nil {
		return nil, err
	}
	return doc.Uses.actionClasses(), nil
}
