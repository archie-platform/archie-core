package archie

import (
	"context"
	"fmt"
	"slices"

	"github.com/archie-platform/archie-core/internal/platform/health"
	"github.com/archie-platform/archie-core/modules/approvals"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/events"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/runs"
	"github.com/archie-platform/archie-core/modules/system"
)

// healthSources joins what each module knows about itself into the sources the
// system health report reads. The report asks them on demand, so nothing here
// polls or keeps state.
func healthSources(checks *health.Registry, conns *connectors.Module, engine *runs.Engine, allow *approvals.Module, settings *governance.Module, hear *events.Module) system.Sources {
	return system.Sources{
		Checks: func(ctx context.Context) []health.Result {
			return slices.DeleteFunc(checks.Results(ctx), func(r health.Result) bool {
				// The report lists each connector with its own cause; setup and
				// shutdown are the gates the probes read, not dependencies.
				return r.Name == "connectors" || r.Name == "setup" || r.Name == "shutdown"
			})
		},
		Connectors: conns.Health,
		Runner:     engine.Runner,
		Waiting: func(ctx context.Context) (system.Waiting, error) {
			pending, err := allow.Pending(ctx)
			if err != nil {
				return system.Waiting{}, fmt.Errorf("list pending approvals: %w", err)
			}
			counts, err := engine.Counts(ctx, orgID)
			if err != nil {
				return system.Waiting{}, err
			}
			return system.Waiting{Approvals: len(pending), Runs: counts}, nil
		},
		LastFailedRun: func(ctx context.Context) (*runs.RunView, error) {
			return engine.LastFailed(ctx, orgID)
		},
		Setup: func(ctx context.Context) []system.SetupStep {
			_, modelErr := settings.AgentModel(ctx)
			sources, srcErr := hear.SourceCount(ctx)
			return []system.SetupStep{
				{
					Title:  "Set an agent model",
					Detail: "Configure a model provider and assign the agent role so workflows and chat can run.",
					Done:   modelErr == nil,
					Path:   "/settings/models",
				},
				{
					Title:  "Add an event source",
					Detail: "Connect a webhook or polling source to start receiving events.",
					Done:   srcErr == nil && sources > 0,
					Path:   "/events?tab=sources",
				},
			}
		},
	}
}
