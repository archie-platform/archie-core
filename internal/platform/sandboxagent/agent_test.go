package sandboxagent

import (
	"os"
	"path/filepath"
	"testing"
)

// TestWriteTaskBriefLandsInGitDir guards the boot brief's path and mode: it is
// written to <workdir>/.git/task.json, never the worktree root, and invalid
// JSON is a startup error.
func TestWriteTaskBriefLandsInGitDir(t *testing.T) {
	dir := t.TempDir()
	if err := writeTaskBrief(dir, `{"run_id":"abc","repo":"app"}`); err != nil {
		t.Fatalf("writeTaskBrief: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, ".git", "task.json"))
	if err != nil {
		t.Fatalf("read brief: %v", err)
	}
	if string(raw) != `{"run_id":"abc","repo":"app"}` {
		t.Errorf("brief = %q", raw)
	}
	info, err := os.Stat(filepath.Join(dir, ".git", "task.json"))
	if err != nil {
		t.Fatalf("stat brief: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("brief mode = %o, want 600", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dir, "task.json")); !os.IsNotExist(err) {
		t.Errorf("brief at worktree root: %v", err)
	}
	if err := writeTaskBrief(dir, `{nope`); err == nil {
		t.Error("invalid JSON accepted")
	}
}
