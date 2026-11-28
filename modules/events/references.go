package events

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
)

// WorkflowTriggers returns the names of the live triggers that start the
// workflow.
func (m *Module) WorkflowTriggers(ctx context.Context, workflow uuid.UUID) ([]string, error) {
	triggers, err := m.store.AllTriggers(ctx, m.orgID)
	if err != nil {
		return nil, err
	}
	if err := m.requireArtefacts(); err != nil {
		return nil, err
	}
	list, err := m.artefacts.List(ctx, artefacts.ListFilter{OrgID: m.orgID, Kind: artefacts.KindTrigger})
	if err != nil {
		return nil, err
	}
	live := make(map[uuid.UUID]string, len(list))
	for _, a := range list {
		live[a.ID] = a.Name
	}
	var names []string
	for _, t := range triggers {
		if t.WorkflowID == workflow {
			if name, ok := live[t.ID]; ok {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return names, nil
}
