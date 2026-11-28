package modelloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"github.com/samcharles93/ai-sdk/agentloop"
	"github.com/samcharles93/ai-sdk/core"
	errx "github.com/samcharles93/ai-sdk/error"
	"github.com/samcharles93/ai-sdk/runtime"

	"github.com/archie-platform/archie-core/internal/agentexec"
	"github.com/archie-platform/archie-core/internal/domain/agentrun"
	"github.com/archie-platform/archie-core/internal/prompts"
	"github.com/archie-platform/archie-core/internal/taskstate"
	"github.com/archie-platform/archie-core/internal/tools"
)

type loopFunc func(context.Context, agentloop.Config) (agentloop.Result, error)

// LoopRunner executes one workflow stage through ai-sdk's agent loop. It is
// worker-local: archie-agent owns the complete workflow and uses this runner
// for each stage inside its task-scoped container.
type LoopRunner struct {
	runtime *runtime.Runtime
	log     *slog.Logger
	run     loopFunc
	tools   *tools.Registry

	// Limits bounds the size of tool results fed back into the stage. The
	// zero value applies no limits.
	Limits ToolLimits
	// AllowTools is the allowlist over archie-added tools. Nil allows
	// all. Capture tools and agentloop's built-in file tools are never
	// filtered.
	AllowTools []string
}

func NewLoopRunner(
	rt *runtime.Runtime,
	log *slog.Logger,
	registries ...*tools.Registry,
) *LoopRunner {
	runner := &LoopRunner{runtime: rt, log: log, run: agentloop.Run}
	if len(registries) > 0 {
		runner.tools = registries[0]
	}
	return runner
}

// workspaceToolset is the central toolset a task agent never gets: its tools
// work on the chat workspace and bypass ReadOnly and ProtectPaths.
const workspaceToolset = "workspace"

func (r *LoopRunner) Run(ctx context.Context, workspace string, req agentrun.Request, report agentrun.Reporter) (agentrun.Result, error) {
	if err := req.Validate(); err != nil {
		return agentrun.Result{}, err
	}
	if r.runtime == nil {
		return agentrun.Result{}, fmt.Errorf("agent runtime is not configured")
	}
	if r.run == nil {
		return agentrun.Result{}, fmt.Errorf("agent loop is not configured")
	}

	notes := &memoryNotes{initial: req.Notes}
	captures := make(map[string][]json.RawMessage)
	toolOpts := r.Limits.Options(workspaceToolset)
	toolOpts.OnToolCall = report.ToolCall
	centralTools, err := BuildToolSet(r.tools, toolOpts)
	if err != nil {
		return agentrun.Result{}, fmt.Errorf("build central tool set: %w", err)
	}
	captureTools := captureToolSet(req.CaptureTools, captures)
	log := r.logger(req)
	progress := newProgressLog(log)
	modelHooks, toolHooks := []core.ModelHook{progress}, []core.ToolHook{progress}
	if report.Transcript != nil {
		recorder := newTranscript(report.Transcript)
		modelHooks, toolHooks = append(modelHooks, recorder), append(toolHooks, recorder)
	}
	res, err := r.run(ctx, agentloop.Config{
		Runtime:  r.runtime,
		ModelRef: req.Model,
		WorkDir:  workspace,

		MaxParallelToolCalls: MaxParallelToolCalls,
		Mission:              missionWithHistory(req),
		ExtraRules:           prompts.ProjectScopedRules(workspace, req.ExtraRules),
		Notes:                notes,
		Gate:                 toAgentGate(req.Gate),
		Preflight:            toAgentCommands(req.Preflight),
		Budget: agentloop.Budget{
			MaxSteps:  req.Budget.MaxSteps,
			WallClock: req.Budget.WallClock,
		},
		Compact: agentloop.CompactionConfig{
			Enabled:        req.ContextWindow > 0,
			ContextWindow:  req.ContextWindow,
			ThresholdRatio: 0.5,
			TargetRatio:    0.15,
		},
		Completion:   agentloop.CompletionForceFinish,
		ReadOnly:     req.ReadOnly,
		ProtectPaths: agentexec.ProtectionMatcher(req.Protection, req.ReadOnly),
		Extra: mergeToolSets(
			allowedTools(centralTools, r.AllowTools),
			captureTools,
		),
		ModelHooks: modelHooks,
		ToolHooks:  toolHooks,
		Logger:     log,
	})
	result := resultFromRun(req, res, notes.appended, captures)
	if cause := context.Cause(ctx); cause != nil {
		return result, cause
	}
	return result, providerBlocked(err)
}

// providerBlocked marks a provider refusal the operator must fix: a rejected
// credential, or an account without credit. Retrying either fails the same way.
func providerBlocked(err error) error {
	failure, ok := errors.AsType[*errx.ProviderError](err)
	if !ok {
		return err
	}
	switch failure.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return &agentrun.BlockedError{Blocker: taskstate.BlockerModelCredential, Err: err}
	case http.StatusPaymentRequired:
		return &agentrun.BlockedError{Blocker: taskstate.BlockerModelCredit, Err: err}
	}
	return err
}

func resultFromRun(req agentrun.Request, res agentloop.Result, appended []string, captures map[string][]json.RawMessage) agentrun.Result {
	result := agentrun.Result{
		Version:    agentrun.ProtocolVersion,
		TaskID:     req.TaskID,
		Attempt:    req.Attempt,
		Stage:      req.Stage,
		Status:     string(res.Status),
		StopReason: res.StopReason,
		Changes:    res.Changes,
		Iterations: res.Iterations,
		TokensUsed: res.TokensUsed,
		Usage: agentrun.Usage{
			PromptTokens:        res.Usage.PromptTokens,
			CompletionTokens:    res.Usage.CompletionTokens,
			TotalTokens:         res.Usage.TotalTokens,
			CachedTokens:        res.Usage.CachedTokens,
			CacheCreationTokens: res.Usage.CacheCreationTokens,
		},
		Summary:       res.Summary,
		Detail:        res.Detail,
		AppendedNotes: appended,
		Captures:      captures,
	}
	// agentloop may return a zero-valued status on early exit (model
	// connectivity failure, empty response, etc.). Normalise it to a
	// known value so protocol validation always passes.
	if result.Status == "" {
		result.Status = "blocked"
		result.Detail = "agent returned no status (possible model connectivity issue)"
	}
	return result
}

func (r *LoopRunner) logger(req agentrun.Request) *slog.Logger {
	if r.log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return r.log.With("task", req.TaskID, "attempt", req.Attempt, "stage", req.Stage, "model", req.Model)
}

func toAgentGate(g agentrun.Gate) agentloop.GateConfig {
	return agentloop.GateConfig{
		Commands:               toAgentCommands(g.Commands),
		MaxConsecutiveFailures: g.MaxConsecutiveFailures,
	}
}

func toAgentCommands(commands []agentrun.Command) []agentloop.GateCommand {
	out := make([]agentloop.GateCommand, 0, len(commands))
	for _, command := range commands {
		out = append(out, agentloop.GateCommand{
			Name: command.Name, Argv: command.Argv, ExpectFailure: command.ExpectFailure,
		})
	}
	return out
}

func captureToolSet(specs []agentrun.CaptureTool, captures map[string][]json.RawMessage) core.ToolSet {
	tools := make(core.ToolSet, len(specs))
	for _, spec := range specs {
		tools[spec.Name] = core.NewTool(spec.Name, spec.Description, spec.Parameters,
			makeCaptureHandler(spec, captures))
	}
	return tools
}

// makeCaptureHandler builds a tool handler that validates and records
// capture-tool invocations.
func makeCaptureHandler(spec agentrun.CaptureTool, captures map[string][]json.RawMessage) func(context.Context, string) (string, error) {
	return func(_ context.Context, input string) (string, error) {
		value := json.RawMessage(input)
		reply, ok := agentexec.AcceptCapture(spec, len(captures[spec.Name]), value)
		if ok {
			captures[spec.Name] = append(captures[spec.Name], append(json.RawMessage(nil), value...))
		}
		return reply, nil
	}
}

// allowedTools keeps the tools allow names; a nil allow keeps them all.
func allowedTools(set core.ToolSet, allow []string) core.ToolSet {
	if allow == nil {
		return set
	}
	kept := core.ToolSet{}
	for name, tool := range set {
		if slices.Contains(allow, name) {
			kept[name] = tool
		}
	}
	return kept
}

// mergeToolSets combines tool sets into one; later sets win on name
// collisions.
func mergeToolSets(sets ...core.ToolSet) core.ToolSet {
	merged := core.ToolSet{}
	for _, set := range sets {
		maps.Copy(merged, set)
	}
	return merged
}

type memoryNotes struct {
	initial  string
	appended []string
}

func (n *memoryNotes) Load(context.Context) (string, error) { return n.initial, nil }

func (n *memoryNotes) Append(_ context.Context, entry string) error {
	n.appended = append(n.appended, entry)
	return nil
}
