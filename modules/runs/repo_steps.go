package runs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// Repository capability operations declared under uses.repo.
const (
	repoOpPrepare = "prepare"
	repoOpGate    = "gate"
	repoOpCommit  = "commit"
	repoOpOpenPR  = "open_pr"
)

var validRepoOps = []string{repoOpPrepare, repoOpGate, repoOpCommit, repoOpOpenPR}

var commitReferenceKeywords = []string{"Fixes", "Implements", "Refs"}

// Repos runs repository workspace, quality-gate, commit, push, and pull-request
// operations outside the agent sandbox boundary so models never run git or hold
// signing/push credentials.
type Repos interface {
	Prepare(ctx context.Context, req RepoPrepareRequest) (RepoWorkspace, error)
	Gate(ctx context.Context, req RepoGateRequest) (RepoGateResult, error)
	Commit(ctx context.Context, req RepoCommitRequest) (RepoCommitResult, error)
	OpenPR(ctx context.Context, req RepoOpenPRRequest) (RepoOpenPRResult, error)
	ApplyWorkspace(ctx context.Context, req RepoApplyWorkspaceRequest) error
}

// RepoWorkspace identifies the workspace prepared for one run.
type RepoWorkspace struct {
	WorkspaceID string `json:"workspace_id,omitzero"`
	Dir         string `json:"dir,omitzero"`
	Branch      string `json:"branch,omitzero"`
	BaseRef     string `json:"base_ref,omitzero"`
	HeadRef     string `json:"head_ref,omitzero"`
}

// RepoPrepareRequest asks the repository host to prepare a workspace for a run.
type RepoPrepareRequest struct {
	RunID      uuid.UUID
	OrgID      string
	Repository Repository
	Branch     string
	Tooling    bool
	Key        string
}

// RepoGateRequest asks the repository host to run the repository's quality gate.
type RepoGateRequest struct {
	RunID      uuid.UUID
	OrgID      string
	Repository Repository
	Workspace  RepoWorkspace
	Expect     string
	Repair     bool
	Key        string
}

// RepoGateResult is the outcome of running the repository's quality gate.
type RepoGateResult struct {
	Passed   bool   `json:"passed"`
	Output   string `json:"output,omitzero"`
	Repaired bool   `json:"repaired,omitzero"`
}

// RepoCommitRequest asks the repository host to commit (and optionally push)
// workspace changes.
type RepoCommitRequest struct {
	RunID      uuid.UUID
	OrgID      string
	Repository Repository
	Workspace  RepoWorkspace
	Message    string
	Reference  string
	Push       bool
	Key        string
}

// RepoCommitResult is the outcome of committing workspace changes.
type RepoCommitResult struct {
	Committed bool   `json:"committed"`
	SHA       string `json:"sha,omitzero"`
	Branch    string `json:"branch,omitzero"`
	Pushed    bool   `json:"pushed,omitzero"`
}

// RepoOpenPRRequest asks the repository host to open or update a pull request.
type RepoOpenPRRequest struct {
	RunID      uuid.UUID
	OrgID      string
	Repository Repository
	Workspace  RepoWorkspace
	Title      string
	Body       string
	Base       string
	Head       string
	Key        string
}

// RepoOpenPRResult is the pull request opened or updated for a run.
type RepoOpenPRResult struct {
	Number int    `json:"number,omitzero"`
	URL    string `json:"url,omitzero"`
	Branch string `json:"branch,omitzero"`
}

// RepoApplyWorkspaceRequest applies changes handed back from a mutable sandbox
// onto the run's prepared workspace.
type RepoApplyWorkspaceRequest struct {
	RunID      uuid.UUID
	OrgID      string
	Repository Repository
	Workspace  RepoWorkspace
	Result     sandbox.WorkspaceResult
	Key        string
}

type repoPrepareSettings struct {
	ID      string `json:"id,omitzero"`
	Branch  string `json:"branch,omitzero" jsonschema:"fresh (the default) starts a new branch from the base; task resumes the branch an earlier run pushed"`
	Tooling bool   `json:"tooling,omitzero" jsonschema:"install the repository's declared tooling after preparing the workspace"`
}

func (s repoPrepareSettings) valid() error {
	switch s.Branch {
	case "", "fresh", "task":
		return nil
	default:
		return fmt.Errorf("branch is fresh or task, not %q", s.Branch)
	}
}

type repoPrepareOutput struct {
	WorkspaceID string `json:"workspace_id,omitzero"`
	Branch      string `json:"branch,omitzero"`
	BaseRef     string `json:"base_ref,omitzero"`
	HeadRef     string `json:"head_ref,omitzero"`
}

type repoGateSettings struct {
	ID     string `json:"id,omitzero"`
	Expect string `json:"expect,omitzero" jsonschema:"pass (the default) requires every gate command to pass; test-failure requires the test command to fail"`
	Repair bool   `json:"repair,omitzero" jsonschema:"let the repository host repair a failing baseline gate before failing"`
}

func (s repoGateSettings) valid() error {
	switch s.Expect {
	case "", "pass", "test-failure":
	default:
		return fmt.Errorf("expect is pass or test-failure, not %q", s.Expect)
	}
	if s.Repair && s.Expect == "test-failure" {
		return errors.New("repair applies only when expect is pass")
	}
	return nil
}

type repoGateOutput struct {
	Passed   bool   `json:"passed"`
	Output   string `json:"output,omitzero"`
	Repaired bool   `json:"repaired,omitzero"`
}

type repoCommitSettings struct {
	ID        string `json:"id,omitzero"`
	Message   string `json:"message" jsonschema:"the commit message"`
	Reference string `json:"reference,omitzero" jsonschema:"how the commit links to the issue: Fixes, Implements or Refs"`
	Push      bool   `json:"push,omitzero" jsonschema:"push the branch after committing"`
	IfEmpty   string `json:"if_empty,omitzero" jsonschema:"when nothing changed: fail (the default), skip, or complete to end the run"`
}

func (s repoCommitSettings) valid() error {
	if strings.TrimSpace(s.Message) == "" {
		return errors.New("message is required")
	}
	if s.Reference != "" && !slices.Contains(commitReferenceKeywords, s.Reference) {
		return fmt.Errorf("reference is %s or empty, not %q", strings.Join(commitReferenceKeywords, ", "), s.Reference)
	}
	switch s.IfEmpty {
	case "", "fail", "skip", "complete":
		return nil
	default:
		return fmt.Errorf("if_empty is fail, skip or complete, not %q", s.IfEmpty)
	}
}

type repoCommitOutput struct {
	Committed bool   `json:"committed"`
	SHA       string `json:"sha,omitzero"`
	Branch    string `json:"branch,omitzero"`
	Pushed    bool   `json:"pushed,omitzero"`
}

type repoOpenPRSettings struct {
	ID    string `json:"id,omitzero"`
	Title string `json:"title,omitzero" jsonschema:"pull request title; defaults to the repository issue title"`
	Body  string `json:"body" jsonschema:"pull request description"`
	Base  string `json:"base,omitzero" jsonschema:"target base branch; defaults to the workspace base"`
	Head  string `json:"head,omitzero" jsonschema:"source head branch; defaults to the workspace branch"`
}

func (s repoOpenPRSettings) valid() error {
	if strings.TrimSpace(s.Body) == "" {
		return errors.New("body is required")
	}
	return nil
}

type repoOpenPROutput struct {
	Number int    `json:"number,omitzero"`
	URL    string `json:"url,omitzero"`
	Branch string `json:"branch,omitzero"`
}

func requireRunRepository(rc *Context) (Repository, error) {
	repo, has, err := repositoryOf(rc.run.Input)
	if err != nil {
		return Repository{}, err
	}
	if !has {
		return Repository{}, errors.New("this step requires a repository input on the run")
	}
	return repo, nil
}

func currentWorkspace(p *progress) RepoWorkspace {
	if p.workspace == nil {
		return RepoWorkspace{}
	}
	return *p.workspace
}

func runRepoPrepare(d Deps, rc *Context, p *progress, name string, s repoPrepareSettings) (StepResult, repoPrepareOutput, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, repoPrepareOutput{}, err
	}
	repo, err := requireRunRepository(rc)
	if err != nil {
		return StepResult{}, repoPrepareOutput{}, err
	}
	branch := cmp.Or(s.Branch, "fresh")
	if rc.Dry() {
		_, err := rc.Step("repo-prepare-skipped:"+name, func(context.Context, string) (string, error) {
			return repo.source(), nil
		})
		return StepResult{Summary: "would prepare " + repo.source()}, repoPrepareOutput{}, err
	}
	if d.Repos == nil {
		return StepResult{}, repoPrepareOutput{}, errors.New("repository operations are not configured on this instance")
	}
	ws, err := rc.Step("repo-prepare:"+name, func(ctx context.Context, key string) (RepoWorkspace, error) {
		return d.Repos.Prepare(ctx, RepoPrepareRequest{
			RunID: rc.RunID(), OrgID: rc.OrgID(), Repository: repo,
			Branch: branch, Tooling: s.Tooling, Key: key,
		})
	})
	if err != nil {
		return StepResult{}, repoPrepareOutput{}, err
	}
	p.workspace = &ws
	out := repoPrepareOutput{
		WorkspaceID: ws.WorkspaceID,
		Branch:      ws.Branch,
		BaseRef:     ws.BaseRef,
		HeadRef:     ws.HeadRef,
	}
	summary := "prepared " + repo.source()
	if ws.Branch != "" {
		summary += " on " + ws.Branch
	}
	return StepResult{
		Summary: summary,
		Target:  &Target{Kind: "repository", ID: repo.source()},
		Result:  map[string]any{"workspace_id": out.WorkspaceID, "branch": out.Branch, "base_ref": out.BaseRef, "head_ref": out.HeadRef},
	}, out, nil
}

func runRepoGate(d Deps, rc *Context, p *progress, name string, s repoGateSettings) (StepResult, repoGateOutput, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, repoGateOutput{}, err
	}
	repo, err := requireRunRepository(rc)
	if err != nil {
		return StepResult{}, repoGateOutput{}, err
	}
	expect := cmp.Or(s.Expect, "pass")
	if rc.Dry() {
		_, err := rc.Step("repo-gate-skipped:"+name, func(context.Context, string) (string, error) {
			return expect, nil
		})
		out := repoGateOutput{Passed: true, Output: "dry run: gate skipped"}
		return StepResult{Summary: out.Output}, out, err
	}
	if d.Repos == nil {
		return StepResult{}, repoGateOutput{}, errors.New("repository operations are not configured on this instance")
	}
	got, err := rc.Step("repo-gate:"+name, func(ctx context.Context, key string) (RepoGateResult, error) {
		return d.Repos.Gate(ctx, RepoGateRequest{
			RunID: rc.RunID(), OrgID: rc.OrgID(), Repository: repo,
			Workspace: currentWorkspace(p), Expect: expect, Repair: s.Repair, Key: key,
		})
	})
	if err != nil {
		return StepResult{}, repoGateOutput{}, err
	}
	out := repoGateOutput(got)
	if !got.Passed {
		msg := "repository gate failed"
		if expect == "test-failure" {
			msg = "repository gate passed, but tests were expected to fail"
		}
		if strings.TrimSpace(got.Output) != "" {
			msg += ": " + got.Output
		}
		return StepResult{}, out, errors.New(msg)
	}
	summary := "repository gate passed"
	if expect == "test-failure" {
		summary = "repro tests failed as expected"
	} else if got.Repaired {
		summary = "repository gate repaired and passed"
	}
	return StepResult{
		Summary: summary,
		Target:  &Target{Kind: "repository", ID: repo.source()},
		Result:  map[string]any{"passed": out.Passed, "output": out.Output, "repaired": out.Repaired},
	}, out, nil
}

func runRepoCommit(d Deps, rc *Context, p *progress, name string, s repoCommitSettings) (StepResult, repoCommitOutput, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, repoCommitOutput{}, err
	}
	repo, err := requireRunRepository(rc)
	if err != nil {
		return StepResult{}, repoCommitOutput{}, err
	}
	if rc.Dry() {
		_, err := rc.Step("repo-commit-skipped:"+name, func(context.Context, string) (string, error) {
			return s.Message, nil
		})
		return StepResult{Summary: "would commit: " + s.Message}, repoCommitOutput{}, err
	}
	if d.Repos == nil {
		return StepResult{}, repoCommitOutput{}, errors.New("repository operations are not configured on this instance")
	}
	got, err := rc.Step("repo-commit:"+name, func(ctx context.Context, key string) (RepoCommitResult, error) {
		return d.Repos.Commit(ctx, RepoCommitRequest{
			RunID: rc.RunID(), OrgID: rc.OrgID(), Repository: repo,
			Workspace: currentWorkspace(p), Message: s.Message, Reference: s.Reference,
			Push: s.Push, Key: key,
		})
	})
	if err != nil {
		return StepResult{}, repoCommitOutput{}, err
	}
	if got.Branch != "" || got.SHA != "" {
		ws := currentWorkspace(p)
		ws.Branch = cmp.Or(got.Branch, ws.Branch)
		ws.HeadRef = cmp.Or(got.SHA, ws.HeadRef)
		p.workspace = &ws
	}
	out := repoCommitOutput(got)
	if !got.Committed {
		switch s.IfEmpty {
		case "skip":
			return StepResult{
				Summary: "no changes to commit",
				Target:  &Target{Kind: "repository", ID: repo.source()},
				Result:  map[string]any{"committed": false},
			}, out, nil
		case "complete":
			const detail = "no changes to commit"
			rc.End(store.StateSucceeded, detail)
			return StepResult{
				Summary: detail,
				Target:  &Target{Kind: "repository", ID: repo.source()},
				Result:  map[string]any{"committed": false},
			}, out, nil
		default:
			return StepResult{}, out, errors.New("workspace has no changes to commit")
		}
	}
	summary := "committed " + cmp.Or(got.SHA, "changes")
	if got.Pushed {
		summary += " and pushed " + cmp.Or(got.Branch, "branch")
	}
	return StepResult{
		Summary: summary,
		Target:  &Target{Kind: "repository", ID: repo.source()},
		Result:  map[string]any{"committed": out.Committed, "sha": out.SHA, "branch": out.Branch, "pushed": out.Pushed},
	}, out, nil
}

func runRepoOpenPR(d Deps, rc *Context, p *progress, name string, s repoOpenPRSettings) (StepResult, repoOpenPROutput, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, repoOpenPROutput{}, err
	}
	repo, err := requireRunRepository(rc)
	if err != nil {
		return StepResult{}, repoOpenPROutput{}, err
	}
	ws := currentWorkspace(p)
	title := cmp.Or(strings.TrimSpace(s.Title), strings.TrimSpace(repo.Title), rc.Workflow())
	base := cmp.Or(strings.TrimSpace(s.Base), ws.BaseRef, repo.Base)
	head := cmp.Or(strings.TrimSpace(s.Head), ws.Branch)
	if rc.Dry() {
		_, err := rc.Step("repo-open-pr-skipped:"+name, func(context.Context, string) (string, error) {
			return title, nil
		})
		return StepResult{Summary: "would open PR: " + title}, repoOpenPROutput{Branch: head}, err
	}
	if d.Repos == nil {
		return StepResult{}, repoOpenPROutput{}, errors.New("repository operations are not configured on this instance")
	}
	got, err := rc.Step("repo-open-pr:"+name, func(ctx context.Context, key string) (RepoOpenPRResult, error) {
		return d.Repos.OpenPR(ctx, RepoOpenPRRequest{
			RunID: rc.RunID(), OrgID: rc.OrgID(), Repository: repo,
			Workspace: ws, Title: title, Body: s.Body, Base: base, Head: head, Key: key,
		})
	})
	if err != nil {
		return StepResult{}, repoOpenPROutput{}, err
	}
	out := repoOpenPROutput(got)
	targetID := cmp.Or(got.URL, repo.source())
	if got.Number > 0 && got.URL == "" {
		targetID = repo.source() + "#" + strconv.Itoa(got.Number)
	}
	summary := "opened pull request"
	if got.Number > 0 {
		summary = fmt.Sprintf("opened pull request #%d", got.Number)
	}
	if got.URL != "" {
		summary += " (" + got.URL + ")"
	}
	return StepResult{
		Summary: summary,
		Target:  &Target{Kind: "pull_request", ID: targetID},
		Result:  map[string]any{"number": out.Number, "url": out.URL, "branch": out.Branch},
	}, out, nil
}
