package archied

import (
	"context"
	"errors"

	"github.com/archie-platform/archie-core/internal/domain/taskactions"
	"github.com/archie-platform/archie-core/internal/domain/workflow"
	"github.com/archie-platform/archie-core/internal/events"
	"github.com/archie-platform/archie-core/internal/forge"
	taskactionstore "github.com/archie-platform/archie-core/internal/infrastructure/taskactions"
)

// taskActions assembles the daemon-owned operator action service. The daemon
// retains execution cancellation, retry policy, forge closure and event
// ownership; the dashboard's webui service and the NATS responder both build
// through the same constructor so the surfaces cannot diverge.
func (b *boot) taskActions() taskactions.Service {
	return taskactionstore.NewService(
		taskactionstore.Store{TaskStore: b.stateStore},
		taskactionstore.MaxRetries(b.cfgHolder),
		b.cancelTask,
		b.closeIssue,
		b.closePR,
		b.mergePR,
		b.removeTaskLogs,
		b.removeTaskWorktree,
		b.publishEvent,
		b.log.Warn,
	)
}

func (b *boot) cancelTask(id int64) bool {
	if b.d == nil {
		return false
	}
	return b.d.CancelTask(id)
}

func (b *boot) closeIssue(ctx context.Context, owner, repo string, number int, comment string) error {
	f, err := b.repositoryForge(ctx, owner, repo)
	if err != nil {
		return err
	}
	return f.CloseIssue(ctx, owner, repo, number, comment)
}

func (b *boot) closePR(ctx context.Context, owner, repo string, number int, comment string) error {
	f, err := b.repositoryForge(ctx, owner, repo)
	if err != nil {
		return err
	}
	return f.ClosePR(ctx, owner, repo, number, comment)
}

func (b *boot) mergePR(ctx context.Context, owner, repo string, number int) error {
	f, err := b.repositoryForge(ctx, owner, repo)
	if err != nil {
		return err
	}
	if err := forge.MergeOrConfirm(ctx, f, owner, repo, number); err != nil {
		b.log.WarnContext(ctx, "merge pull request failed", "repo", owner+"/"+repo, "pr", number, "err", err)
		if errors.Is(err, forge.ErrPRClosed) {
			return taskactions.ErrPRClosed
		}
		return err
	}
	return nil
}

func (b *boot) removeTaskLogs(id int64) error {
	if b.taskLogs == nil {
		return nil
	}
	return b.taskLogs.Remove(id)
}

func (b *boot) removeTaskWorktree(task *taskactions.Task) error {
	if b.d == nil {
		return nil
	}
	// A run that handed off shares the work item's worktree with its
	// successor; archiving the old run must not remove it.
	if current, err := b.stateStore.TaskByIssue(context.Background(), task.Owner, task.Repo, task.IssueNumber); err != nil {
		return err
	} else if current != nil && current.ID != task.ID {
		return nil
	}
	return b.d.RemoveWorktree(&workflow.Task{Owner: task.Owner, Repo: task.Repo, Identity: task.Identity, IssueNumber: task.IssueNumber, Org: task.Org})
}

func (b *boot) publishEvent(ctx context.Context, e events.Event) {
	if b.bus != nil {
		b.bus.Publish(ctx, e)
	}
}
