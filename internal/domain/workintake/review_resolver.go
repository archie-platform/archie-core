package workintake

import (
	"context"

	workflowtask "github.com/archie-platform/archie-core/internal/domain/workflow/task"
)

// ReviewTaskLookup is the authorisation query review reactions require.
type ReviewTaskLookup interface {
	OpenTaskByPR(ctx context.Context, owner, repo string, number int) (*workflowtask.Task, error)
}
