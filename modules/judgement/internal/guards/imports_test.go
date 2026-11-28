package guards_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

const guardContext = "github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"

// TestGuardImportsDoNotGrow guards the separation of compiled guards: each one
// imports only the standard library, the guard context and the pure libraries
// listed here. A guard that needs another import fails this test, so widening
// what a guard can reach is a reviewed edit to this table and never a side
// effect of another change.
func TestGuardImportsDoNotGrow(t *testing.T) {
	allowed := map[string][]string{
		"cost":          {"context", "fmt", "time", "github.com/google/uuid", guardContext},
		"freeze":        {"context", "fmt", guardContext},
		"impact":        {"context", "fmt", "slices", guardContext},
		"precedent":     {"context", "fmt", "github.com/google/uuid", guardContext},
		"provenance":    {"context", "encoding/json/jsontext", "encoding/json/v2", "fmt", "strings", "github.com/google/uuid", guardContext},
		"reversibility": {"context", "errors", guardContext},
		"timing":        {"context", "fmt", "time", guardContext},
	}
	dirs, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if !d.IsDir() || d.Name() == "guard" {
			continue
		}
		want, ok := allowed[d.Name()]
		if !ok {
			t.Errorf("guard %q has no import allow-list in this test", d.Name())
			continue
		}
		got := importsOf(t, d.Name())
		for _, imp := range got {
			if !slices.Contains(want, imp) {
				t.Errorf("guard %q imports %q, which is not in its allow-list", d.Name(), imp)
			}
		}
	}
}

func importsOf(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range parsed.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, path)
		}
	}
	return out
}
