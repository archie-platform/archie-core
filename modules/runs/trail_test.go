package runs

import (
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
)

// TestRecentRunsInputFilter guards that every filter a run list accepts reaches
// the store's query: dry runs are listed with live ones unless the query picks
// one, and a window is read as RFC 3339 so "today's runs" is a query the store
// answers before the limit counts rows.
func TestRecentRunsInputFilter(t *testing.T) {
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	until := since.Add(24 * time.Hour)
	workflow := uuid.New()
	tests := []struct {
		name string
		in   recentRunsInput
		want RunFilter
	}{
		{"no filter keeps dry and live runs", recentRunsInput{Limit: 20}, RunFilter{Limit: 20}},
		{"dry=false keeps live runs only", recentRunsInput{Limit: 20, Dry: "false"}, RunFilter{Limit: 20, Dry: new(false)}},
		{"dry=true keeps dry runs only", recentRunsInput{Limit: 20, Dry: "true"}, RunFilter{Limit: 20, Dry: new(true)}},
		{
			"a window bounds the runs by when they were created",
			recentRunsInput{Limit: 20, Since: "2026-12-01T00:00:00Z", Until: "2026-12-02T00:00:00Z"},
			RunFilter{Limit: 20, Since: &since, Until: &until},
		},
		{
			"workflow_id keeps one workflow's runs",
			recentRunsInput{Limit: 20, WorkflowID: workflow.String()},
			RunFilter{Limit: 20, Workflow: uuid.NullUUID{UUID: workflow, Valid: true}},
		},
		{
			"sys_query predicates reach the store filter",
			recentRunsInput{Limit: 50, SysQuery: "state=running^workflowLIKEtriage"},
			RunFilter{
				Limit: 50,
				Conditions: []httpapi.Condition{
					{Field: "state", Op: httpapi.OpEqual, Value: "running"},
					{Field: "workflow", Op: httpapi.OpLike, Value: "triage"},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.in.filter()
			if err != nil {
				t.Fatalf("filter() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("filter() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestRecentRunsInputFilterRefuses guards that a filter the store cannot apply
// is a refused request rather than a list returned whole: every run shown as if
// it matched reads as the filter having worked.
func TestRecentRunsInputFilterRefuses(t *testing.T) {
	tests := []struct {
		name string
		in   recentRunsInput
	}{
		{"a dry value that is neither true nor false", recentRunsInput{Dry: "maybe"}},
		{"a since that is not RFC 3339", recentRunsInput{Since: "yesterday"}},
		{"an until before its since", recentRunsInput{Since: "2026-12-02T00:00:00Z", Until: "2026-12-01T00:00:00Z"}},
		{"a workflow id that is not a UUID", recentRunsInput{WorkflowID: "workflow"}},
		{"an unknown sys_query field", recentRunsInput{SysQuery: "unknown=1"}},
		{"a malformed sys_query condition", recentRunsInput{SysQuery: "running"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.in.filter()
			var refused huma.StatusError
			if !errors.As(err, &refused) || refused.GetStatus() != http.StatusBadRequest {
				t.Fatalf("filter() error = %v, want a 400", err)
			}
		})
	}
}
