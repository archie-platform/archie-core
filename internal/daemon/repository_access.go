package daemon

import (
	"github.com/samcharles93/archie-core/internal/config"
	"github.com/samcharles93/archie-core/internal/forge"
	"github.com/samcharles93/archie-core/internal/worktree"
)

// RepositoryAccess holds host-side clients for one authorised operation.
// It is never included in the container handoff.
type RepositoryAccess struct {
	Repository config.Repo
	Connection config.ForgeConnection
	Trees      *worktree.Manager
	Forge      forge.Forge
}
