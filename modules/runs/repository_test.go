package runs

import (
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// TestRepositoryOfReadsTheRunInput guards the repository input's shape: an
// object naming a source, or an owner and repo, is a repository; anything
// else is refused rather than mounted as an empty workspace.
func TestRepositoryOfReadsTheRunInput(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantOK  bool
		wantErr string
		wantSrc string
	}{
		{"null input", `null`, false, "", ""},
		{"no repository key", `{"event": {}}`, false, "", ""},
		{"source", `{"repository": {"source": "https://forge.example/acme/app.git", "ref": "main"}}`, true, "", "https://forge.example/acme/app.git"},
		{"owner and repo", `{"repository": {"owner": "acme", "repo": "app", "issue_number": 42}}`, true, "", "acme/app"},
		{"empty object", `{"repository": {}}`, false, "a repository needs", ""},
		{"owner without repo", `{"repository": {"owner": "acme"}}`, false, "a repository needs", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, ok, err := repositoryOf(jsontext.Value(tt.input))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("repositoryOf: %v", err)
			}
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if ok && repo.source() != tt.wantSrc {
				t.Errorf("source = %q, want %q", repo.source(), tt.wantSrc)
			}
		})
	}
}

// TestCheckRepositoryMatchesTheDeclaredMode guards that a run's repository
// matches the workflow's declared mode: required needs one, none refuses one.
// It also guards the key the run holds while it executes, which is what makes
// two runs that work one repository take turns rather than each spelling.
func TestCheckRepositoryMatchesTheDeclaredMode(t *testing.T) {
	doc := func(mode string) Document {
		d, err := ParseDocument(t.Context(), `workflow({ repository: "`+mode+`" }, async () => { await tools.notify({ title: "t" }); });`)
		if err != nil {
			t.Fatalf("ParseDocument: %v", err)
		}
		return d
	}
	withRepo := jsontext.Value(`{"repository": {"owner": "acme", "repo": "app"}}`)
	without := jsontext.Value(`{"event": {}}`)
	tests := []struct {
		name    string
		mode    string
		input   jsontext.Value
		wantErr string
		wantKey string
	}{
		{"required without a repository starts, the task path attaches one", "required", without, "", ""},
		{"required with a repository starts", "required", withRepo, "", "acme/app"},
		{"an owner and repo in another case names the same repository", "required", jsontext.Value(`{"repository": {"owner": "Acme", "repo": "App"}}`), "", "acme/app"},
		{"a source names the repository it clones", "required", jsontext.Value(`{"repository": {"source": "https://forge.test/acme/app.git"}}`), "", "https://forge.test/acme/app.git"},
		{"none with a repository is refused", "none", withRepo, "declares no repository", ""},
		{"none without a repository starts", "none", without, "", ""},
		{"optional takes either", "optional", without, "", ""},
		{"optional with a repository starts", "optional", withRepo, "", "acme/app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, err := checkRepository(doc(tt.mode), tt.input)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("checkRepository: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if key != tt.wantKey {
				t.Errorf("key = %q, want %q", key, tt.wantKey)
			}
		})
	}
}

// TestSandboxPolicyMountsTheRunsRepository guards that a sandboxed agent step
// starts with the run's repository as its workspace and the task brief in the
// environment, and without either when the run names no repository.
func TestSandboxPolicyMountsTheRunsRepository(t *testing.T) {
	rc := &Context{run: store.Run{ID: uuid.New(), OrgID: "org", Workflow: "fix-disk"}}
	p := &progress{}
	model := governance.Model{Model: "m", Class: "chat", BaseURL: "http://models"}
	settings := sandboxAgentSettings{Mission: "free the disk"}

	repo := Repository{Owner: "acme", Repo: "app", Ref: "main", Number: 42, Title: "disk full"}
	pol, err := sandboxPolicy(rc, p, "step-1", 0, settings, "", 30, model, repo, true)
	if err != nil {
		t.Fatalf("sandboxPolicy: %v", err)
	}
	if pol.Workspace.Source != "acme/app" || pol.Workspace.Ref != "main" {
		t.Errorf("workspace = %+v, want source acme/app ref main", pol.Workspace)
	}
	raw := pol.Env["ARCHIE_TASK_BRIEF"]
	if !strings.Contains(raw, `"run_id"`) || !strings.Contains(raw, `"repo":"app"`) || !strings.Contains(raw, `"issue_number":42`) {
		t.Errorf("task brief env = %q, want the run, repo and issue", raw)
	}

	pol, err = sandboxPolicy(rc, p, "step-1", 0, settings, "", 30, model, Repository{}, false)
	if err != nil {
		t.Fatalf("sandboxPolicy: %v", err)
	}
	if pol.Workspace.Source != "" || pol.Workspace.Ref != "" {
		t.Errorf("workspace = %+v, want none", pol.Workspace)
	}
	if _, ok := pol.Env["ARCHIE_TASK_BRIEF"]; ok {
		t.Error("task brief env set without a repository")
	}
}
