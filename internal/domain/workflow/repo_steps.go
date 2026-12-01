package workflow

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/archie-platform/archie-core/internal/domain/agentrun"
)

// The general repository step types. Each needs a repository.
const (
	RepoPrepareStepName   = "repo.prepare"
	RepoToolingStepName   = "repo.tooling"
	RepoCommitStepName    = "repo.commit"
	RepoOpenPRStepName    = "repo.open-pr"
	GateRepositoryName    = "gate.repository"
	repoBranchTask        = "task"
	gateExpectTestFailure = "test-failure"
)

// RepoStepTypes contributes the general repository step types.
func RepoStepTypes() []StepType {
	return []StepType{
		{Name: RepoPrepareStepName, Title: "Prepare worktree", Factory: newRepoPrepareStage, Settings: repoPrepareSettings{}},
		{Name: RepoToolingStepName, Title: "Install tooling", Factory: newRepoToolingStage},
		{Name: RepoCommitStepName, Title: "Commit", Factory: newRepoCommitStage, Settings: repoCommitSettings{}},
		{Name: RepoOpenPRStepName, Title: "Open pull request", Factory: newRepoOpenPRStage, Settings: repoOpenPRSettings{}},
		{Name: GateRepositoryName, Title: "Repository", Factory: newGateRepositoryStage, Settings: gateRepositorySettings{}},
	}
}

// decodeSettings decodes optional settings strictly.
func decodeSettings[T any](step string, settings yaml.Node) (T, error) {
	var s T
	if settings.Kind == 0 {
		return s, nil
	}
	if err := decodeSettingsStrict(settings, &s); err != nil {
		return s, fmt.Errorf("%s: %w", step, err)
	}
	return s, nil
}

// noSettings refuses settings on a step type that reads none.
func noSettings(step string, settings yaml.Node) error {
	if _, err := decodeSettings[struct{}](step, settings); err != nil {
		return fmt.Errorf("%s takes no settings", step)
	}
	return nil
}

type repoPrepareSettings struct {
	// Branch is "fresh" (the default, a new branch from the base) or "task",
	// the branch an earlier run of this task pushed.
	Branch string `yaml:"branch" enum:"fresh,task" doc:"fresh starts a new branch from the base; task resumes the branch this task pushed."`
}

func newRepoPrepareStage(settings yaml.Node) (Stage, error) {
	s, err := decodeSettings[repoPrepareSettings](RepoPrepareStepName, settings)
	if err != nil {
		return Stage{}, err
	}
	var stage Stage
	switch s.Branch {
	case "", "fresh":
		stage = StagePrepareWorktree()
	case repoBranchTask:
		stage = StagePrepareWorktreeOnBranch()
	default:
		return Stage{}, fmt.Errorf("%s: settings.branch is fresh or task, not %q", RepoPrepareStepName, s.Branch)
	}
	stage.Name = RepoPrepareStepName
	return stage, nil
}

// newRepoToolingStage installs what the repository's policy declares, in the
// task worktree, before any gate step runs. The declarations live with the
// repository, not the definition, so one workflow serves repositories with
// different toolchains and one that needs none installs nothing.
func newRepoToolingStage(settings yaml.Node) (Stage, error) {
	if err := noSettings(RepoToolingStepName, settings); err != nil {
		return Stage{}, err
	}
	return Stage{Name: RepoToolingStepName, Run: runRepoTooling}, nil
}

func runRepoTooling(ctx context.Context, tc *TaskContext) error {
	commands := make([]agentrun.Command, 0, len(tc.Repo.Tooling))
	for _, argv := range tc.Repo.Tooling {
		if len(argv) == 0 {
			continue
		}
		commands = append(commands, agentrun.Command{Name: argv[0], Argv: argv})
	}
	if len(commands) == 0 {
		return nil
	}
	if tc.Dir == "" {
		return fmt.Errorf("%s: no worktree; run it after the step that prepares one", RepoToolingStepName)
	}
	detail, err := runCommands(ctx, commands, tc.Dir)
	if err != nil {
		// The gate did not run, so the text says what failed: an operator
		// reading a parked task must not mistake a missing toolchain for a
		// red repository.
		return fmt.Errorf("%s: installing the repository's declared tooling failed (%w), so no gate step ran; this is an install failure, not a failing test:\n%s", RepoToolingStepName, err, detail)
	}
	return nil
}

type repoCommitSettings struct {
	Message string `yaml:"message" doc:"The commit message. Hooks in the checkout never run, so commit-message policy (commitlint, DCO) is not applied."`
	// Reference is the verb that links the commit to the task's issue; empty
	// links nothing. The tag carries the same keywords for the editor schema.
	Reference string `yaml:"reference" enum:"Fixes,Implements,Refs" doc:"How the commit links to the task issue."`
	Push      bool   `yaml:"push" doc:"Push the branch after committing."`
	// IfEmpty is what an empty worktree does: "fail" (the default), "skip",
	// or "complete", which closes the issue and completes the workflow.
	IfEmpty string `yaml:"if_empty" title:"If nothing changed" enum:"fail,skip,complete" doc:"fail stops the run, skip moves on, complete closes the issue and ends the run."`
}

// commitReferenceKeywords are the verbs a commit may link the task's issue
// with. The check reads this list, so a keyword is added here once.
var commitReferenceKeywords = []string{"Fixes", "Implements", "Refs"}

// valid refuses settings a commit step could not carry out: a message it needs,
// a reference it would write into that message verbatim, and a choice for an
// empty worktree it does not have.
func (s repoCommitSettings) valid() error {
	if strings.TrimSpace(s.Message) == "" {
		return fmt.Errorf("%s: settings.message is required", RepoCommitStepName)
	}
	if s.Reference != "" && !slices.Contains(commitReferenceKeywords, s.Reference) {
		return fmt.Errorf("%s: settings.reference is %s or empty, not %q", RepoCommitStepName, strings.Join(commitReferenceKeywords, ", "), s.Reference)
	}
	switch s.IfEmpty {
	case "", "fail", "skip", "complete":
		return nil
	}
	return fmt.Errorf("%s: settings.if_empty is fail, skip or complete, not %q", RepoCommitStepName, s.IfEmpty)
}

func newRepoCommitStage(settings yaml.Node) (Stage, error) {
	s, err := decodeSettings[repoCommitSettings](RepoCommitStepName, settings)
	if err != nil {
		return Stage{}, err
	}
	if err := s.valid(); err != nil {
		return Stage{}, err
	}
	return Stage{Name: RepoCommitStepName, Run: func(ctx context.Context, tc *TaskContext) error {
		message := s.Message
		if s.Reference != "" {
			message += commitIssueReference(s.Reference, tc.Task)
		}
		changed, err := tc.Trees.CommitAll(ctx, tc.Dir, message)
		if err != nil {
			return err
		}
		if changed {
			tc.BuildNoChanges = false
		}
		if !changed && !tc.BaselineFixed {
			switch s.IfEmpty {
			case "skip":
				return nil
			case "complete":
				return closeNoChangesIssue(ctx, tc)
			default:
				return fmt.Errorf("worktree has no changes to commit")
			}
		}
		if s.Push {
			if err := tc.Trees.Push(ctx, tc.Dir, tc.Branch); err != nil {
				return err
			}
			tc.captureChanges(ctx, capturedAfterCommitPush)
			return nil
		}
		tc.captureChanges(ctx, capturedAfterCommit)
		return nil
	}}, nil
}

type repoOpenPRSettings struct {
	Body string `yaml:"body" doc:"The pull request description."`
}

func newRepoOpenPRStage(settings yaml.Node) (Stage, error) {
	s, err := decodeSettings[repoOpenPRSettings](RepoOpenPRStepName, settings)
	if err != nil {
		return Stage{}, err
	}
	body := func(tc *TaskContext) string {
		return fmt.Sprintf("%s\n\n---\n*workflow: %s · %d iterations · %s*",
			s.Body, tc.Task.Workflow, tc.Task.Iterations, formatTokenUsage(tc.Task.TokensUsed, tc.RunUsage))
	}
	stage := StageOpenPR(body)
	stage.Name = RepoOpenPRStepName
	return stage, nil
}

type gateRepositorySettings struct {
	// Expect is "pass" (the default) or "test-failure": every gate command
	// passes except the test command, which must fail.
	Expect string `yaml:"expect" enum:"pass,test-failure" doc:"pass requires every gate command to pass; test-failure requires the test command to fail."`
	// Repair lets the builder fix a failing gate before the step fails.
	Repair bool `yaml:"repair" doc:"Let the builder fix a failing gate before the step fails."`
}

// newGateRepositoryStage runs the repository's gate commands in the worktree.
// Its summary is the test command's output, so a later step can quote it.
func newGateRepositoryStage(settings yaml.Node) (Stage, error) {
	s, err := decodeSettings[gateRepositorySettings](GateRepositoryName, settings)
	if err != nil {
		return Stage{}, err
	}
	switch {
	case s.Expect != "" && s.Expect != "pass" && s.Expect != gateExpectTestFailure:
		return Stage{}, fmt.Errorf("%s: settings.expect is pass or test-failure, not %q", GateRepositoryName, s.Expect)
	case s.Repair && s.Expect == gateExpectTestFailure:
		return Stage{}, fmt.Errorf("%s: repair applies only when the gate is expected to pass", GateRepositoryName)
	}
	if s.Repair {
		stage := StageBaselineGate()
		stage.Name = GateRepositoryName
		return stage, nil
	}
	expectFailure := s.Expect == gateExpectTestFailure
	return Stage{Name: GateRepositoryName, Run: func(ctx context.Context, tc *TaskContext) error {
		gate := GateFromRepo(tc.Repo, tc.Cfg.Budgets)
		if expectFailure {
			gate = tddReproGate(tc.Repo, tc.Cfg.Budgets)
		}
		if len(gate.Commands) == 0 {
			return fmt.Errorf("repository %s has no gate commands", tc.Repo.FullName())
		}
		for _, command := range gate.Commands {
			out, err := runGateCommand(ctx, tc.Dir, command)
			tc.stepResult.Summary = clip(out, 4000)
			if err != nil {
				return err
			}
		}
		return nil
	}}, nil
}

func runGateCommand(ctx context.Context, dir string, command agentrun.Command) (string, error) {
	cmd := exec.CommandContext(ctx, command.Argv[0], command.Argv[1:]...)
	cmd.Dir = dir
	raw, err := cmd.CombinedOutput()
	out := []byte(trimGateProgress(string(raw)))
	name := strings.Join(command.Argv, " ")
	switch {
	case command.ExpectFailure && err == nil:
		return string(out), fmt.Errorf("%s passed, but it was expected to fail", name)
	case !command.ExpectFailure && err != nil:
		return string(out), fmt.Errorf("%s failed: %w", name, err)
	}
	return string(out), nil
}
