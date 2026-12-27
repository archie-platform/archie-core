package httpapi

import (
	"strings"
	"testing"
)

// TestFilter guards the sys_query grammar list pages depend on: conditions
// joined by ^ all apply, = and != compare the whole value, LIKE matches part of
// it, case is ignored, and a bad condition or an unknown field is refused with
// the fields the list offers rather than silently returning nothing.
func TestFilter(t *testing.T) {
	type row struct{ name, state string }
	rows := []row{{"reversibility", "running"}, {"precedent", "failed"}, {"freeze", "disabled"}}
	fields := Fields[row]{
		"name":  func(r row) string { return r.name },
		"state": func(r row) string { return r.state },
	}
	tests := []struct {
		name    string
		query   string
		want    []string
		wantErr string
	}{
		{name: "no filter keeps every row", query: "", want: []string{"reversibility", "precedent", "freeze"}},
		{name: "equals keeps the matching row", query: "state=failed", want: []string{"precedent"}},
		{name: "equals ignores case", query: "state=FAILED", want: []string{"precedent"}},
		{name: "not equals drops the matching row", query: "state!=running", want: []string{"precedent", "freeze"}},
		{name: "LIKE matches part of the value", query: "nameLIKEeced", want: []string{"precedent"}},
		{name: "LIKE ignores case", query: "nameLIKEECE", want: []string{"precedent"}},
		{name: "conditions joined by ^ all apply", query: "nameLIKEe^state=disabled", want: []string{"freeze"}},
		{name: "spaces around a condition are ignored", query: " state = disabled ", want: []string{"freeze"}},
		{name: "a value may contain an equals sign", query: "name=precedent=x", want: nil},
		{name: "unknown field is refused with the fields on offer", query: "stat=running", wantErr: `"stat" is not a field here; filter on name, state`},
		{name: "a field name outside ASCII keeps its offset", query: "ıxLIKEa", wantErr: `"ıx" is not a field here`},
		{name: "no operator is refused", query: "running", wantErr: `"running" has no operator`},
		{name: "an empty condition is refused", query: "state=running^", wantErr: "an empty condition"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Filter(tt.query, fields, rows)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Filter(%q) error = %v, want %q", tt.query, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Filter(%q) error = %v", tt.query, err)
			}
			names := make([]string, 0, len(got))
			for _, r := range got {
				names = append(names, r.name)
			}
			if strings.Join(names, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("Filter(%q) = %v, want %v", tt.query, names, tt.want)
			}
		})
	}
}

// TestSQLWhere guards #28's SQL translation boundary: only allowlisted column
// expressions are emitted, values are always bound as positional parameters,
// LIKE wildcards are escaped, and unknown fields fail closed.
func TestSQLWhere(t *testing.T) {
	cols := SQLColumns{
		"state": "r.state",
		"error": "coalesce(r.error, '')",
	}
	tests := []struct {
		name        string
		conds       []Condition
		nextArg     int
		wantClauses []string
		wantArgs    []any
		wantErr     bool
	}{
		{
			name:    "empty conditions produce no clauses",
			nextArg: 2,
		},
		{
			name: "translates =, != and LIKE with escaped wildcards and sequential placeholders",
			conds: []Condition{
				{Field: "state", Op: OpEqual, Value: "running"},
				{Field: "state", Op: OpNotEqual, Value: "failed"},
				{Field: "error", Op: OpLike, Value: `100%_done\ok`},
			},
			nextArg: 6,
			wantClauses: []string{
				"lower(r.state) = lower($6)",
				"lower(r.state) <> lower($7)",
				`lower(coalesce(r.error, '')) LIKE lower($8) ESCAPE '\'`,
			},
			wantArgs: []any{"running", "failed", `%100\%\_done\\ok%`},
		},
		{
			name:    "rejects field outside allowlist",
			conds:   []Condition{{Field: "org_id", Op: OpEqual, Value: "other"}},
			nextArg: 2,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clauses, args, err := SQLWhere(tt.conds, cols, tt.nextArg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("SQLWhere() err = %v, wantErr = %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if strings.Join(clauses, " AND ") != strings.Join(tt.wantClauses, " AND ") {
				t.Fatalf("clauses = %v, want %v", clauses, tt.wantClauses)
			}
			if len(args) != len(tt.wantArgs) {
				t.Fatalf("args = %v, want %v", args, tt.wantArgs)
			}
			for i := range args {
				if args[i] != tt.wantArgs[i] {
					t.Fatalf("arg[%d] = %v, want %v", i, args[i], tt.wantArgs[i])
				}
			}
		})
	}
}
