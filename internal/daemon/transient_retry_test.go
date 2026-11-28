package daemon

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/archie-platform/archie-core/internal/domain/storecontract"
	"github.com/archie-platform/archie-core/internal/domain/workflow"
	workflowtask "github.com/archie-platform/archie-core/internal/domain/workflow/task"
	"github.com/archie-platform/archie-core/internal/taskstate"
)

type retryStore struct {
	storecontract.TaskStore
	parked  []workflow.Task
	retried []int64
}

func (s *retryStore) TasksPage(context.Context, storecontract.TaskPage) ([]workflow.Task, error) {
	return s.parked, nil
}

func (s *retryStore) TaskByID(_ context.Context, id int64) (*workflow.Task, error) {
	return &workflow.Task{ID: id}, nil
}

func (s *retryStore) RetryTask(_ context.Context, id int64, _, _, _ string, _ workflowtask.Resume, _ bool) error {
	s.retried = append(s.retried, id)
	return nil
}

func TestRetryTransientParks(t *testing.T) {
	old := time.Now().Add(-24 * time.Hour)
	store := &retryStore{parked: []workflow.Task{
		{ID: 1, ParkClass: taskstate.ParkTransient, UpdatedAt: old},
		{ID: 2, ParkClass: taskstate.ParkTransient, UpdatedAt: time.Now()},
		{ID: 3, ParkClass: taskstate.ParkNeedsDecision, UpdatedAt: old},
		{ID: 4, ParkClass: taskstate.ParkTransient, RetryCount: taskstate.MaxTransientRetries, UpdatedAt: old},
	}}
	d := wired(&Daemon{Store: store, Log: slog.New(slog.DiscardHandler)})
	d.retryTransientParks(t.Context())
	if len(store.retried) != 1 || store.retried[0] != 1 {
		t.Fatalf("retried = %v, want only task 1 (due, transient, retries left)", store.retried)
	}
}
