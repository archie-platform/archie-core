package audit

import (
	"context"

	"github.com/archie-platform/archie-core/modules/governance"
)

// ActorOf returns the ID and kind of whoever causes a change made while
// handling ctx: the request's principal, or the system acting as subsystem
// when ctx carries none.
func ActorOf(ctx context.Context, subsystem string) (id, kind string) {
	if p, ok := governance.PrincipalFromContext(ctx); ok && p.IdentityID != "" {
		return string(p.IdentityID), string(p.Kind)
	}
	return subsystem, string(governance.KindSystem)
}
