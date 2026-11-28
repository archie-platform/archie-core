package controlplanestore

import (
	"context"
	"encoding/json"

	"github.com/archie-platform/archie-core/internal/config"
	controlpb "github.com/archie-platform/archie-core/internal/contracts/controlplane/v1"
	"github.com/archie-platform/archie-core/internal/domain/org"
	"github.com/archie-platform/archie-core/internal/domain/workflow/task"
	"github.com/archie-platform/archie-core/internal/infrastructure/controlplanerpc"
)

const WorkflowEnablementKind = "workflow-enablement"

func workflowEnablementDefinition() Definition {
	return Definition{
		Kind:      WorkflowEnablementKind,
		Title:     "Workflow enablement",
		Document:  task.WorkflowEnablement{},
		ApplyMode: "live",
		Seed:      func(config.Config) any { return task.WorkflowEnablement{Orgs: map[org.OrgID]task.OrgWorkflows{}} },
		Validate: func(input []byte) error {
			return validateAs(input, func(enablement task.WorkflowEnablement) error { return enablement.Validate() })
		},
	}
}

// WorkflowEnablement returns which workflows each org has disabled.
func (c *Client) WorkflowEnablement(ctx context.Context) (task.WorkflowEnablement, error) {
	response, err := c.rpc.Query(ctx, &controlpb.QueryRequest{Kind: WorkflowEnablementKind})
	if err != nil {
		c.ApplyStatus.Report(ctx, WorkflowEnablementKind, 0, err)
		return task.WorkflowEnablement{}, controlplanerpc.ClientError(err)
	}
	var enablement task.WorkflowEnablement
	err = json.Unmarshal(response.Resource.ValueJson, &enablement)
	c.ApplyStatus.Report(ctx, WorkflowEnablementKind, response.Resource.Version, err)
	return enablement, err
}
