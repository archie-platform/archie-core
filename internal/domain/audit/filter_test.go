package audit

import (
	"strings"
	"testing"
	"time"
)

func TestFilterNormalize(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	tooMany := make([]string, maxFilterValues+1)
	for i := range tooMany {
		tooMany[i] = string(rune('a' + i))
	}
	tests := []struct {
		name    string
		filter  Filter
		wantErr bool
		check   func(*testing.T, Filter)
	}{
		{
			name:   "empty filter keeps no silent window",
			filter: Filter{},
			check: func(t *testing.T, f Filter) {
				if !f.From.IsZero() || !f.To.IsZero() {
					t.Fatalf("from/to = %v/%v, want zero", f.From, f.To)
				}
			},
		},
		{
			name: "closed vocabularies accept their values",
			filter: Filter{
				Categories: []string{"settings", "access"},
				Severities: []string{"warning"},
				Outcomes:   []string{"denied"},
			},
			check: func(t *testing.T, f Filter) {
				if len(f.Categories) != 2 || f.Severities[0] != "warning" || f.Outcomes[0] != "denied" {
					t.Fatalf("normalized filter = %+v", f)
				}
			},
		},
		{
			name:    "unknown category is refused",
			filter:  Filter{Categories: []string{"billing"}},
			wantErr: true,
		},
		{
			name:    "unknown severity is refused",
			filter:  Filter{Severities: []string{"critical"}},
			wantErr: true,
		},
		{
			name:    "unknown outcome is refused",
			filter:  Filter{Outcomes: []string{"skipped"}},
			wantErr: true,
		},
		{
			name:    "from at or after to is refused",
			filter:  Filter{From: to, To: to},
			wantErr: true,
		},
		{
			name:    "too many repeated values are refused",
			filter:  Filter{Kinds: tooMany},
			wantErr: true,
		},
		{
			name:    "overlong query is refused",
			filter:  Filter{Query: strings.Repeat("x", maxQueryLength+1)},
			wantErr: true,
		},
		{
			name:   "repeated values are trimmed, deduplicated and sorted",
			filter: Filter{Kinds: []string{" zeta ", "alpha", "alpha", ""}},
			check: func(t *testing.T, f Filter) {
				if got := strings.Join(f.Kinds, ","); got != "alpha,zeta" {
					t.Fatalf("kinds = %q, want alpha,zeta", got)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			filter := tt.filter
			err := filter.Normalize()
			if tt.wantErr {
				if err == nil {
					t.Fatal("Normalize() = nil, want an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Normalize() = %v", err)
			}
			if tt.check != nil {
				tt.check(t, filter)
			}
		})
	}
}

func TestFilterHashIsStableForEqualFilters(t *testing.T) {
	t.Parallel()
	a := Filter{Categories: []string{"settings", "access"}, Actor: "sam"}
	b := Filter{Categories: []string{"access", "settings"}, Actor: " sam "}
	if err := a.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := b.Normalize(); err != nil {
		t.Fatal(err)
	}
	if a.Hash() != b.Hash() {
		t.Fatalf("equal filters hash differently: %s != %s", a.Hash(), b.Hash())
	}
	b.Actor = "someone-else"
	if a.Hash() == b.Hash() {
		t.Fatal("a different filter hashes the same")
	}
}
