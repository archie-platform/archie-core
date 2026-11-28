package events

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/archie-platform/archie-core/modules/events/internal/store"
)

// TestEvaluateEndCondition guards automatic retirement rules for schedules:
// schedules retire when until passes, done is set, max_runs is reached, or
// clean_runs_consecutive consecutive runs succeed.
func TestEvaluateEndCondition(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Minute)
	future := now.Add(time.Hour)

	tests := []struct {
		name string
		cond jsontext.Value
		runs []store.ScheduleRun
		want bool
	}{
		{
			name: "empty end condition does not retire",
			cond: jsontext.Value(`{}`),
			want: false,
		},
		{
			name: "until in the past retires",
			cond: jsontext.Value(`{"until":"` + past.Format(time.RFC3339) + `"}`),
			want: true,
		},
		{
			name: "until in the future stays armed",
			cond: jsontext.Value(`{"until":"` + future.Format(time.RFC3339) + `"}`),
			want: false,
		},
		{
			name: "max runs ignores skipped slots",
			cond: jsontext.Value(`{"max_runs":2}`),
			runs: []store.ScheduleRun{
				{Result: store.ScheduleRunSkipped},
				{Result: store.ScheduleRunSucceeded},
			},
			want: false,
		},
		{
			name: "max runs reached retires",
			cond: jsontext.Value(`{"max_runs":2}`),
			runs: []store.ScheduleRun{
				{Result: store.ScheduleRunSucceeded},
				{Result: store.ScheduleRunFailed},
			},
			want: true,
		},
		{
			name: "clean consecutive runs resets on failure",
			cond: jsontext.Value(`{"clean_runs_consecutive":2}`),
			runs: []store.ScheduleRun{
				{Result: store.ScheduleRunSucceeded},
				{Result: store.ScheduleRunFailed},
				{Result: store.ScheduleRunSucceeded},
				{Result: store.ScheduleRunSucceeded},
			},
			want: false,
		},
		{
			name: "clean consecutive runs met retires",
			cond: jsontext.Value(`{"clean_runs_consecutive":3}`),
			runs: []store.ScheduleRun{
				{Result: store.ScheduleRunSkipped},
				{Result: store.ScheduleRunSucceeded},
				{Result: store.ScheduleRunSucceeded},
				{Result: store.ScheduleRunSucceeded},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EvaluateEndCondition(tt.cond, tt.runs, now); got != tt.want {
				t.Fatalf("EvaluateEndCondition = %v, want %v", got, tt.want)
			}
		})
	}
}
