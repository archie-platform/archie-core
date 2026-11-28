package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/archie-platform/archie-core/internal/config"
	"github.com/archie-platform/archie-core/internal/domain/agentrun"
	"github.com/archie-platform/archie-core/internal/domain/workflow/prreview"
	"github.com/archie-platform/archie-core/internal/domain/workflow/task"
	"github.com/archie-platform/archie-core/internal/prompts"
	"github.com/archie-platform/archie-core/internal/taskstate"
)

// PRSource fetches the pull request under review: metadata, diff, and a
// read-only snapshot of its head without .git.
type PRSource interface {
	Metadata(ctx context.Context, owner, repo string, number int) (PRMetadata, error)
	// Diff returns the pull request's unified diff against its base branch.
	Diff(ctx context.Context, owner, repo string, number int) (string, error)
	// Snapshot materializes the pull request head's tracked files into
	// destDir with no .git directory present, and returns the head commit
	// SHA those files (and the diff's line numbers) were measured on.
	Snapshot(ctx context.Context, owner, repo string, number int, destDir string) (headSHA string, err error)
}

// PRMetadata is a pull request's descriptive content.
type PRMetadata struct {
	Title   string
	Body    string
	Commits []string // commit messages, oldest first
}

// prReviewState is the pr-review workflow's cross-stage scratch state: each
// phase's output for the phases after it to consume. Unexported, following
// the pattern the feasibility workflow's decision field set.
type prReviewState struct {
	// ownPR marks a review of the pull request this task opened, which the
	// forge lets its author comment on but never request changes on.
	ownPR bool

	metadata    PRMetadata
	diff        string
	files       []prreview.FileChange
	stats       prreview.DiffStats
	depth       prreview.Depth
	aiGenerated float64

	snapshotDir  string
	headSHA      string
	blastRadius  []string
	clusters     []prreview.Cluster
	highExposure []string

	narrative        string
	dimensions       []prreview.Dimension
	findings         []prreview.Finding
	scored           []prreview.ScoredFinding
	reviewerFailures atomic.Int64

	// operatorInstructions is the re-review's instructions, restored from the
	// task's review_gate document at intake.
	operatorInstructions string
	// approvedReview is the review the operator approved, restored from the
	// task's review_gate document at intake. The resumed pipeline has no
	// partway resume, so the recomputed findings are unavoidable; not posting
	// them is what makes "the findings the operator selected" true.
	approvedReview *task.ReviewGate

	// Every other phase touches findings from a single goroutine and does not
	// need it.
	findingsMu sync.Mutex

	runStart time.Time
	// tokensSpent is the run's cumulative token spend so far, across every
	// agent call any phase has made. It is an atomic because phases 3, 4 and
	// 9 add to it from concurrent goroutines.
	tokensSpent atomic.Int64
	// Every phase runs sequentially in the workflow engine's stage loop, so
	// appends here need no lock.
	skippedPhases []string
}

// prReviewTotalBudget bounds a pr-review run's tokens and wall clock, split
// evenly across prReviewBudgetPhases.
var prReviewTotalBudget = prreview.Budget{MaxTokens: 2_000_000, WallClock: 30 * time.Minute}

// prReviewBudgetPhases are the budget-tracked phases, in pipeline order.
// Intake is not tracked: it must always run, since the depth, the AI-score
// and the budget's own runStart all come from it, and every later phase and
// this list itself depend on its output existing.
var prReviewBudgetPhases = []string{"anatomy", "lenses", "review", "precision-gate", "verification", "coverage-consistency", "merge-gate", "output"}

// budgetExhausted reports whether phase has spent its cumulative share of the
// run budget. A phase missing from prReviewBudgetPhases is never exhausted.
func budgetExhausted(tc *TaskContext, phase string) bool {
	idx := slices.Index(prReviewBudgetPhases, phase)
	if idx < 0 {
		return false
	}
	// A zero runStart means the run's clock was never started (a stage
	// invoked directly against a hand-built prReviewState, as the stage unit
	// tests do) rather than a run that has been going since the epoch.
	var elapsed time.Duration
	if !tc.prReview.runStart.IsZero() {
		elapsed = time.Since(tc.prReview.runStart)
	}
	return prReviewTotalBudget.PhaseExhausted(idx+1, len(prReviewBudgetPhases),
		int(tc.prReview.tokensSpent.Load()), elapsed)
}

// skipPhase records phase as budget-skipped.
func skipPhase(tc *TaskContext, phase string) {
	tc.prReview.skippedPhases = append(tc.prReview.skippedPhases, phase)
}

// prReviewConcurrency bounds phases 3 (lenses), 4 (reviewers) and 9 (polish),
// all "in parallel, at most 8 at a time"
// never has more than three lenses to begin with.
const prReviewConcurrency = 8

// prReviewDecisionStages are the review stages without the operator gate, so
// the implement workflow can run them before opening its PR.
func prReviewDecisionStages() []Stage {
	return append(prReviewPipelineStages(false), stagePRMergeGate())
}

func prReviewStandaloneStages(s reviewPRSettings) []Stage {
	pipeline := prReviewPipelineStages(s.PrecisionGate)
	stages := make([]Stage, 0, len(pipeline)+3)
	stages = append(stages, pipeline...)
	return append(stages, stagePROperatorApproval(s.ApproveBeforePost), stagePRMergeGate(), stagePROutput())
}

// prReviewPipelineStages is phases 1 through 7: intake through synthesis, the
// stages every pr-review trigger shares.
func prReviewPipelineStages(precisionGate bool) []Stage {
	return []Stage{
		stagePRIntake(),
		stagePRAnatomy(),
		stagePRLenses(),
		stagePRReview(),
		stagePRPrecisionGate(precisionGate),
		stagePRVerification(),
		stagePRCoverageConsistency(),
		stagePRSynthesis(),
	}
}

func stagePRIntake() Stage {
	return Stage{Name: "intake", Run: func(ctx context.Context, tc *TaskContext) error {
		if tc.PRSource == nil {
			return fmt.Errorf("pr-review: no PRSource configured")
		}
		// Resolve the PR number from the pr_number input. Only the standalone
		// pr-review workflow requires one; the implement workflow reviews a PR that
		// does not exist yet.
		if tc.Task.PRNumber == 0 {
			tc.Task.PRNumber = tc.Task.EffectivePRNumber()
		}
		if tc.Task.PRNumber == 0 && tc.Task.Workflow == "pr-review" {
			return fmt.Errorf("pr-review: no pull request number (set directly or via the pr_number input)")
		}
		var explicit prreview.Depth
		if value, supplied := tc.Task.Inputs["depth"]; supplied {
			depth, ok := value.(string)
			if !ok || (depth != "quick" && depth != "standard" && depth != "deep") {
				return fmt.Errorf("pr-review: depth must be quick, standard or deep")
			}
			explicit = prreview.Depth(depth)
		}
		meta, err := tc.PRSource.Metadata(ctx, tc.Task.Owner, tc.Task.Repo, tc.Task.PRNumber)
		if err != nil {
			return fmt.Errorf("fetch pull request metadata: %w", err)
		}
		diff, err := tc.PRSource.Diff(ctx, tc.Task.Owner, tc.Task.Repo, tc.Task.PRNumber)
		if err != nil {
			return fmt.Errorf("fetch pull request diff: %w", err)
		}
		files := prreview.ParseDiff(diff)
		stats := prreview.SummarizeFiles(files)
		depth := prreview.ResolveDepth(stats.TotalAdditions+stats.TotalDeletions, explicit)

		// tc.prReview must exist before scoreAIGenerated runs: every
		// pr-review agent call, including this one, records its token spend
		// against tc.prReview.tokensSpent.
		tc.prReview = &prReviewState{
			metadata: meta, diff: diff, files: files, stats: stats,
			depth: depth, runStart: time.Now(),
		}
		restoreReviewGate(tc)

		aiGenerated, err := scoreAIGenerated(ctx, tc, meta)
		if err != nil {
			return fmt.Errorf("score likely machine-written PR: %w", err)
		}
		tc.prReview.aiGenerated = aiGenerated
		return nil
	}}
}

func scoreAIGenerated(ctx context.Context, tc *TaskContext, meta PRMetadata) (float64, error) {
	scratch, err := os.MkdirTemp("", "pr-review-intake-*")
	if err != nil {
		return 0, fmt.Errorf("create intake scratch directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(scratch) }()

	params := json.RawMessage(`{
		"type": "object",
		"properties": {
			"confidence": {"type": "number", "description": "0 = clearly written by the human author, 1 = clearly machine-generated."},
			"reasons": {"type": "string", "description": "What in the title, body or commit messages drove the confidence."}
		},
		"required": ["confidence"]
	}`)
	mission := prompts.PRReviewAIScore(meta.Title, meta.Body, strings.Join(meta.Commits, "\n"))
	res, err := runPRReviewAgent(ctx, tc, scratch, "intake-ai-score", mission, 6, []agentrun.CaptureTool{{
		Name: "score_ai_generated", Description: "Record the machine-written confidence. Call exactly once, before finish.",
		Parameters: params, RequiredFields: []string{"confidence"}, MaxCalls: 1,
	}})
	if err != nil {
		return 0, err
	}
	calls := res.Captures["score_ai_generated"]
	if len(calls) != 1 {
		return 0, fmt.Errorf("intake-ai-score called score_ai_generated %d times (want exactly once)", len(calls))
	}
	var captured struct {
		Confidence float64 `json:"confidence"`
	}
	if err := json.Unmarshal(calls[0], &captured); err != nil {
		return 0, fmt.Errorf("decode machine-written confidence: %w", err)
	}
	return captured.Confidence, nil
}

// restoreReviewGate reads the task's review_gate document back into the
// run's scratch state at intake: the instructions a re-review must carry into
// phases 3 and 4, and the approved review an approve resume must post. Called
// once, where the review the run works on is established
func restoreReviewGate(tc *TaskContext) {
	gate, ok := task.DecodeReviewGate(tc.Task.ReviewGate)
	if !ok {
		return
	}
	tc.prReview.operatorInstructions = gate.Instructions
	if gate.Approved() {
		approved := gate
		tc.prReview.approvedReview = &approved
	}
}

// It is empty -- and therefore absent -- on a run the operator did not
// instruct, which is what keeps "a first run's do not" true.
func operatorInstructions(tc *TaskContext) string {
	if tc.prReview == nil {
		return ""
	}
	return tc.prReview.operatorInstructions
}

func stagePRAnatomy() Stage {
	return Stage{Name: "anatomy", Run: func(ctx context.Context, tc *TaskContext) error {
		dir, err := os.MkdirTemp("", fmt.Sprintf("pr-review-snapshot-task%d-*", tc.Task.ID))
		if err != nil {
			return fmt.Errorf("create pull request snapshot directory: %w", err)
		}
		tc.prReview.snapshotDir = dir
		headSHA, err := tc.PRSource.Snapshot(ctx, tc.Task.Owner, tc.Task.Repo, tc.Task.PRNumber, dir)
		if err != nil {
			return fmt.Errorf("snapshot pull request head: %w", err)
		}
		tc.prReview.headSHA = headSHA

		changed := make([]string, 0, len(tc.prReview.files))
		for _, f := range tc.prReview.files {
			changed = append(changed, f.Path)
		}
		blast, err := prreview.BlastRadius(os.DirFS(dir), changed)
		if err != nil {
			return fmt.Errorf("compute blast radius: %w", err)
		}
		tc.prReview.blastRadius = blast
		tc.prReview.clusters = prreview.ClusterFiles(tc.prReview.files)
		exposure, err := prreview.ExposureCounts(os.DirFS(dir), changed)
		if err != nil {
			return fmt.Errorf("compute exposure counts: %w", err)
		}
		tc.prReview.highExposure = prreview.HighExposureFiles(exposure)

		mission := prompts.PRReviewAnatomy(tc.prReview.metadata.Title, tc.prReview.metadata.Body, clip(tc.prReview.diff, 60000))
		if budgetExhausted(tc, "anatomy") {
			skipPhase(tc, "anatomy")
			return nil
		}
		res, err := runPRReviewAgent(ctx, tc, tc.prReview.snapshotDir, "anatomy", mission, 15, nil)
		if err != nil {
			return err
		}
		tc.prReview.narrative = res.Summary
		return nil
	}}
}

// The hallucination dimension competes for the same cap as everything else --
// "at most N dimensions" is a total, not a total plus one
// -- so it is added before MergeDimensions cuts the tail, never after.
func stagePRLenses() Stage {
	return Stage{Name: "lenses", Run: func(ctx context.Context, tc *TaskContext) error {
		if budgetExhausted(tc, "lenses") {
			skipPhase(tc, "lenses")
			return nil
		}
		// Each lens proposes dimensions from its own angle; code merges, dedups
		// and caps the result.
		lenses := prompts.PRReviewLenses()
		outputs := make([][]prreview.Dimension, len(lenses))
		errs := make([]error, len(lenses))
		forEachBounded(len(lenses), len(lenses), func(i int) {
			outputs[i], errs[i] = runLens(ctx, tc, lenses[i])
		})
		for i, err := range errs {
			if err != nil {
				return fmt.Errorf("lens %s: %w", lenses[i].Name, err)
			}
		}
		candidates := outputs
		if extra := prreview.HallucinationDimension(tc.prReview.aiGenerated); extra != nil {
			candidates = append(append([][]prreview.Dimension{}, outputs...), []prreview.Dimension{*extra})
		}
		tc.prReview.dimensions = prreview.MergeDimensions(candidates, prreview.MaxDimensionsFor(tc.prReview.depth))
		return nil
	}}
}

// runLens runs one phase-3 lens call and decodes its proposed dimensions.
func runLens(ctx context.Context, tc *TaskContext, lens prompts.Lens) ([]prreview.Dimension, error) {
	params := json.RawMessage(`{
		"type": "object",
		"properties": {
			"dimensions": {
				"type": "array",
				"items": {
					"type": "object",
					"properties": {
						"name": {"type": "string"},
						"prompt": {"type": "string", "description": "The reviewer's mission for this dimension, written for this PR."},
						"target_files": {"type": "array", "items": {"type": "string"}},
						"context_files": {"type": "array", "items": {"type": "string"}},
						"priority": {"type": "number"}
					},
					"required": ["name", "prompt", "target_files", "priority"]
				}
			}
		},
		"required": ["dimensions"]
	}`)
	mission := prompts.PRReviewLens(lens, tc.prReview.metadata.Title, tc.prReview.metadata.Body, clip(tc.prReview.diff, 60000), operatorInstructions(tc))
	res, err := runPRReviewAgent(ctx, tc, tc.prReview.snapshotDir, "lens-"+lens.Name, mission, 15, []agentrun.CaptureTool{{
		Name: "propose_dimensions", Description: "Record this lens's proposed review dimensions. Call exactly once, before finish.",
		Parameters: params, RequiredFields: []string{"dimensions"}, MaxCalls: 1,
	}})
	if err != nil {
		return nil, err
	}
	calls := res.Captures["propose_dimensions"]
	if len(calls) != 1 {
		return nil, fmt.Errorf("lens %s called propose_dimensions %d times (want exactly once)", lens.Name, len(calls))
	}
	var captured struct {
		Dimensions []struct {
			Name         string   `json:"name"`
			Prompt       string   `json:"prompt"`
			TargetFiles  []string `json:"target_files"`
			ContextFiles []string `json:"context_files"`
			Priority     float64  `json:"priority"`
		} `json:"dimensions"`
	}
	if err := json.Unmarshal(calls[0], &captured); err != nil {
		return nil, fmt.Errorf("decode lens %s dimensions: %w", lens.Name, err)
	}
	out := make([]prreview.Dimension, len(captured.Dimensions))
	for i, d := range captured.Dimensions {
		out[i] = prreview.Dimension{
			Name: d.Name, Prompt: d.Prompt, TargetFiles: d.TargetFiles,
			ContextFiles: d.ContextFiles, Priority: d.Priority,
		}
	}
	return out, nil
}

// A reviewer that exhausts its turn cap or deadline before its terminal tool
// call records StepFailed -- distinct from StepSucceeded for a reviewer that
// completed and found nothing -- so synthesis and the posted review can tell
// "unreviewed" from "reviewed-clean"
func stagePRReview() Stage {
	return Stage{Name: "review", Run: func(ctx context.Context, tc *TaskContext) error {
		if budgetExhausted(tc, "review") {
			skipPhase(tc, "review")
			return nil
		}
		dimensions := tc.prReview.dimensions
		findings := make([][]prreview.Finding, len(dimensions))
		forEachBounded(prReviewConcurrency, len(dimensions), func(i int) {
			findings[i] = runReviewer(ctx, tc, dimensions[i])
		})
		var all []prreview.Finding
		for _, f := range findings {
			all = append(all, f...)
		}
		tc.prReview.findings = all
		return nil
	}}
}

// runReviewer runs one reviewer call and returns its findings, or none if
// it failed.
func runReviewer(ctx context.Context, tc *TaskContext, dim prreview.Dimension) []prreview.Finding {
	mission := prompts.PRReviewReviewer(dim.Prompt, strings.Join(dim.TargetFiles, ", "), operatorInstructions(tc))
	name := "reviewer-" + dim.Name
	res, runErr := runReviewerAgent(ctx, tc, name, mission, []agentrun.CaptureTool{reportFindingsTool})
	if runErr != nil || res.Status != agentrun.StatusPassed {
		tc.prReview.reviewerFailures.Add(1)
		return nil
	}
	findings, err := decodeReportedFindings(res.Captures["report_findings"], dim.Name)
	if err != nil {
		tc.prReview.reviewerFailures.Add(1)
		return nil
	}
	return findings
}

var reportFindingsSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"findings": {
			"type": "array",
			"items": {
				"type": "object",
				"properties": {
					"file": {"type": "string"},
					"line_start": {"type": "integer"},
					"line_end": {"type": "integer"},
					"severity": {"type": "string", "enum": ["critical", "important", "suggestion", "nitpick"]},
					"title": {"type": "string"},
					"body": {"type": "string"},
					"suggestion": {"type": "string"},
					"evidence": {"type": "string"},
					"confidence": {"type": "number"},
					"tags": {"type": "array", "items": {"type": "string"}}
				},
				"required": ["file", "line_start", "severity", "title", "body", "evidence", "confidence"]
			}
		}
	},
	"required": ["findings"]
}`)

// reportFindingsTool is the capture tool every findings-reporting call
// registers, at the shape reportFindingsSchema names.
var reportFindingsTool = agentrun.CaptureTool{
	Name: "report_findings", Description: "Record findings. Call exactly once, before finish.",
	Parameters: reportFindingsSchema, RequiredFields: []string{"findings"}, MaxCalls: 1,
}

// decodeReportedFindings decodes a report_findings capture into findings
// tagged with dimension. No capture or bad JSON returns an error the caller
// treats as no findings.
func decodeReportedFindings(calls []json.RawMessage, dimension string) ([]prreview.Finding, error) {
	if len(calls) != 1 {
		return nil, fmt.Errorf("report_findings called %d times (want exactly once)", len(calls))
	}
	var captured struct {
		Findings []struct {
			File       string   `json:"file"`
			LineStart  int      `json:"line_start"`
			LineEnd    int      `json:"line_end"`
			Severity   string   `json:"severity"`
			Title      string   `json:"title"`
			Body       string   `json:"body"`
			Suggestion string   `json:"suggestion"`
			Evidence   string   `json:"evidence"`
			Confidence float64  `json:"confidence"`
			Tags       []string `json:"tags"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(calls[0], &captured); err != nil {
		return nil, fmt.Errorf("decode findings: %w", err)
	}
	out := make([]prreview.Finding, len(captured.Findings))
	for i, f := range captured.Findings {
		lineEnd := f.LineEnd
		if lineEnd == 0 {
			lineEnd = f.LineStart
		}
		out[i] = prreview.Finding{
			Dimension: dimension, File: f.File, LineStart: f.LineStart, LineEnd: lineEnd,
			Severity: prreview.Severity(f.Severity), Title: f.Title, Body: f.Body,
			Suggestion: f.Suggestion, Evidence: f.Evidence, Confidence: f.Confidence, Tags: f.Tags,
		}
	}
	return out, nil
}

// prReviewMaxSteps bounds one reviewer's tool-loop iterations. Exhausting it
// (or the wall-clock budget) before the terminal finish call is exactly the
// "turn cap or deadline" case the phase-4 status distinction exists for.
const prReviewMaxSteps = 25

// runReviewerAgent runs one reviewer call and records its step as failed when
// it stopped before its terminal tool call, succeeded otherwise.
func runReviewerAgent(
	ctx context.Context, tc *TaskContext, name, mission string, captureTools []agentrun.CaptureTool,
) (agentrun.Result, error) {
	modelRef, err := config.ResolveModel(tc.Cfg.Models, "", config.PurposeAgent)
	if err != nil {
		return agentrun.Result{}, err
	}
	req := agentrun.Request{
		Version: agentrun.ProtocolVersion, TaskID: tc.Task.ID, Attempt: tc.Task.Attempt,
		Stage: name, Workflow: tc.Task.Workflow, Model: modelRef,
		ContextWindow: modelContextBudget(tc.Cfg, modelRef),
		Mission:       mission, ExtraRules: tc.withInstructions(""), ReadOnly: true,
		Budget:       agentrun.Budget{MaxSteps: prReviewMaxSteps, WallClock: tc.Cfg.Budgets.WallClock.Std()},
		CaptureTools: captureTools,
	}
	stepID, _, err := tc.startChildStep(ctx, task.StepKindAgent, name)
	if err != nil {
		return agentrun.Result{}, err
	}
	res, runErr := tc.Agent.Run(ctx, tc.prReview.snapshotDir, req, tc.reporter(ctx, name))
	tc.prReview.tokensSpent.Add(int64(res.TokensUsed))
	to, detail := taskstate.StepSucceeded, res.Summary
	switch {
	case runErr != nil:
		to, detail = taskstate.StepFailed, runErr.Error()
	case res.Status != agentrun.StatusPassed:
		to, detail = taskstate.StepFailed, fmt.Sprintf("reviewer did not complete (%s: %s)", res.Status, res.StopReason)
	}
	if ferr := tc.finishChildStep(ctx, stepID, to, detail, int64(res.TokensUsed)); ferr != nil {
		return res, ferr
	}
	tc.prReview.tokensSpent.Add(int64(res.TokensUsed))
	return res, runErr
}

func stagePRSynthesis() Stage {
	return Stage{Name: "synthesis", Run: func(_ context.Context, tc *TaskContext) error {
		scored := prreview.Score(tc.prReview.findings, prreview.ScoreInputs{
			AIGenerated:      tc.prReview.aiGenerated,
			BlastRadiusFiles: len(tc.prReview.blastRadius),
		})
		tc.prReview.scored = prreview.CapInlineComments(scored)
		return nil
	}}
}

// stagePROutput polishes and posts the findings. A budget-exhausted run skips
// polishing but always posts.
func stagePROutput() Stage {
	return Stage{Name: "output", Run: func(ctx context.Context, tc *TaskContext) error {
		detail, err := runPROutputPhase(ctx, tc)
		if err != nil {
			return err
		}
		tc.Outcome = Outcome{Status: StatusCompleted, Detail: detail}
		return nil
	}}
}

// An approve resume posts the recorded review the operator answered, not the
// one this run recomputed: the engine has no partway resume, so the resumed
// phases recompute every finding, and only the recorded document is the review
// the operator saw.
func runPROutputPhase(ctx context.Context, tc *TaskContext) (string, error) {
	if approved := tc.prReview.approvedReview; approved != nil {
		return postApprovedReview(ctx, tc, *approved)
	}
	if budgetExhausted(tc, "output") {
		skipPhase(tc, "output")
	} else {
		polished := make([]prreview.ScoredFinding, len(tc.prReview.scored))
		forEachBounded(prReviewConcurrency, len(tc.prReview.scored), func(i int) {
			polished[i] = polishFinding(ctx, tc, tc.prReview.scored[i])
		})
		tc.prReview.scored = polished
	}

	if err := postPRReview(ctx, tc); err != nil {
		return "", fmt.Errorf("post review: %w", err)
	}
	detail := fmt.Sprintf("posted %d finding(s) as %s", len(tc.prReview.scored), reviewEvent(tc.prReview.scored, tc.prReview.ownPR))
	if len(tc.prReview.skippedPhases) > 0 {
		detail += fmt.Sprintf("; skipped: %s", strings.Join(tc.prReview.skippedPhases, ", "))
	}
	return detail, nil
}

// polishFinding runs one phase-9 polish call, tightening a finding's wording.
// It keeps the original finding unchanged on any failure.
func polishFinding(ctx context.Context, tc *TaskContext, f prreview.ScoredFinding) prreview.ScoredFinding {
	params := json.RawMessage(`{
		"type": "object",
		"properties": {"body": {"type": "string", "description": "The tightened finding body."}},
		"required": ["body"]
	}`)
	mission := prompts.PRReviewPolish(f.Title, f.Body)
	res, err := runPRReviewAgent(ctx, tc, tc.prReview.snapshotDir, "polish", mission, 4, []agentrun.CaptureTool{{
		Name: "polish", Description: "Record the tightened comment body. Call exactly once, before finish.",
		Parameters: params, RequiredFields: []string{"body"}, MaxCalls: 1,
	}})
	if err != nil {
		return f
	}
	calls := res.Captures["polish"]
	if len(calls) != 1 {
		return f
	}
	var captured struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(calls[0], &captured); err != nil || captured.Body == "" {
		return f
	}
	f.Body = captured.Body
	return f
}

// postApprovedReview posts the review the operator approved, filtered by
// their selection, against the pull request and head the offer recorded. It
// polishes nothing: the wording the operator approved is the wording that
// posts.
func postApprovedReview(ctx context.Context, tc *TaskContext, gate task.ReviewGate) (string, error) {
	posted := prreview.PostedFindings(gate.Posted())
	if len(posted) == 0 {
		return "operator approved no findings; nothing posted", nil
	}
	if err := postReview(ctx, tc, gate.Owner, gate.Repo, gate.PRNumber, gate.HeadSHA, posted); err != nil {
		return "", fmt.Errorf("post approved review: %w", err)
	}
	return fmt.Sprintf("posted %d finding(s) approved by the operator as %s", len(posted), prreview.ReviewEventFor(posted)), nil
}

// forgeReview renders findings as one forge review: findings on a line the
// diff shows (added or context) as inline comments, findings on a line
// outside the diff as a list in the review body (a forge rejects the whole
// review over one comment it cannot place), and REQUEST_CHANGES when any
// finding blocks, unless the task opened the pull request itself.
func forgeReview(findings []prreview.ScoredFinding, files []prreview.FileChange, ownPR bool) Review {
	review := Review{Event: string(reviewEvent(findings, ownPR))}
	var unanchored []string
	for _, f := range findings {
		if prreview.MapLine(files, f.File, f.LineStart) == prreview.LineOutside {
			where := f.File
			if f.LineStart > 0 {
				where = fmt.Sprintf("%s:%d", f.File, f.LineStart)
			}
			unanchored = append(unanchored, fmt.Sprintf("- `%s`: %s", where, f.Body))
			continue
		}
		review.Comments = append(review.Comments, ReviewComment{Path: f.File, Line: f.LineStart, Body: f.Body})
	}
	if len(unanchored) > 0 {
		review.Body = "Findings outside the diff:\n\n" + strings.Join(unanchored, "\n")
	}
	return review
}

// reviewEvent is the event a review posts as: a forge refuses REQUEST_CHANGES
// from the pull request's author.
func reviewEvent(findings []prreview.ScoredFinding, ownPR bool) prreview.ReviewEvent {
	if ownPR {
		return prreview.ReviewEventComment
	}
	return prreview.ReviewEventFor(findings)
}

// postPRReview posts every finding as one forge review.
func postPRReview(ctx context.Context, tc *TaskContext) error {
	if len(tc.prReview.scored) == 0 {
		return nil
	}
	return postReview(ctx, tc, tc.Task.Owner, tc.Task.Repo, tc.Task.PRNumber, tc.prReview.headSHA, tc.prReview.scored)
}

// postReview posts findings as one review. A forge that refuses an inline
// placement rejects the whole review, so on failure the findings are posted
// again with none inline.
func postReview(ctx context.Context, tc *TaskContext, owner, repo string, number int, headSHA string, findings []prreview.ScoredFinding) error {
	review := forgeReview(findings, tc.prReview.files, tc.prReview.ownPR)
	places := make([]string, 0, len(review.Comments))
	for _, c := range review.Comments {
		places = append(places, fmt.Sprintf("%s:%d", c.Path, c.Line))
	}
	tc.Log.InfoContext(ctx, "posting review", "inline", places, "body_bytes", len(review.Body), "diff_files", len(tc.prReview.files))
	err := tc.Forge.CreateReviewComments(ctx, owner, repo, number, headSHA, review)
	if err == nil {
		return nil
	}
	if len(review.Comments) == 0 {
		return fmt.Errorf("%w (no inline comments; %d diff files)", err, len(tc.prReview.files))
	}
	tc.Log.WarnContext(ctx, "forge refused inline review comments; posting them in the body", "err", err, "inline", places)
	if retry := tc.Forge.CreateReviewComments(ctx, owner, repo, number, headSHA, forgeReview(findings, nil, tc.prReview.ownPR)); retry != nil {
		// The same refusal twice was never about placement; say it once.
		if retry.Error() == err.Error() {
			return err
		}
		return fmt.Errorf("%w (inline at %s); without inline comments: %w", err, strings.Join(places, ", "), retry)
	}
	return nil
}

// runPRReviewAgent runs one read-only agent call in workspace and returns an
// error for any result that did not pass.
func runPRReviewAgent(
	ctx context.Context, tc *TaskContext, workspace, name, mission string, maxSteps int, captureTools []agentrun.CaptureTool,
) (agentrun.Result, error) {
	res, err := runPRReviewAgentRecorded(ctx, tc, workspace, name, mission, maxSteps, captureTools)
	if err != nil {
		return res, err
	}
	if res.Status != agentrun.StatusPassed {
		detail := res.Detail
		if detail == "" {
			detail = res.Summary
		}
		return res, fmt.Errorf("%s %s (%s): %s", name, res.Status, res.StopReason, clip(detail, 2000))
	}
	return res, nil
}

// runPRReviewAgentRecorded builds the request for a pr-review agent call,
// records its step, and returns the runtime's result unchanged.
func runPRReviewAgentRecorded(
	ctx context.Context, tc *TaskContext, workspace, name, mission string, maxSteps int, captureTools []agentrun.CaptureTool,
) (agentrun.Result, error) {
	modelRef, err := config.ResolveModel(tc.Cfg.Models, "", config.PurposeAgent)
	if err != nil {
		return agentrun.Result{}, err
	}
	req := agentrun.Request{
		Version: agentrun.ProtocolVersion, TaskID: tc.Task.ID, Attempt: tc.Task.Attempt,
		Stage: name, Workflow: tc.Task.Workflow, Model: modelRef,
		ContextWindow: modelContextBudget(tc.Cfg, modelRef),
		Mission:       mission, ExtraRules: tc.withInstructions(""), ReadOnly: true,
		Budget:       agentrun.Budget{MaxSteps: maxSteps, WallClock: tc.Cfg.Budgets.WallClock.Std()},
		CaptureTools: captureTools,
	}
	res, err := tc.RunAgentChild(ctx, name, "", modelRef, func() (agentrun.Result, error) {
		return tc.Agent.Run(ctx, workspace, req, tc.reporter(ctx, name))
	})
	tc.prReview.tokensSpent.Add(int64(res.TokensUsed))
	return res, err
}

// forEachBounded runs fn(0) through fn(n-1), at most limit at a time, and waits
// for all of them.
func forEachBounded(limit, n int, fn func(i int)) {
	if n == 0 {
		return
	}
	if limit <= 0 || limit > n {
		limit = n
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			fn(i)
		}(i)
	}
	wg.Wait()
}
