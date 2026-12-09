package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	json "encoding/json/v2"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

type modelCallStubConnector struct {
	row []driver.Value
}

func (c *modelCallStubConnector) Connect(context.Context) (driver.Conn, error) {
	return &modelCallStubConn{row: c.row}, nil
}

func (*modelCallStubConnector) Driver() driver.Driver { return nil }

type modelCallStubConn struct {
	row []driver.Value
}

func (*modelCallStubConn) Prepare(string) (driver.Stmt, error) { return nil, nil }
func (*modelCallStubConn) Close() error                        { return nil }
func (*modelCallStubConn) Begin() (driver.Tx, error)           { return nil, nil }

func (c *modelCallStubConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &modelCallStubRows{row: c.row}, nil
}

type modelCallStubRows struct {
	row  []driver.Value
	done bool
}

func (*modelCallStubRows) Columns() []string {
	return []string{"id", "org_id", "purpose", "model", "request", "response", "error", "created_at"}
}

func (*modelCallStubRows) Close() error { return nil }

func (r *modelCallStubRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	copy(dest, r.row)
	r.done = true
	return nil
}

// TestModelCallsHandlesNullResponse guards scanning nullable JSONB responses on
// failed first-run model calls so GET /api/first-run does not fail when
// proposals.model_calls.response is SQL NULL.
func TestModelCallsHandlesNullResponse(t *testing.T) {
	callID := uuid.New()
	now := time.Now().UTC().Truncate(time.Second)

	tests := []struct {
		name         string
		responseCol  driver.Value
		errCol       string
		wantResponse string
		wantOmitted  bool
	}{
		{
			name:        "failed call with SQL NULL response",
			responseCol: nil,
			errCol:      "call the model: timeout",
			wantOmitted: true,
		},
		{
			name:         "completed call with JSON response",
			responseCol:  []byte(`{"items":[]}`),
			wantResponse: `{"items":[]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := []driver.Value{
				callID.String(),
				"default",
				"first-run-drafting",
				"test-model",
				[]byte(`{"prompt":"hi"}`),
				tt.responseCol,
				tt.errCol,
				now,
			}
			sqlDB := sql.OpenDB(&modelCallStubConnector{row: row})
			t.Cleanup(func() {
				_ = sqlDB.Close()
			})

			s := New(sqlx.NewDb(sqlDB, "pgx"))
			got, err := s.ModelCalls(t.Context(), "default", "first-run-drafting", 10)
			if err != nil {
				t.Fatalf("ModelCalls error = %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("len(ModelCalls) = %d, want 1", len(got))
			}

			raw, err := json.Marshal(got[0])
			if err != nil {
				t.Fatalf("json.Marshal(ModelCall) error = %v", err)
			}
			if tt.wantOmitted {
				if len(got[0].Response) != 0 {
					t.Fatalf("Response = %q, want empty", got[0].Response)
				}
				if strings.Contains(string(raw), `"response"`) {
					t.Fatalf("marshaled ModelCall = %s, want \"response\" omitted", raw)
				}
				return
			}
			if string(got[0].Response) != tt.wantResponse {
				t.Fatalf("Response = %q, want %q", got[0].Response, tt.wantResponse)
			}
		})
	}
}
