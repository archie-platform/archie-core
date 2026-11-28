package agentboot

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// TaskPayload is the boot-time brief written to <workspace>/.git/task.json
// before the sandbox starts.
type TaskPayload struct {
	ID       int64    `json:"id"`
	Owner    string   `json:"owner"`
	Repo     string   `json:"repo"`
	Number   int      `json:"issue_number"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Labels   []string `json:"labels"`
	Workflow string   `json:"workflow"`
	Branch   string   `json:"branch,omitempty"`
	Plan     string   `json:"plan,omitempty"`
	// Inputs are the workflow inputs a binding assigned, as structured data.
	Inputs map[string]any `json:"inputs,omitempty"`
}

// WriteTaskJSON writes the task payload to <workspace>/.git/task.json, where
// it is never committed.
func WriteTaskJSON(workspace string, payload TaskPayload) error {
	if workspace == "" {
		return fmt.Errorf("task.json: empty workspace path")
	}
	if info, err := os.Stat(workspace); err != nil {
		return fmt.Errorf("task.json: workspace %s: %w", workspace, err)
	} else if !info.IsDir() {
		return fmt.Errorf("task.json: workspace %s is not a directory", workspace)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	gitDir := filepath.Join(workspace, ".git")
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		return fmt.Errorf("task.json: %w", err)
	}
	return os.WriteFile(filepath.Join(gitDir, "task.json"), data, 0o644) //nolint:gosec // G306: the task container reads its brief as another user.
}

// TaskID reads the daemon-owned boot brief at <mountDir>/.git/task.json.
// The brief is mandatory: every worker belongs to exactly one daemon-created
// task container, so missing, unreadable, malformed, or invalid metadata is a
// startup error rather than permission to consume work for another task.
func TaskID(mountDir string) (int64, error) {
	path := filepath.Join(mountDir, ".git", "task.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read mandatory task boot metadata %s: %w", path, err)
	}

	var payload TaskPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return 0, fmt.Errorf("decode %s: %w", path, err)
	}
	if payload.ID <= 0 {
		return 0, fmt.Errorf("decode %s: task ID must be positive, got %d", path, payload.ID)
	}
	return payload.ID, nil
}
