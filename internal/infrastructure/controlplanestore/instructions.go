package controlplanestore

import (
	"context"

	"github.com/archie-platform/archie-core/internal/domain/agent"
	"github.com/archie-platform/archie-core/internal/domain/storecontract"
)

// InstructionsFor returns the system org's instructions and orgID's own.
// A system-org caller has no separate organisation layer.
func (s *Server) InstructionsFor(ctx context.Context, orgID string) (instance, organisation string, err error) {
	var system agent.Soul
	if err := s.readResource(ctx, storecontract.DefaultOrgID, SoulKind, &system); err != nil {
		return "", "", err
	}
	if orgID == "" || orgID == storecontract.DefaultOrgID {
		return system.Text, "", nil
	}
	var own agent.Soul
	if err := s.readResource(ctx, orgID, SoulKind, &own); err != nil {
		return "", "", err
	}
	return system.Text, own.Text, nil
}
