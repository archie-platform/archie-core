package workflow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/archie-platform/archie-core/internal/domain/workflow/task"
	"github.com/archie-platform/archie-core/internal/forge"
)

type closeForge struct {
	Forger
	closeErr error
	comments int
	labels   []string
}

func (f *closeForge) CloseIssue(context.Context, string, string, int, string) error {
	return f.closeErr
}

func (f *closeForge) Comment(context.Context, string, string, int, string) (int64, error) {
	f.comments++
	return 1, nil
}

func (f *closeForge) SetStateLabel(_ context.Context, _, _ string, _ int, label string, _ []string) error {
	f.labels = append(f.labels, label)
	return nil
}

func TestCloseIssueRefusedForDependenciesRecordsTheDecision(t *testing.T) {
	tests := []struct {
		name         string
		closeErr     error
		wantErr      bool
		wantComments int
		wantLabels   int
	}{
		{name: "closes"},
		{name: "open dependencies are commented and labelled", closeErr: fmt.Errorf("close issue: %w", forge.ErrBlockedByDependencies), wantComments: 1, wantLabels: 1},
		{name: "other failures still park", closeErr: errors.New("forge unreachable"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			forge := &closeForge{closeErr: tt.closeErr}
			tc := &TaskContext{
				Task:  &task.Task{Owner: "acme", Repo: "widgets", IssueNumber: 5},
				Forge: forge,
				Log:   slog.Default(),
			}
			err := closeIssueOrRecordBlock(t.Context(), tc)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if forge.comments != tt.wantComments || len(forge.labels) != tt.wantLabels {
				t.Errorf("comments=%d labels=%v, want %d and %d", forge.comments, forge.labels, tt.wantComments, tt.wantLabels)
			}
		})
	}
}
