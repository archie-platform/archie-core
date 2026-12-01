package archiegateway

import (
	"context"
	"testing"

	"github.com/archie-platform/archie-core/internal/domain/identity"
	"github.com/archie-platform/archie-core/internal/domain/storecontract"
	"github.com/archie-platform/archie-core/internal/domain/taskactions"
	"github.com/archie-platform/archie-core/internal/domain/workflow"
	"github.com/archie-platform/archie-core/internal/gateway"
	"github.com/archie-platform/archie-core/internal/logging"
	"github.com/archie-platform/archie-core/internal/taskstate"
)

type emptyTaskLogs struct{ storecontract.TaskLogStore }

func (emptyTaskLogs) TaskLog(context.Context, int64, int, logging.Query) (logging.TaskLogPage, error) {
	return logging.TaskLogPage{}, nil
}

// TestChatTaskScope pins the chat grant boundary: the operator profile sees
// and approves every task, and any other identity only its own.
func TestChatTaskScope(t *testing.T) {
	operator := string(identity.OperatorID())
	tasks := []workflow.Task{{ID: 1, Identity: "alice"}, {ID: 2, Identity: "bob"}}
	byID := func(_ context.Context, id int64) (*workflow.Task, error) {
		for i := range tasks {
			if tasks[i].ID == id {
				return &tasks[i], nil
			}
		}
		return nil, nil
	}
	tests := []struct {
		name      string
		chat      string
		wantScope *string
		otherLogs bool
	}{
		{name: "operator acts for every task", chat: operator, otherLogs: true},
		{name: "an identity acts only on its own", chat: "alice", wantScope: new("alice")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var scope *string
			controller := chatTaskControllerAdapter{act: func(_ context.Context, s *string, _ taskactions.Actor, _ int64, _ taskstate.Action, _ taskactions.ActionPayload) error {
				scope = s
				return nil
			}}
			if err := controller.ApproveChatTask(t.Context(), 2, taskactions.Actor{Identity: identity.IdentityID(tt.chat)}); err != nil {
				t.Fatalf("approve: %v", err)
			}
			if (scope == nil) != (tt.wantScope == nil) || (scope != nil && *scope != *tt.wantScope) {
				t.Fatalf("approve scope = %v, want %v", scope, tt.wantScope)
			}

			reader := chatTaskLogReaderAdapter{tasks: byID, taskLogs: emptyTaskLogs{}}
			_, err := reader.ReadChatTaskLogs(t.Context(), tt.chat, 2, 0, gateway.ChatTaskLogQuery{})
			if refused := err != nil && err.Error() == "task 2 belongs to another identity"; refused == tt.otherLogs {
				t.Fatalf("reading another identity's logs: err = %v, want allowed=%v", err, tt.otherLogs)
			}
		})
	}
}

// A chat cancel must reach the task-action service, whose daemon end holds the
// running task's context; a store-only cancel leaves the agent running.
func TestCancelChatTaskGoesThroughTaskActions(t *testing.T) {
	tests := []struct {
		name string
		chat string
		want *string
	}{
		{name: "scoped identity", chat: "alice", want: new("alice")},
		{name: "operator is unscoped", chat: string(identity.OperatorID())},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int
			var scope *string
			var action taskstate.Action
			controller := chatTaskControllerAdapter{
				act: func(_ context.Context, s *string, _ taskactions.Actor, _ int64, a taskstate.Action, _ taskactions.ActionPayload) error {
					calls++
					scope = s
					action = a
					return nil
				},
			}
			if err := controller.CancelChatTask(t.Context(), 7, taskactions.ActorFromScope(tt.chat)); err != nil {
				t.Fatalf("cancel: %v", err)
			}
			if calls != 1 || action != taskstate.ActionReject {
				t.Fatalf("task-action calls = %d, action = %q; want 1, reject", calls, action)
			}
			if (scope == nil) != (tt.want == nil) || (scope != nil && *scope != *tt.want) {
				t.Fatalf("scope = %v, want %v", scope, tt.want)
			}
		})
	}
}
