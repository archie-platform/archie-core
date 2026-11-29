package runs

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
)

// Repository is the repository a run works on, supplied as the run's
// "repository" input: a forge event maps its repo fields onto it, and a
// workflow whose interface says repository: required or optional runs with
// it attached.
type Repository struct {
	// Source is the repository clone URL or source reference the sandbox
	// clones; owner and repo alone leave the forge to resolve it.
	Source string `json:"source,omitempty"`
	Owner  string `json:"owner,omitempty"`
	Repo   string `json:"repo,omitempty"`
	// Ref is the branch, tag or commit to check out; empty is the default
	// branch. Base is what changes are diffed against.
	Ref  string `json:"ref,omitempty"`
	Base string `json:"base,omitempty"`
	// Number, Title and Labels describe the forge issue the run works on.
	Number int      `json:"issue_number,omitzero"`
	Title  string   `json:"title,omitempty"`
	Labels []string `json:"labels,omitempty"`
	// Credential names the read credential the sandbox binds to clone.
	Credential string `json:"credential,omitempty"`
}

// valid rejects a repository reference that can be mounted nowhere.
func (r Repository) valid() error {
	if r.Source == "" && (r.Owner == "" || r.Repo == "") {
		return errors.New("a repository needs a source, or an owner and a repo name")
	}
	return nil
}

// source is the clone reference: the explicit source, else owner/repo.
func (r Repository) source() string {
	if r.Source != "" {
		return r.Source
	}
	return r.Owner + "/" + r.Repo
}

// repositoryOf reads the run's "repository" input. It reports false when the
// run names no repository, and an error when the value isn't an object that
// names one.
func repositoryOf(input jsontext.Value) (Repository, bool, error) {
	if len(input) == 0 || string(input) == "null" {
		return Repository{}, false, nil
	}
	var values map[string]any
	if err := json.Unmarshal(input, &values); err != nil {
		return Repository{}, false, fmt.Errorf("input isn't an object: %w", err)
	}
	raw, ok := values["repository"]
	if !ok || raw == nil {
		return Repository{}, false, nil
	}
	repoJSON, err := json.Marshal(raw)
	if err != nil {
		return Repository{}, false, err
	}
	var repo Repository
	if err := json.Unmarshal(repoJSON, &repo); err != nil {
		return Repository{}, false, fmt.Errorf("repository input: %w", err)
	}
	if err := repo.valid(); err != nil {
		return Repository{}, false, err
	}
	return repo, true, nil
}

// checkRepository refuses a start whose repository contradicts the
// workflow's declared mode, and returns the repository the run holds while it
// executes: empty when it names none. Required and optional may start without
// a repository input, because the repository can also arrive through the task
// path rather than the input.
func checkRepository(doc Document, input jsontext.Value) (string, error) {
	repo, has, err := repositoryOf(input)
	if err != nil {
		return "", err
	}
	if doc.mode() == RepositoryNone && has {
		return "", errors.New("the workflow declares no repository, but the run names one")
	}
	if !has {
		return "", nil
	}
	return holdKey(repo), nil
}

// holdKey is the key two runs that work the same repository share, so that one
// of them waits for the other. A repository has one key however its input
// spells it.
func holdKey(repo Repository) string {
	return strings.ToLower(repo.source())
}

// workspace is the sandbox workspace a run's repository mounts as. The
// sandbox has no signing keys: changes come back as a bundle or patch and the
// forge connector applies and pushes them outside.
func (r Repository) workspace() sandbox.WorkspaceSpec {
	return sandbox.WorkspaceSpec{
		Source:         r.source(),
		Ref:            r.Ref,
		Base:           r.Base,
		ReadCredential: r.Credential,
		Owner:          r.Owner,
		Repo:           r.Repo,
	}
}

// taskBrief is the boot-time brief the sandbox agent writes to
// <worktree>/.git/task.json before it starts, so the brief never enters a
// commit.
type taskBrief struct {
	RunID    string   `json:"run_id"`
	Workflow string   `json:"workflow"`
	Mission  string   `json:"mission,omitempty"`
	Owner    string   `json:"owner,omitempty"`
	Repo     string   `json:"repo,omitempty"`
	Ref      string   `json:"ref,omitempty"`
	Number   int      `json:"issue_number,omitzero"`
	Title    string   `json:"title,omitempty"`
	Labels   []string `json:"labels,omitempty"`
}

// brief builds the task brief for one sandboxed step of a run.
func brief(runID, workflow string, repo Repository, mission string) (jsontext.Value, error) {
	raw, err := json.Marshal(taskBrief{
		RunID: runID, Workflow: workflow, Mission: mission,
		Owner: repo.Owner, Repo: repo.Repo, Ref: repo.Ref,
		Number: repo.Number, Title: repo.Title, Labels: repo.Labels,
	})
	if err != nil {
		return nil, err
	}
	return jsontext.Value(raw), nil
}
