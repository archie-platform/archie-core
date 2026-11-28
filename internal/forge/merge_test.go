package forge

import (
	"context"
	"errors"
	"testing"
)

type mergeForge struct {
	Forge
	mergeErr, stateErr error
	state              string
}

func (f mergeForge) MergePR(context.Context, string, string, int) error { return f.mergeErr }

func (f mergeForge) PRState(context.Context, string, string, int) (string, error) {
	return f.state, f.stateErr
}

// TestMergeOrConfirm guards the Merge action returning a conflict for a pull
// request that was already merged on the forge, leaving the task In review.
func TestMergeOrConfirm(t *testing.T) {
	refused := errors.New("forge did not merge it")
	tests := []struct {
		name    string
		give    mergeForge
		wantErr bool
	}{
		{name: "merge succeeds", give: mergeForge{}},
		{name: "refused but already merged", give: mergeForge{mergeErr: refused, state: "merged"}},
		{name: "refused and still open", give: mergeForge{mergeErr: refused, state: "open"}, wantErr: true},
		{name: "refused and closed", give: mergeForge{mergeErr: refused, state: "closed"}, wantErr: true},
		{name: "refused and state unreadable", give: mergeForge{mergeErr: refused, stateErr: errors.New("down")}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := MergeOrConfirm(t.Context(), tt.give, "o", "r", 1)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && !errors.Is(err, refused) {
				t.Fatalf("err = %v, want it to wrap the refusal", err)
			}
		})
	}
}
