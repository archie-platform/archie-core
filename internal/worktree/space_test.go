package worktree

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAwaitSpace(t *testing.T) {
	tests := []struct {
		name    string
		reports []uint64
		// wait is generous where the space recovers, so a loaded host
		// cannot run out the deadline before the fake's later reports.
		wait    time.Duration
		wantErr error
	}{
		{"enough at once", []uint64{10}, 5 * time.Second, nil},
		{"low then recovers", []uint64{1, 1, 10}, 5 * time.Second, nil},
		{"stays low", []uint64{1}, 20 * time.Millisecond, ErrDiskLow},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			free := func() (uint64, error) {
				i := min(calls, len(tt.reports)-1)
				calls++
				return tt.reports[i], nil
			}
			err := AwaitSpace(context.Background(), free, 5, time.Millisecond, tt.wait)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}
