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

// TestLocalToolsEnforceReadOnlyAndTestProtection guards the sandbox agent's
// local tool boundaries: read-only steps expose neither write/edit nor shell,
// and test-protected steps refuse writes to test files while allowing source
// file writes.
func TestLocalToolsEnforceReadOnlyAndTestProtection(t *testing.T) {
	dir := t.TempDir()

	ro, err := localTools(dir, true, false)
	if err != nil {
		t.Fatalf("localTools readOnly: %v", err)
	}
	for _, forbidden := range []string{"write", "edit", "shell"} {
		if _, ok := ro[forbidden]; ok {
			t.Errorf("read-only tool set unexpectedly exposes %q", forbidden)
		}
	}
	for _, allowed := range []string{"read", "grep", "find"} {
		if _, ok := ro[allowed]; !ok {
			t.Errorf("read-only tool set missing %q", allowed)
		}
	}

	prot, err := localTools(dir, false, true)
	if err != nil {
		t.Fatalf("localTools protectTests: %v", err)
	}
	if _, err := prot["write"].Execute(t.Context(), `{"path":"cart_test.go","content":"package x\n"}`); err == nil {
		t.Fatal("write to test file succeeded under protectTests")
	}
	if _, err := prot["write"].Execute(t.Context(), `{"path":"cart.go","content":"package x\n"}`); err != nil {
		t.Fatalf("write to non-test file failed under protectTests: %v", err)
	}
}
