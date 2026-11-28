package audit

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"testing"

	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/governance"
)

type fakeTxRecorder struct {
	err    error
	logged *int
}

func (f fakeTxRecorder) RecordTx(context.Context, sqlx.ExecerContext, Event) (func(), error) {
	if f.err != nil {
		return nil, f.err
	}
	return func() { *f.logged++ }, nil
}

// TestBatchFailsTheChangeWhenTheAuditWriteFails guards the rule that a change
// never commits without its audit row: a failed audit write is returned so the
// caller's transaction rolls back, and a log line is emitted only for a row
// that committed.
func TestBatchFailsTheChangeWhenTheAuditWriteFails(t *testing.T) {
	errWrite := errors.New("insert failed")
	tests := []struct {
		name       string
		recorder   func(logged *int) TxRecorder
		wantErr    error
		wantLogged int
	}{
		{"a failed write is returned", func(l *int) TxRecorder { return fakeTxRecorder{err: errWrite, logged: l} }, errWrite, 0},
		{"a written row is logged after the commit", func(l *int) TxRecorder { return fakeTxRecorder{logged: l} }, nil, 1},
		{"no recorder records nothing", func(*int) TxRecorder { return nil }, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logged := 0
			b := NewBatch(tt.recorder(&logged))
			err := b.Record(t.Context(), nil, Event{})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Record error = %v, want %v", err, tt.wantErr)
			}
			if logged != 0 {
				t.Fatalf("logged %d lines before the commit, want 0", logged)
			}
			b.Committed()
			if logged != tt.wantLogged {
				t.Fatalf("logged %d lines after the commit, want %d", logged, tt.wantLogged)
			}
		})
	}
}

// TestChangeEventRecordsBeforeAndAfterAndTheActor guards the shape every module
// relies on: Detail holds the values given, omits the side a create or delete
// lacks, and names an agent over the principal it runs as.
func TestChangeEventRecordsBeforeAndAfterAndTheActor(t *testing.T) {
	user := governance.Principal{IdentityID: "person-1", Kind: governance.KindUser}
	tests := []struct {
		name       string
		ctx        func(context.Context) context.Context
		before     any
		after      any
		wantDetail string
		wantActor  string
		wantKind   string
	}{
		{
			"an update keeps both sides", func(c context.Context) context.Context { return governance.WithPrincipal(c, user) },
			map[string]int{"v": 1},
			map[string]int{"v": 2},
			`{"after":{"v":2},"before":{"v":1}}`, "person-1", "user",
		},
		{
			"a create has no before", func(c context.Context) context.Context { return governance.WithPrincipal(c, user) },
			nil,
			map[string]int{"v": 1},
			`{"after":{"v":1}}`, "person-1", "user",
		},
		{
			"a delete has no after", func(c context.Context) context.Context { return c },
			map[string]int{"v": 1},
			nil, `{"before":{"v":1}}`, string(governance.SystemID), "system",
		},
		{
			"an agent wins over its principal", func(c context.Context) context.Context {
				return WithAgent(governance.WithPrincipal(c, user), "run-9")
			},
			nil,
			map[string]int{"v": 1},
			`{"after":{"v":1}}`, "run-9", "agent",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := ChangeEvent(tt.ctx(t.Context()), "runs", "update", "workflow", "w-1", tt.before, tt.after)
			raw, err := json.Marshal(e.Detail, json.Deterministic(true))
			if err != nil {
				t.Fatal(err)
			}
			if got := string(jsontext.Value(raw)); got != tt.wantDetail {
				t.Fatalf("detail = %s, want %s", got, tt.wantDetail)
			}
			if e.ActorID != tt.wantActor || e.ActorKind != tt.wantKind {
				t.Fatalf("actor = %s/%s, want %s/%s", e.ActorID, e.ActorKind, tt.wantActor, tt.wantKind)
			}
			if e.Category != "runs" || e.ResourceKind != "workflow" || e.ResourceID != "w-1" || e.Outcome != "success" {
				t.Fatalf("event = %+v", e)
			}
		})
	}
}
