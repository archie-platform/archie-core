// Package workflow runs workflows: ordered stages over a shared TaskContext.
package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/archie-platform/archie-core/internal/config"
	"github.com/archie-platform/archie-core/internal/domain/agentrun"
	"github.com/archie-platform/archie-core/internal/domain/usage"
	"github.com/archie-platform/archie-core/internal/domain/workflow/task"
	"github.com/archie-platform/archie-core/internal/events"
	"github.com/archie-platform/archie-core/internal/taskstate"
	"github.com/archie-platform/archie-core/internal/tools"
)

// Forger is the subset of the Forge interface in the forge package that
// workflow stages call mid-run. Production reaches it through forgerpc.Client,
// which proxies each call to the daemon over NATS -- the worker holds no forge
// credentials, so the daemon stays the only caller of that interface. Test
// fakes implement it directly.
type Forger interface {
	CloseIssue(ctx context.Context, owner, repo string, number int, comment string) error
	CreatePR(ctx context.Context, owner, repo, title, head, base, body string) (int, error)
	LinkBranch(ctx context.Context, owner, repo string, issueNumber int, branch string) error
	// CreateReviewComments submits one review on an open pull request. It
	// posts only while the PR head is still reviewedHeadSHA; empty skips that
	// check.
	CreateReviewComments(ctx context.Context, owner, repo string, number int, reviewedHeadSHA string, review Review) error
	// Comment posts a plain, non-anchored PR comment and returns its ID.
	// The remediate workflow's round-cap stage uses this to tell an
	// operator why it stopped remediating, and a whole-review reply (no
	// single inline comment to thread onto) falls back to it.
	Comment(ctx context.Context, owner, repo string, number int, body string) (int64, error)
	// SetStateLabel adds label to the issue; knownLabels lists the state
	// labels it replaces.
	SetStateLabel(ctx context.Context, owner, repo string, number int, label string, knownLabels []string) error
	// ReplyToReview posts a threaded reply to one review comment. The
	// remediate workflow calls it once per remediation run, summarising
	// what changed.
	ReplyToReview(ctx context.Context, owner, repo string, number int, commentID int64, body string) error
}

// Review is one submitted pull request review. Event is COMMENT or
// REQUEST_CHANGES; empty means COMMENT.
type Review struct {
	Event    string
	Body     string
	Comments []ReviewComment
}

// ReviewComment is one line-anchored review comment: path, line and body.
type ReviewComment struct {
	Path string
	Line int
	Body string
}

// PrepareTarget is the branch a prepare stage positions the worktree on;
// empty prepares fresh from the base branch.
type PrepareTarget string

// PrepareFresh is the fresh-run target: position the worktree onto the base
// branch.
const PrepareFresh PrepareTarget = ""

// Trees is the worktree API workflow stages call mid-run.
type Trees interface {
	Prepare(ctx context.Context, owner, repo, base string, issue int, title, body, labels string, target PrepareTarget) (dir, branch string, err error)
	CommitAll(ctx context.Context, dir, message string) (bool, error)
	Push(ctx context.Context, dir, branch string) error
	Diff(ctx context.Context, dir, base string) (string, error)
	ChangedFiles(ctx context.Context, dir, base string) ([]string, error)
	// Snapshot exports HEAD's tracked files into destDir with no.git directory
	// -- no commit history, branch name, or reflog. Used to build the
	// reviewer's isolated workspace.
	Snapshot(ctx context.Context, dir, destDir string) error
}

// TaskContext carries everything a stage may need. Stages communicate
// forward by mutating Task (persisted after every stage) and the
// scratch fields below.
type TaskContext struct {
	// stepResult is what the running step leaves for later steps;
	// stepResults holds each finished step's, by step id.
	stepResult  StepResult
	stepResults map[string]StepResult
	// transcript is the conversation of the agent run in progress, and
	// resumeHistory the one a budget stop left for the stage it continues.
	transcript    []agentrun.TranscriptEntry
	resumeHistory stageHistories
	// resumeDone holds the branch steps a budget stop left finished, which
	// the continuation does not run again; read-only once the run starts.
	resumeDone map[string]bool
	// skippedWhen is the when condition that skipped the stage whose body just
	// ran; empty when the stage ran. wrapStep sets it and the engine reads it
	// to record the step as skipped. It is per-attempt scratch state, reset by
	// wrapStep before every step.
	skippedWhen string
	// baselinePoll is how often a task waits on another's repair; zero uses
	// the default.
	baselinePoll time.Duration

	Task  *Task
	Repo  config.Repo
	Cfg   config.Config
	Forge Forger
	Store Store
	Trees Trees
	Agent agentrun.Runner
	// Baseline makes one task repair a red baseline per repository revision.
	// Nil leaves every task to repair its own.
	Baseline BaselineLedger
	// Deliveries records the run's outward effects instead of performing them.
	// Nil performs them; a test run's RecordDeliveries sets it.
	Deliveries Deliveries
	// Calls starts workflow.call callees and reads them back while a
	// wait:true caller waits. Nil is only safe for a workflow with no
	// workflow.call step: such a step in a runner with no capability
	// fails the run with a named error.
	Calls task.Caller
	// Messenger sends message.send steps' text. Nil fails those steps.
	Messenger Messenger
	// PRSource fetches pull requests for the pr-review workflow. Nil fails those
	// stages.
	PRSource PRSource
	// prReview is the pr-review workflow's cross-stage scratch state (see
	// prreview_stages.go). Pipeline-private state has no business being read
	// or set outside its own stages.
	prReview *prReviewState
	Bus      *events.Bus // nil-safe via Emit
	Log      *slog.Logger
	// SkillBody is the Markdown body of the loaded SKILL.md for this
	// workflow's matching skill, injected into agent context. Empty
	// when no skill is found (backward compatible).
	SkillBody string
	// Dir/Branch are set by the prepare step.
	Dir    string
	Branch string
	// Stage is the name of the stage currently running, kept here purely so
	// park/finish can tag the event they emit with it.
	Stage string
	// StepID is the StepExecution the engine recorded for the stage whose
	// body is running: every agent call the stage makes records itself as
	// this step's child. Zero outside a stage body, which is how the stage
	// unit tests run their bodies.
	StepID int64
	// stepPath is the running step's declared path within the run: its name,
	// qualified by the branch it runs in and by every step above it. It is a
	// workflow.call's durable identity, so a retry of one call site starts
	// one child.
	stepPath string
	// notesAtFork is the task notes a parallel branch started with, so join
	// can take what the branch added.
	notesAtFork    string
	workflowBranch string
	// BuildSummary is the builder agent's finish summary  --  the PR body.
	BuildSummary string
	// BuildNoChanges is set when a writable agent stage passes and is cleared
	// by repo.commit if it commits changes. While set, an empty commit with no
	// explicit if_empty closes the issue: the builder found nothing to do.
	BuildNoChanges bool
	// BaselineFixed is set when StageBaselineGate committed a fix, so
	// StageCommitPush pushes it even when the build changed nothing.
	BaselineFixed bool
	// BaselinePR is the PR StageBaselineGate opened for its fix; the task's
	// own change joins it rather than opening a second.
	BaselinePR int
	// ReproProof is the captured failing-test output from a TDD repro
	// stage, posted on the PR as evidence the bug was reproduced.
	ReproProof string
	// reviewUnit is the remediate workflow's decoded Task.ReviewPayload,
	// stashed by its build stage so the commit-push and reply stages that
	// follow don't each re-decode the same JSON.
	reviewUnit ReviewUnit
	// Outcome describes where the task ended up; the engine applies it.
	Outcome Outcome

	// runInterface is the compiled workflow's declared interface, parsed from the
	// pinned YAML when a stage runs outside Run.
	runInterface    task.WorkflowInterface
	runInterfaceSet bool
	ifaceParsed     *task.WorkflowInterface

	// Instructions are the instance and organisation layers; the workflow and
	// repository layers come from the definition and Repo.
	Instructions Instructions

	// SystemPrompt, when non-nil, returns additional context to inject
	// before the agent's mission in every agent stage request. Wired by
	// the composition root (cmd/archied) from the MemoryManager.
	SystemPrompt func() string

	// Guardrails records agent tool outcomes for guardrail enforcement. Nil
	// disables it.
	Guardrails *tools.GuardrailEngine

	// RunUsage accumulates this run's token breakdown for PR bodies. Not
	// persisted; Task.TokensUsed is the total.
	RunUsage agentrun.Usage
}

// Emit publishes an observability event stamped with the task and its
// attempt. Safe on a nil bus.
func (tc *TaskContext) Emit(ctx context.Context, kind, stage, detail string, data map[string]any) {
	if tc.Bus == nil {
		return
	}
	tc.Bus.Publish(ctx, events.Event{
		Kind:     kind,
		TaskID:   tc.Task.ID,
		Repo:     tc.Task.Owner + "/" + tc.Task.Repo,
		Issue:    tc.Task.IssueNumber,
		Workflow: tc.Task.Workflow,
		Attempt:  tc.Task.Attempt,
		Stage:    stage,
		Detail:   detail,
		Data:     tc.activityData(kind, data),
	})
}

// Activity belongs to the recorded stage, even when an agent uses its own name.
func (tc *TaskContext) activityData(kind string, data map[string]any) map[string]any {
	if tc.StepID == 0 || (kind != events.KindToolCall && kind != events.KindAgentFinish && kind != events.KindAgentTranscript) {
		return data
	}
	out := make(map[string]any, len(data)+2)
	maps.Copy(out, data)
	out["step_id"], out["branch"] = tc.StepID, tc.workflowBranch
	return out
}

// EmitDurable persists evaluation-critical telemetry before publishing it to
// the lossy live bus. The assigned ID tells the daemon sink to broadcast
// without inserting a duplicate row.
func (tc *TaskContext) EmitDurable(ctx context.Context, kind, stage, detail string, data map[string]any) error {
	if tc.Store == nil {
		tc.Emit(ctx, kind, stage, detail, data)
		return nil
	}
	event := events.Event{
		At: time.Now().UTC(), Kind: kind, TaskID: tc.Task.ID, Repo: tc.Task.Owner + "/" + tc.Task.Repo,
		Issue: tc.Task.IssueNumber, Workflow: tc.Task.Workflow, Attempt: tc.Task.Attempt,
		Stage: stage, Detail: detail, Data: tc.activityData(kind, data),
	}
	id, err := tc.Store.InsertEvent(ctx, event)
	if err != nil {
		return err
	}
	event.ID = id
	if tc.Bus != nil {
		tc.Bus.Publish(ctx, event)
	}
	return nil
}

// reporter builds the agentrun.Reporter an agent stage passes to
// tc.Agent.Run: every completed tool call surfaces as a tool_call event on the
// task timeline, and every transcript entry is persisted as an
// agent_transcript event so it outlives the container. A transcript entry
// that cannot be persisted is logged and dropped; it never fails the run.
func (tc *TaskContext) reporter(ctx context.Context, stage string) agentrun.Reporter {
	return agentrun.Reporter{
		ToolCall: func(report agentrun.ToolCallReport) {
			tc.Emit(ctx, events.KindToolCall, stage, report.Detail, map[string]any{
				"tool":   report.Tool,
				"failed": report.Failed,
			})
		},
		Transcript: func(entry agentrun.TranscriptEntry) {
			data, err := transcriptData(entry)
			if err == nil {
				err = tc.EmitDurable(ctx, events.KindAgentTranscript, stage, entry.Kind, data)
			}
			if err != nil && tc.Log != nil {
				tc.Log.WarnContext(ctx, "agent transcript entry not recorded",
					"task", tc.Task.ID, "stage", stage, "seq", entry.Seq, "err", err)
			}
		},
	}
}

func transcriptData(entry agentrun.TranscriptEntry) (map[string]any, error) {
	encoded, err := json.Marshal(entry)
	if err != nil {
		return nil, err
	}
	var data map[string]any
	return data, json.Unmarshal(encoded, &data)
}

// Outcome is a stage's terminal decision for the whole workflow. Stages
// that don't end the workflow leave it zero.
type Outcome struct {
	Status string // Status* value; empty = continue to next stage
	Detail string // park reason / close rationale / PR body context
	// Handoff names the workflow a linked successor run starts under once
	// this run completes; empty starts none.
	Handoff string
}

// Stage is one named step. Returning an error parks the task with the
// error text; setting ctx.Outcome ends the workflow with that status.
type Stage struct {
	Name string
	Run  func(ctx context.Context, tc *TaskContext) error
	// ContinueOnFailure records a failed run and moves to the next stage
	// instead of parking.
	ContinueOnFailure bool
}

// Workflow is a named, ordered stage list.
type Workflow struct {
	Name   string
	Stages []Stage
	// Interface declares this workflow's inputs, repository mode and profile.
	Interface task.WorkflowInterface
}

// Registry maps workflow names to definitions.
type Registry map[string]Workflow

// Route picks the workflow for a task. A pre-assigned workflow wins
// (the waiting_approval → approved handoff requeues under "implement");
// otherwise labels decide, then the default.
func Route(t *Task, reg Registry) Workflow {
	if t.Workflow != "" {
		if wf, ok := reg[t.Workflow]; ok {
			return wf
		}
		return Workflow{Name: "none", Stages: []Stage{{
			Name: "fail",
			Run: func(context.Context, *TaskContext) error {
				return fmt.Errorf("requested workflow %q is unavailable", t.Workflow)
			},
		}}}
	}
	// No explicit workflow: classify with triage instead of defaulting
	// straight to the heaviest workflow.
	if wf, ok := reg["triage"]; ok {
		return wf
	}
	if wf, ok := reg["implement"]; ok {
		return wf
	}
	if wf, ok := reg["default"]; ok {
		return wf
	}
	// Registry always ships a default; this is a config error backstop.
	return Workflow{Name: "none", Stages: []Stage{{
		Name: "fail",
		Run: func(context.Context, *TaskContext) error {
			return fmt.Errorf("no workflow registered for task")
		},
	}}}
}

// Run executes the workflow: stages in order, task persisted after each,
// errors park the task with a comment on the issue  --  never silently.
func Run(ctx context.Context, wf Workflow, tc *TaskContext) {
	t := tc.Task
	t.Workflow = wf.Name
	// The run's declared interface (outputs.go) is the compiled definition's
	// own, so every write/publish/finish check judges the YAML the task row
	// pinned.
	tc.runInterface, tc.runInterfaceSet = wf.Interface, true
	log := tc.Log.With("workflow", wf.Name, "repo", tc.Repo.FullName(), "issue", t.IssueNumber)

	ctx, runSpan := startRunSpan(ctx, tc, wf.Name)
	defer func() { endRunSpan(runSpan, tc.Outcome) }()

	stages, err := tc.resumeStages(wf.Stages)
	if err != nil {
		park(ctx, tc, err.Error())
		return
	}
	from, history := tc.Task.ResumeFrom, tc.Task.ResumeHistory
	for i, stage := range stages {
		tc.Stage = stage.Name
		if err := tc.Store.Update(ctx, t); err != nil {
			park(ctx, tc, fmt.Sprintf("persist task before stage %s: %v", stage.Name, err))
			return
		}
		// Record the stage as a step; a failed write parks the execution.
		stepID, startEvent, err := tc.Store.StartStep(ctx, StepStart{
			ExecutionID: t.ID, Attempt: t.Attempt, Kind: task.StepKindStage, Name: stage.Name,
		})
		if err != nil {
			park(ctx, tc, fmt.Sprintf("stage %s could not be recorded: %v", stage.Name, err))
			return
		}
		publishEvent(ctx, tc, startEvent)
		// The stage's own step is the parent of every agent or call step the
		// stage body records; zero it when the body returns, so a caller that
		// outlives the stage cannot parent to a step that has finished.
		tc.StepID = stepID
		defer func() { tc.StepID = 0 }()
		// Bind the stage name onto the logger for this stage only.
		previousLog := tc.Log
		stageLog := previousLog.With("stage", stage.Name)
		tc.Log = stageLog
		stageLog.InfoContext(ctx, "stage starting")

		err = runStageSpan(ctx, tc, stage)
		tc.Log = previousLog

		// Shutdown is not a failure: record the step as interrupted and return
		// without parking.
		if ctx.Err() != nil && err != nil {
			recordInterrupted(ctx, tc, stepID, stage.Name, err, stageLog)
			stageLog.InfoContext(ctx, "stage interrupted", "err", err)
			return
		}

		finishTo, finishDetail := stageOutcome(tc.skippedWhen, err)
		// The outcome event is the store's own stage_finish row, written in the
		// FinishStep transaction -- not a second copy emitted beside it. A
		// failed recording write parks the execution, like a failed start.
		finishEvent, recordErr := tc.Store.FinishStep(ctx, StepFinish{
			StepID: stepID, ExecutionID: t.ID,
			From: taskstate.StepRunning, To: finishTo, Detail: finishDetail, Results: tc.resultsAfter(stage, err),
		})
		if recordErr != nil {
			stageLog.ErrorContext(ctx, "stage finish could not be recorded", "stage", stage.Name, "err", recordErr)
			park(ctx, tc, fmt.Sprintf("stage %s could not be recorded: %v", stage.Name, recordErr))
			return
		}
		publishEvent(ctx, tc, finishEvent)
		if i == 0 {
			tc.consumeResume(from, history)
		}

		if ended := endsRun(ctx, tc, stage, err, log, stageLog); ended {
			return
		}
	}
	// Running out of steps is success: the last step's summary says what was done.
	tc.Outcome = Outcome{Status: StatusCompleted, Detail: tc.stepResult.Summary}
	finish(ctx, tc, log)
}

// recordInterrupted records a stage that shutdown stopped, on a context the
// shutdown has not cancelled.
func recordInterrupted(ctx context.Context, tc *TaskContext, stepID int64, stage string, err error, log *slog.Logger) {
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	finishEvent, recordErr := tc.Store.FinishStep(finishCtx, StepFinish{
		StepID: stepID, ExecutionID: tc.Task.ID,
		From: taskstate.StepRunning, To: taskstate.StepInterrupted, Detail: err.Error(),
	})
	cancel()
	if recordErr != nil {
		log.WarnContext(ctx, "interrupted step finish could not be recorded", "stage", stage, "err", recordErr)
	} else {
		publishEvent(ctx, tc, finishEvent)
	}
}

// stageOutcome is how a stage that ran to its end records: a stage whose when
// was false is skipped, with the condition as its detail; an error fails it;
// anything else succeeds. Interruption is the caller's call, because it owns
// the detached context the record needs.
func stageOutcome(skippedWhen string, err error) (taskstate.StepStatus, string) {
	switch {
	case skippedWhen != "":
		return taskstate.StepSkipped, skippedWhen
	case err != nil:
		return taskstate.StepFailed, err.Error()
	default:
		return taskstate.StepSucceeded, ""
	}
}

// resultsAfter is what a stage records for a later attempt resumed after it:
// the results so far when the run moves past the stage, else nothing.
func (tc *TaskContext) resultsAfter(stage Stage, err error) []byte {
	if err != nil && !stage.ContinueOnFailure {
		return nil
	}
	// StepResult holds strings and decoded JSON values, which always marshal.
	results, _ := json.Marshal(tc.stepResults)
	return results
}

// resumeStages returns the stages this attempt runs: all of them, or those
// from the task's resume point on, with the results the stages before it
// recorded loaded so their references still resolve.
func (tc *TaskContext) resumeStages(stages []Stage) ([]Stage, error) {
	from := tc.Task.ResumeFrom
	if from == "" {
		return stages, nil
	}
	at := slices.IndexFunc(stages, func(s Stage) bool { return s.Name == from })
	if at < 0 {
		tc.consumeResume(from, tc.Task.ResumeHistory)
		return nil, fmt.Errorf("resume point %q is not a step of this workflow", from)
	}
	if len(tc.Task.ResumeResults) > 0 {
		if err := json.Unmarshal(tc.Task.ResumeResults, &tc.stepResults); err != nil {
			return nil, fmt.Errorf("resume results: %w", err)
		}
	}
	if len(tc.Task.ResumeHistory) > 0 {
		if err := json.Unmarshal(tc.Task.ResumeHistory, &tc.resumeHistory); err != nil {
			return nil, fmt.Errorf("resume history: %w", err)
		}
	}
	for key := range tc.stepResults {
		if strings.Contains(key, "/") {
			if tc.resumeDone == nil {
				tc.resumeDone = map[string]bool{}
			}
			tc.resumeDone[key] = true
		}
	}
	tc.Log.Info("resuming", "from", from, "skipped", at)
	return stages[at:], nil
}

// consumeResume clears the resume point. Run does it once the first resumed
// stage has finished, not when the point is read: until then the row must
// keep the point so a daemon crash inside that stage resumes there again,
// and a run that stops later records its own.
// A conversation the stage itself stopped with is a new one and stays.
func (tc *TaskContext) consumeResume(from string, history json.RawMessage) {
	if from == "" {
		return
	}
	tc.Task.ResumeFrom, tc.Task.ResumeResults = "", nil
	if bytes.Equal(tc.Task.ResumeHistory, history) {
		tc.Task.ResumeHistory = nil
	}
}

// endsRun applies a recorded stage's result: a failure parks unless the stage
// continues on failure, and an outcome finishes the run.
func endsRun(ctx context.Context, tc *TaskContext, stage Stage, err error, log, stageLog *slog.Logger) bool {
	if err != nil && stage.ContinueOnFailure {
		stageLog.WarnContext(ctx, "stage failed; continuing", "err", err)
		return false
	}
	if err != nil {
		// Parking here publishes the failure; the store has already
		// recorded the step that produced it.
		tc.Task.ParkReason = fmt.Sprintf("stage %s: %v", stage.Name, err)
		if blocked, ok := errors.AsType[*agentrun.BlockedError](err); ok {
			tc.Task.ParkBlocker = blocked.Blocker
		}
		park(ctx, tc, tc.Task.ParkReason)
		return true
	}
	if tc.Outcome.Status != "" {
		tc.recordBudgetResume(stage)
		finish(ctx, tc, log)
		return true
	}
	return false
}

// recordBudgetResume marks the stage a budget stop is waiting on approval to
// run again as the resume point, with the results of the steps before it.
func (tc *TaskContext) recordBudgetResume(stage Stage) {
	if tc.Outcome.Status != StatusWaitingApproval || taskstate.NormalizeRetryMode(tc.Task.RetryMode) != taskstate.RetryKeepWorktree {
		return
	}
	// StepResult holds strings and decoded JSON values, which always marshal.
	results, _ := json.Marshal(tc.stepResults)
	tc.Task.ResumeFrom, tc.Task.ResumeResults = stage.Name, results
}

// publishEvent puts an already-persisted event on the run's bus after its
// write committed: the assigned ID is what the daemon's event sink reads to
// skip the second insert, the same convention EmitDurable established.
func publishEvent(ctx context.Context, tc *TaskContext, e events.Event) {
	if tc.Bus == nil || e.ID == 0 {
		return
	}
	tc.Bus.Publish(ctx, e)
}

// handoff completes the run and starts its linked successor in one store
// write, so the work item keeps exactly one current run.
func handoff(ctx context.Context, tc *TaskContext, log *slog.Logger) {
	if tc.Calls == nil {
		park(ctx, tc, "workflow.handoff: this runner cannot start a linked run")
		return
	}
	next, err := tc.Calls.Handoff(ctx, tc.Task.ID, tc.Outcome.Handoff, tc.Outcome.Detail)
	if err != nil {
		log.ErrorContext(ctx, "workflow handoff failed", "err", err)
		park(ctx, tc, fmt.Sprintf("workflow.handoff to %s: %v", tc.Outcome.Handoff, err))
		return
	}
	tc.Task.HandoffToTaskID = next.ID
	tc.Emit(ctx, events.KindOutcome, tc.Stage, tc.Outcome.Detail, map[string]any{
		"status": tc.Outcome.Status, "handoff_task_id": next.ID, "workflow": tc.Outcome.Handoff,
	})
	log.InfoContext(ctx, "workflow handed off", "workflow", tc.Outcome.Handoff, "task", next.ID)
}

func finish(ctx context.Context, tc *TaskContext, log *slog.Logger) {
	t := tc.Task
	if tc.Outcome.Status == StatusParked {
		park(ctx, tc, tc.Outcome.Detail)
		return
	}
	// The attempt's declared outputs are validated before the outcome
	// transition: an undeclared, mistyped or required-but-missing value
	// parks the run here, so no caller observes a terminal state that
	// breaks the workflow's own promise
	if err := tc.validateFinishOutputs(); err != nil {
		park(ctx, tc, err.Error())
		return
	}
	if err := tc.Store.Update(ctx, t); err != nil {
		park(ctx, tc, fmt.Sprintf("persist workflow outcome: %v", err))
		return
	}
	if tc.Outcome.Handoff != "" {
		handoff(ctx, tc, log)
		return
	}
	if err := tc.Store.Transition(ctx, t.ID, StatusRunning, tc.Outcome.Status, tc.Outcome.Detail); err != nil {
		log.ErrorContext(ctx, "workflow outcome transition failed", "err", err)
		return
	}
	tc.Emit(ctx, events.KindOutcome, tc.Stage, tc.Outcome.Detail, map[string]any{"status": tc.Outcome.Status})
	log.InfoContext(ctx, "workflow finished", "status", tc.Outcome.Status)
}

func park(ctx context.Context, tc *TaskContext, reason string) {
	t := tc.Task
	t.ParkReason = reason
	if err := tc.Store.Update(ctx, t); err != nil {
		tc.Log.ErrorContext(ctx, "task fields could not be persisted while parking", "err", err)
	}
	if err := parkTransition(ctx, tc, t, reason); err != nil {
		tc.Log.ErrorContext(ctx, "task park transition failed", "err", err)
		return
	}
	// The applied transition is the run's outcome: the taskrun response reports
	// it, and an empty one there reads as a run that recorded nothing. Recorded
	// only past the transition, so a park that did not land still leaves the
	// caller to record one.
	tc.Outcome = Outcome{Status: StatusParked, Detail: reason}
	tc.Emit(ctx, events.KindParked, tc.Stage, reason, nil)
	// The run's own log is the surface an operator downloads to answer "why did
	// this park?", and the event above lands on the timeline, which the log
	// never carries. This is the one place a park's reason is final, so it is
	// the one place that records it -- the stage names itself in the reason.
	tc.Log.ErrorContext(ctx, "task parked", "stage", tc.Stage, "reason", reason)
}

// parkTransition moves the task to parked, through the classified park when
// the failure names what the operator must fix.
func parkTransition(ctx context.Context, tc *TaskContext, t *Task, reason string) error {
	if t.ParkBlocker == "" {
		return tc.Store.Transition(ctx, t.ID, StatusRunning, StatusParked, reason)
	}
	return tc.Store.ParkTask(ctx, t.ID, StatusRunning, reason, taskstate.ParkNeedsDecision, t.ParkBlocker)
}

const clipMarker = "\n…(truncated)"

// clip bounds s to n bytes, marker included, cut on a rune boundary, so a
// clipped value still fits a store column capped at n.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := max(n-len(clipMarker), 0)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + clipMarker
}

// failureLine matches a line that reports what failed: a failing test or
// package, a panic, an error, or a file:line finding.
var failureLine = regexp.MustCompile(`(?i)(^|\s)(--- )?(fail|failed|error|panic)\b|\.\w+:\d+(:\d+)?:`)

// clipTail bounds command output to n bytes for a park reason or log. Gate
// output names its failures early and ends in a summary, so the failure lines
// are kept first, up to half of n, and the rest of n holds the tail.
func clipTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	var failures strings.Builder
	for line := range strings.SplitSeq(s, "\n") {
		if failureLine.MatchString(line) && failures.Len()+len(line)+1 <= n/2 {
			failures.WriteString(line + "\n")
		}
	}
	keep := n - failures.Len()
	cut := len(s) - keep
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return failures.String() + "…(truncated)\n" + s[cut:]
}

// formatTokenUsage renders a token total split into cached and fresh tokens,
// or the plain total when no breakdown exists.
func formatTokenUsage(total int, usage agentrun.Usage) string {
	if usage.PromptTokens == 0 && usage.CompletionTokens == 0 && usage.CachedTokens == 0 {
		return fmt.Sprintf("%d tokens", total)
	}
	fresh := max(usage.PromptTokens-usage.CachedTokens+usage.CompletionTokens, 0)
	return fmt.Sprintf("%d tokens (%d fresh + %d cached)", total, fresh, usage.CachedTokens)
}

// extractFailingGateOutput drops passing-package "ok" lines from go test
// output when it contains failure markers; other output is returned
// unchanged.
func extractFailingGateOutput(s string) string {
	lines := strings.Split(s, "\n")
	kept := make([]string, 0, len(lines))
	sawFailureMarker := false
	for _, line := range lines {
		if goTestOKLine.MatchString(line) {
			continue
		}
		kept = append(kept, line)
		if strings.HasPrefix(line, "--- FAIL:") || strings.HasPrefix(line, "FAIL\t") || strings.HasPrefix(line, "FAIL ") {
			sawFailureMarker = true
		}
	}
	if !sawFailureMarker {
		return s
	}
	return strings.Join(kept, "\n")
}

// goTestOKLine matches a `go test` passing-package summary line, e.g.
// "ok  \tgithub.com/example/pkg\t0.004s".
var goTestOKLine = regexp.MustCompile(`^ok\s+\S+`)

// RunAgentChild records one agent call as a child step of the current stage.
// A failed write parks the execution. Outside a recorded run it just runs.
func (tc *TaskContext) RunAgentChild(ctx context.Context, name, alias, modelRef string, run func() (agentrun.Result, error)) (agentrun.Result, error) {
	if tc.workflowBranch != "" {
		name = tc.workflowBranch + "/" + name
	}
	stepID, _, err := tc.startChildStep(ctx, task.StepKindAgent, name)
	if err != nil {
		return agentrun.Result{}, err
	}
	_, span := startAgentSpan(ctx, tc, name, modelRef)
	res, runErr := run()
	setUsage(span, res.Usage)
	agentOutcome := taskstate.StepSucceeded
	if runErr != nil {
		agentOutcome = taskstate.StepFailed
	}
	endSpan(span, string(agentOutcome), runErr)
	tc.recordUsage(ctx, name, alias, modelRef, res.Usage)
	to, detail := taskstate.StepSucceeded, res.Summary
	if runErr != nil {
		to, detail = taskstate.StepFailed, runErr.Error()
	}
	if ferr := tc.finishChildStep(ctx, stepID, to, detail, int64(res.TokensUsed)); ferr != nil {
		return res, ferr
	}
	return res, runErr
}

// startChildStep records one agent or call step under the stage step this
// run is executing. A run with no recorded stage step records nothing and
// reports step id 0 without an error, which is how the stage unit tests keep
// running their bodies exactly as they did before the record existed.
func (tc *TaskContext) startChildStep(ctx context.Context, kind, name string) (int64, events.Event, error) {
	if tc.Store == nil || tc.StepID == 0 {
		return 0, events.Event{}, nil
	}
	stepID, event, err := tc.Store.StartStep(ctx, task.StepStart{
		ExecutionID: tc.Task.ID, Attempt: tc.Task.Attempt, ParentID: tc.StepID, Kind: kind, Name: name,
	})
	if err != nil {
		return 0, events.Event{}, err
	}
	publishEvent(ctx, tc, event)
	return stepID, event, nil
}

// finishChildStep closes a child step and publishes the transition's
// persisted event, the same post-commit convention the stage steps use.
func (tc *TaskContext) finishChildStep(ctx context.Context, stepID int64, to taskstate.StepStatus, detail string, tokensUsed int64) error {
	if stepID == 0 {
		return nil
	}
	event, err := tc.Store.FinishStep(ctx, task.StepFinish{
		StepID: stepID, ExecutionID: tc.Task.ID,
		From: taskstate.StepRunning, To: to, Detail: detail, TokensUsed: tokensUsed,
	})
	if err != nil {
		return err
	}
	publishEvent(ctx, tc, event)
	return nil
}

// recordUsage appends the usage record for one agent run. A failed write is
// logged, never fails the run: the work already happened.
func (tc *TaskContext) recordUsage(ctx context.Context, step, alias, modelRef string, u agentrun.Usage) {
	if tc.Store == nil {
		return
	}
	record := usage.Record{
		Source: usage.SourceTask, TaskID: tc.Task.ID, Attempt: tc.Task.Attempt, Workflow: tc.Task.Workflow,
		Identity: tc.Task.Identity,
		Step:     step, Alias: alias, InputTokens: int64(u.PromptTokens), OutputTokens: int64(u.CompletionTokens),
		CachedTokens: int64(u.CachedTokens), At: time.Now().UTC(),
	}.WithRef(modelRef)
	if err := tc.Store.RecordUsage(ctx, record); err != nil && tc.Log != nil {
		tc.Log.WarnContext(ctx, "record model usage failed", "step", step, "model", modelRef, "err", err)
	}
}
