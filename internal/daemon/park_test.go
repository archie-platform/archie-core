package daemon

import (
	"context"
	"log/slog"
	"testing"

	"github.com/archie-platform/archie-core/internal/domain/storecontract"
	"github.com/archie-platform/archie-core/internal/domain/workflow"
	"github.com/archie-platform/archie-core/internal/events"
	"github.com/archie-platform/archie-core/internal/taskstate"
)

type parkStore struct {
	storecontract.TaskStore
	err error
}

func (s parkStore) ParkTask(context.Context, int64, string, string, taskstate.ParkClass, taskstate.Blocker) error {
	return s.err
}

func TestEarlyParkRecordsAttempt(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "parked", true: "stale"}[stale], func(t *testing.T) {
			var err error
			if stale {
				err = storecontract.ErrStaleTransition
			}
			bus := events.NewBus()
			defer bus.Close()
			sub := bus.Subscribe(1)
			defer sub.Close()
			d := wired(&Daemon{Store: parkStore{err: err}, Bus: bus, Log: slog.New(slog.DiscardHandler)})
			task := &workflow.Task{ID: 7, Attempt: 3, Owner: "owner", Repo: "repo", Workflow: "implement"}
			d.parkRunningTask(t.Context(), task, "clone authentication failed", taskstate.ParkNeedsDecision)
			select {
			case event := <-sub.C:
				if stale {
					t.Fatal("stale park emitted an event")
				}
				if event.Attempt != 3 || event.Kind != events.KindParked || event.Detail != "clone authentication failed" {
					t.Fatalf("park event = %+v", event)
				}
			default:
				if !stale {
					t.Fatal("early park did not record the attempt")
				}
			}
		})
	}
}
