package signedoci

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The freshness mark never goes backwards, and a mark that exists but does
// not parse fails closed rather than opening a replay window.
func TestFileFreshness(t *testing.T) {
	path := filepath.Join(t.TempDir(), "freshness.json")
	mark := &FileFreshness{Path: path}
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	jan2 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

	newest, err := mark.Newest(t.Context())
	if err != nil {
		t.Fatalf("Newest with no file: %v", err)
	}
	if !newest.IsZero() {
		t.Fatalf("Newest with no file = %s; want the zero time", newest.Format(time.RFC3339))
	}
	if err := mark.Accept(t.Context(), jan1); err != nil {
		t.Fatalf("Accept jan1: %v", err)
	}
	if err := mark.Accept(t.Context(), jan2); err != nil {
		t.Fatalf("Accept jan2: %v", err)
	}
	if err := mark.Accept(t.Context(), jan1); err != nil {
		t.Fatalf("Accept jan1 again: %v", err)
	}
	if newest, err = mark.Newest(t.Context()); err != nil {
		t.Fatalf("Newest: %v", err)
	}
	if !newest.Equal(jan2) {
		t.Fatalf("Newest = %s; want %s", newest.Format(time.RFC3339), jan2.Format(time.RFC3339))
	}

	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mark.Newest(t.Context()); err == nil {
		t.Fatal("Newest over a corrupt mark: err = nil, want an error")
	}
}
