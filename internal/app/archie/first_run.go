package archie

import (
	"context"
	"errors"
	"fmt"

	"github.com/samcharles93/ai-sdk/core"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/proposals"
)

// firstRunModels calls the organisation's default agent model, as a workflow's
// agent step would, for the proposals module's first-run drafting.
type firstRunModels struct{ settings *governance.Module }

func (f firstRunModels) Complete(ctx context.Context, system, prompt string) (proposals.Completion, error) {
	if f.settings == nil {
		return proposals.Completion{}, proposals.ErrNoModel
	}
	model, err := f.settings.WorkflowModelForAlias(ctx, "")
	if errors.Is(err, governance.ErrNoAgentModel) {
		return proposals.Completion{}, proposals.ErrNoModel
	}
	if err != nil {
		return proposals.Completion{}, fmt.Errorf("choose the model: %w", err)
	}
	provider, info, err := f.settings.AgentProvider(ctx, model)
	if err != nil {
		return proposals.Completion{Model: model.Model}, fmt.Errorf("reach the model: %w", err)
	}
	res, err := core.GenerateText(ctx, provider, core.GenerateOptions{Model: model.Model, ModelInfo: info, System: system, Prompt: prompt})
	if err != nil {
		return proposals.Completion{Model: model.Model}, fmt.Errorf("call the model: %w", err)
	}
	return proposals.Completion{Model: model.Model, Text: res.Text}, nil
}

// firstRunInventory lists the extensions the organisation has installed.
type firstRunInventory struct{ conns *connectors.Module }

func (f firstRunInventory) Connected(ctx context.Context) ([]string, error) {
	if f.conns == nil {
		return nil, nil
	}
	return f.conns.InstalledNames(ctx)
}
