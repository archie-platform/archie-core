package archiegateway

import (
	"context"
	"fmt"

	"github.com/archie-platform/archie-core/internal/domain/storecontract"
	"github.com/archie-platform/archie-core/internal/domain/taskactions"
	"github.com/archie-platform/archie-core/internal/domain/workflow"
	"github.com/archie-platform/archie-core/internal/gateway"
	"github.com/archie-platform/archie-core/internal/logging"
	"github.com/archie-platform/archie-core/internal/taskstate"
)

type chatTaskControllerAdapter struct {
	taskByID func(context.Context, int64) (*workflow.Task, error)
	act      func(context.Context, *string, taskactions.Actor, int64, taskstate.Action, taskactions.ActionPayload) error
}

func (a chatTaskControllerAdapter) ChatTaskStatus(ctx context.Context, taskID int64) (gateway.ChatTaskStatus, bool, error) {
	task, err := a.taskByID(ctx, taskID)
	if err != nil {
		return gateway.ChatTaskStatus{}, false, err
	}
	if task == nil {
		return gateway.ChatTaskStatus{}, false, nil
	}
	if !task.IsForgeBacked() {
		return gateway.ChatTaskStatus{Status: task.Status, Identity: task.Identity}, true, nil
	}
	return gateway.ChatTaskStatus{}, false, fmt.Errorf("task %d is not chat-originated", taskID)
}

func (a chatTaskControllerAdapter) ApproveChatTask(ctx context.Context, taskID int64, actor taskactions.Actor) error {
	// /approve carries no selection syntax, so the review gate answer posts
	// every offered finding.
	return a.apply(ctx, taskID, actor, taskstate.ActionApprove)
}

// CancelChatTask declines the task through the task-action service, whose
// daemon end also stops the run in flight. A store-only write leaves the agent
// running.
func (a chatTaskControllerAdapter) CancelChatTask(ctx context.Context, taskID int64, actor taskactions.Actor) error {
	return a.apply(ctx, taskID, actor, taskstate.ActionReject)
}

func (a chatTaskControllerAdapter) apply(ctx context.Context, taskID int64, actor taskactions.Actor, action taskstate.Action) error {
	if a.act == nil {
		return fmt.Errorf("task %s is unavailable", action)
	}
	var scope *string
	if !taskactions.ActsForOperator(string(actor.Identity)) {
		id := string(actor.Identity)
		scope = &id
	}
	return a.act(ctx, scope, actor, taskID, action, taskactions.ActionPayload{})
}

// chatTaskListerAdapter gives the gateway a read view of an identity's tasks.
// gateway deliberately does not import the task store, so the projection
// happens here, as it does for the writer and controller adapters below.
type chatTaskListerAdapter struct {
	tasks func(context.Context, int) ([]workflow.Task, error)
	// task reads one task in full. The list projection omits the definition
	// pin, which names the workflow a plan wait's run was compiled from.
	task func(context.Context, int64) (*workflow.Task, error)
}

func (a chatTaskListerAdapter) ListChatTasks(ctx context.Context, identity string, limit int) ([]gateway.ChatTaskSummary, error) {
	all := taskactions.ActsForOperator(identity)
	read := limit
	if !all {
		// Tasks applies its limit across the whole table, so over-read before
		// filtering to this identity.
		read *= taskListOverRead
	}
	rows, err := a.tasks(ctx, read)
	if err != nil {
		return nil, err
	}
	out := make([]gateway.ChatTaskSummary, 0, limit)
	for _, task := range rows {
		if !all && task.Identity != identity {
			continue
		}
		if len(out) >= limit {
			break
		}
		out = append(out, gateway.ChatTaskSummary{
			ID:         task.ID,
			Repo:       task.Owner + "/" + task.Repo,
			Title:      task.Title,
			Status:     task.Status,
			Workflow:   a.chatWorkflow(ctx, task),
			PRNumber:   task.PRNumber,
			Attempt:    task.Attempt,
			ParkReason: task.ParkReason,
			UpdatedAt:  task.UpdatedAt,
		})
	}
	return out, nil
}

// chatWorkflow names the workflow the task's current run was compiled from, so
// what chat shows agrees with the run's own log. A plan approval pre-writes the
// workflow column with the workflow that runs once approved -- one that has not
// started -- so the pinned definition answers there instead. A review wait and
// every other status name the workflow the task is on or will run next.
func (a chatTaskListerAdapter) chatWorkflow(ctx context.Context, task workflow.Task) string {
	if a.task == nil || taskstate.ApprovalKind(task.Status, task.ReviewGate, task.RetryMode) != taskstate.ApprovalPlan {
		return task.Workflow
	}
	full, err := a.task(ctx, task.ID)
	if err != nil || full == nil {
		return task.Workflow
	}
	compiled, ok, err := workflow.PinnedDefinitionID(full)
	if err != nil || !ok {
		return task.Workflow
	}
	return compiled
}

// chatTaskLogReaderAdapter gives the gateway a read view of a task's
// persisted log history without importing internal/logging or the task store
// into the gateway package.
type chatTaskLogReaderAdapter struct {
	tasks    func(context.Context, int64) (*workflow.Task, error)
	taskLogs storecontract.TaskLogStore
}

func (a chatTaskLogReaderAdapter) ReadChatTaskLogs(
	ctx context.Context, identity string, taskID int64, attempt int, q gateway.ChatTaskLogQuery,
) (gateway.ChatTaskLogResult, error) {
	task, err := a.tasks(ctx, taskID)
	if err != nil {
		return gateway.ChatTaskLogResult{}, err
	}
	if task == nil {
		return gateway.ChatTaskLogResult{}, fmt.Errorf("task %d not found", taskID)
	}
	if !taskactions.ActsForOperator(identity) && task.Identity != identity {
		return gateway.ChatTaskLogResult{}, fmt.Errorf("task %d belongs to another identity", taskID)
	}
	if attempt <= 0 {
		attempt = task.Attempt
	}
	page, err := a.taskLogs.TaskLog(ctx, taskID, attempt, logging.Query{
		Component: q.Component, Contains: q.Contains, Levels: q.Levels, Since: q.Since, Until: q.Until, Limit: q.Limit, BeforeID: q.AfterID,
	})
	if err != nil {
		return gateway.ChatTaskLogResult{}, err
	}

	entries := make([]gateway.ChatTaskLogEntry, len(page.Entries))
	for i, e := range page.Entries {
		entries[i] = gateway.ChatTaskLogEntry{
			Time:    e.Time,
			Level:   e.Level,
			Message: e.Message,
			Fields:  e.Fields,
		}
	}
	return gateway.ChatTaskLogResult{
		Entries:       entries,
		Attempt:       attempt,
		Truncated:     page.Truncated,
		Cursor:        page.Cursor,
		MoreAvailable: page.MoreAvailable,
	}, nil
}

func configureTaskCommands(
	router *gateway.Router,
	tasks gateway.TaskCreator,
	controller gateway.TaskController,
	lister gateway.ChatTaskLister,
	identity string,
) {
	router.Tasks = tasks
	router.Controller = controller
	router.TaskLister = lister
	router.Identity = identity
}

// taskListOverRead multiplies the requested limit when rows are filtered by
// identity afterwards.
const taskListOverRead = 5
