package logging

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLogLineIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "attempt.jsonl")
	first := "{\"level\":\"INFO\",\"msg\":\"started\"}\n"
	second := "{\"level\":\"ERROR\",\"msg\":\"failed\"}\n"
	if err := os.WriteFile(path, []byte(first+second), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		query  Query
		before int64
		want   []int64
	}{
		{"all", Query{Limit: 10}, 0, []int64{int64(len(first)), int64(len(first + second))}},
		{"filtered", Query{Limit: 10, Levels: []string{"ERROR"}}, 0, []int64{int64(len(first + second))}},
		{"older", Query{Limit: 10}, int64(len(first)), []int64{int64(len(first))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := PageBefore(path, tc.query, tc.before)
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Entries) != len(tc.want) {
				t.Fatalf("entries = %d, want %d", len(page.Entries), len(tc.want))
			}
			for i, want := range tc.want {
				if page.Entries[i].ID != want {
					t.Fatalf("entry ID = %d, want %d", page.Entries[i].ID, want)
				}
			}
		})
	}
}
