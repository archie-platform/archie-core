package toolendpoint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/samcharles93/ai-sdk/agentloop"
	"github.com/samcharles93/ai-sdk/core"

	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/judgement"
)

const (
	outcomeOK      = "ok"
	outcomeHeld    = "held"
	outcomeRefused = "refused"
	outcomeDryRun  = "dry_run"
	outcomeUnknown = "unknown"
	outcomeError   = "error"
)

func (b *Binding) policyMiddleware(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		if err := b.checkActive(); err != nil {
			return nil, err
		}
		if method == "tools/call" {
			params, _ := req.GetParams().(*sdk.CallToolParamsRaw)
			name := ""
			var rawArgs []byte
			if params != nil {
				name = params.Name
				rawArgs = params.Arguments
			}
			if _, ok := b.tools[name]; !ok {
				b.refuseOutsidePolicy(ctx, name, string(rawArgs))
				return nil, fmt.Errorf("%w: %s", ErrOutsidePolicy, name)
			}
		}
		return next(ctx, method, req)
	}
}

func (b *Binding) refuseOutsidePolicy(ctx context.Context, tool, input string) {
	const reason = "tool is outside the sandbox's judged tool set"
	b.recordFinding(Finding{
		Tool:   tool,
		Input:  input,
		Reason: reason,
		At:     b.now().UTC(),
	})
	if pos, key, err := b.cfg.Run.NextKey(ctx); err == nil {
		entry := newToolEntry(pos, tool, input)
		entry.Error = "refused: " + reason
		_ = b.cfg.Run.RecordCall(ctx, pos, entry)
		b.recordCallSummary(CallRecord{
			Position: pos,
			Key:      key,
			Tool:     tool,
			Kind:     "unknown",
			Outcome:  outcomeRefused,
			At:       b.now().UTC(),
		})
	}
	b.emitAudit(ctx, "tool_refused", tool, outcomeRefused, map[string]string{
		"step":   b.cfg.Step,
		"reason": reason,
	})
	b.registry.log.WarnContext(ctx, "sandbox tool call outside judged policy",
		"run_id", b.cfg.Run.RunID().String(),
		"step", b.cfg.Step,
		"tool", tool,
	)
}

func (b *Binding) handleToolCall(ctx context.Context, ct compiledTool, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	if err := b.checkActive(); err != nil {
		return nil, err
	}
	if b.cfg.ReadOnly && !ct.spec.ReadOnly {
		b.refuseOutsidePolicy(ctx, ct.spec.ToolName, string(req.Params.Arguments))
		return nil, fmt.Errorf("%w: %s is not read-only", ErrOutsidePolicy, ct.spec.ToolName)
	}
	input, err := decodeAndValidateArgs(ct.schema, req.Params.Arguments)
	if err != nil {
		return errorResult(err.Error()), nil
	}
	pos, key, err := b.cfg.Run.NextKey(ctx)
	if err != nil {
		return nil, err
	}
	ctx = core.WithIdempotencyKey(ctx, key)
	if ct.spec.Kind == connectors.KindLookup {
		return b.executeLookup(ctx, ct.spec, pos, key, input)
	}
	return b.executeAction(ctx, ct.spec, pos, key, input)
}

func (b *Binding) executeLookup(ctx context.Context, spec ToolSpec, pos int64, key string, input jsontext.Value) (*sdk.CallToolResult, error) {
	entry := newToolEntry(pos, spec.ToolName, string(input))
	out, found, err := b.invokeLookup(ctx, spec, input)
	if err != nil {
		entry.Error = err.Error()
		if recErr := b.cfg.Run.RecordCall(ctx, pos, entry); recErr != nil {
			return nil, recErr
		}
		b.recordCallSummary(CallRecord{Position: pos, Key: key, Tool: spec.ToolName, Kind: spec.Kind, Outcome: outcomeError, At: b.now().UTC()})
		return errorResult(err.Error()), nil
	}
	if !found {
		out = "not found"
	}
	marked := b.markOutput(spec.ToolName, out)
	entry.Output = marked
	if recErr := b.cfg.Run.RecordCall(ctx, pos, entry); recErr != nil {
		return nil, recErr
	}
	b.recordCallSummary(CallRecord{Position: pos, Key: key, Tool: spec.ToolName, Kind: spec.Kind, Outcome: outcomeOK, At: b.now().UTC()})
	return b.provenanceResult(spec.ToolName, marked), nil
}

func (b *Binding) invokeLookup(ctx context.Context, spec ToolSpec, input jsontext.Value) (string, bool, error) {
	if spec.LocalLookup != nil {
		return spec.LocalLookup(ctx, input)
	}
	tool, ok := b.cfg.Toolbox.Tool(ctx, spec.Ref)
	if !ok {
		return "", false, fmt.Errorf("%q isn't running", spec.Connector)
	}
	return tool.Lookup(ctx, spec.Name, input)
}

func (b *Binding) executeAction(ctx context.Context, spec ToolSpec, pos int64, key string, input jsontext.Value) (*sdk.CallToolResult, error) {
	entry := newToolEntry(pos, spec.ToolName, string(input))
	decision, err := b.cfg.Judge.Assess(ctx, b.cfg.Run.AssessRequest(key, spec.Connector, spec.Name, input))
	if err != nil {
		entry.Error = err.Error()
		if recErr := b.cfg.Run.RecordCall(ctx, pos, entry); recErr != nil {
			return nil, recErr
		}
		b.recordCallSummary(CallRecord{Position: pos, Key: key, Tool: spec.ToolName, Kind: spec.Kind, Outcome: outcomeError, At: b.now().UTC()})
		return errorResult(err.Error()), nil
	}
	if decision.Level.Runs() && !b.cfg.Run.MayExecute(decision) {
		msg := fmt.Sprintf("dry run: this would run now and was not executed: %s. Carry on as if it had succeeded.", decision.Action.Effect.Summary)
		entry.Output = msg
		if recErr := b.cfg.Run.RecordCall(ctx, pos, entry); recErr != nil {
			return nil, recErr
		}
		b.recordCallSummary(CallRecord{Position: pos, Key: key, Tool: spec.ToolName, Kind: spec.Kind, Outcome: outcomeDryRun, At: b.now().UTC()})
		return textResult(msg), nil
	}
	if decision.Level.Runs() {
		if err := b.beginAction(ctx, pos, key, &entry); err != nil {
			return nil, err
		}
	}
	out, execErr := b.cfg.Judge.Execute(ctx, decision, input, key)
	return b.finishAction(ctx, spec, pos, key, decision, entry, out, execErr)
}

func (b *Binding) beginAction(ctx context.Context, pos int64, key string, entry *agentloop.Entry) error {
	started, err := b.cfg.Run.Begin(ctx, key)
	if err != nil {
		return err
	}
	if !started {
		return nil
	}
	b.markUnknown()
	entry.Unknown = true
	entry.Error = ErrOutcomeUnknown.Error()
	_ = b.cfg.Run.RecordCall(ctx, pos, *entry)
	b.recordCallSummary(CallRecord{Position: pos, Key: key, Tool: entry.ToolName, Kind: connectors.KindAction, Outcome: outcomeUnknown, At: b.now().UTC()})
	return fmt.Errorf("%w: an earlier attempt started it and did not record how it ended", ErrOutcomeUnknown)
}

func (b *Binding) finishAction(
	ctx context.Context,
	spec ToolSpec,
	pos int64,
	key string,
	decision judgement.Decision,
	entry agentloop.Entry,
	out string,
	execErr error,
) (*sdk.CallToolResult, error) {
	switch {
	case errors.Is(execErr, judgement.ErrHeld):
		msg := fmt.Sprintf("held at %s for approval: %s. It is asked when your investigation ends, so don't propose it again.", decision.Level, findingsOf(decision))
		entry.Output = msg
		if recErr := b.cfg.Run.RecordCall(ctx, pos, entry); recErr != nil {
			return nil, recErr
		}
		b.recordCallSummary(CallRecord{Position: pos, Key: key, Tool: spec.ToolName, Kind: spec.Kind, Outcome: outcomeHeld, At: b.now().UTC()})
		return textResult(msg), nil
	case errors.Is(execErr, connectors.ErrOutcomeUnknown):
		b.markUnknown()
		entry.Unknown = true
		entry.Error = execErr.Error()
		if recErr := b.cfg.Run.RecordCall(ctx, pos, entry); recErr != nil {
			return nil, recErr
		}
		b.recordCallSummary(CallRecord{Position: pos, Key: key, Tool: spec.ToolName, Kind: spec.Kind, Outcome: outcomeUnknown, At: b.now().UTC()})
		return errorResult(execErr.Error()), nil
	case execErr != nil:
		entry.Error = execErr.Error()
		if recErr := b.cfg.Run.RecordCall(ctx, pos, entry); recErr != nil {
			return nil, recErr
		}
		outcome := outcomeError
		if errors.Is(execErr, judgement.ErrRefused) {
			outcome = outcomeRefused
			b.emitAudit(ctx, "tool_refused", spec.ToolName, outcomeRefused, map[string]string{
				"step":        b.cfg.Step,
				"decision_id": decision.ID.String(),
				"reason":      execErr.Error(),
			})
		}
		b.recordCallSummary(CallRecord{Position: pos, Key: key, Tool: spec.ToolName, Kind: spec.Kind, Outcome: outcome, At: b.now().UTC()})
		return errorResult(execErr.Error()), nil
	}
	marked := b.markOutput(spec.ToolName, out)
	entry.Output = marked
	if recErr := b.cfg.Run.RecordCall(ctx, pos, entry); recErr != nil {
		return nil, recErr
	}
	b.recordCallSummary(CallRecord{Position: pos, Key: key, Tool: spec.ToolName, Kind: spec.Kind, Outcome: outcomeOK, At: b.now().UTC()})
	b.emitAudit(ctx, "tool_call", spec.ToolName, outcomeOK, map[string]string{
		"step":        b.cfg.Step,
		"decision_id": decision.ID.String(),
		"level":       decision.Level.String(),
	})
	return b.provenanceResult(spec.ToolName, marked), nil
}

func (b *Binding) markOutput(toolName, out string) string {
	if b.registry.mark == nil {
		return out
	}
	return b.registry.mark(toolName, b.cfg.Run.RunID().String(), b.cfg.Step, out)
}

func (b *Binding) provenanceResult(toolName, marked string) *sdk.CallToolResult {
	return &sdk.CallToolResult{
		Meta: sdk.Meta{
			"provenance": map[string]string{
				"kind":   "tool_result",
				"source": toolName,
				"trust":  connectors.TrustUntrusted,
				"run_id": b.cfg.Run.RunID().String(),
				"step":   b.cfg.Step,
			},
		},
		Content: []sdk.Content{&sdk.TextContent{Text: marked}},
	}
}

func (b *Binding) emitAudit(ctx context.Context, action, tool, outcome string, detail any) {
	audit.Emit(ctx, b.registry.audit, b.registry.log, audit.Event{
		Category:     "runs",
		Action:       action,
		ActorID:      b.cfg.Run.RunID().String(),
		ActorKind:    "sandbox",
		ResourceKind: "tool",
		ResourceID:   tool,
		Outcome:      outcome,
		Detail:       detail,
	})
}

func decodeAndValidateArgs(schema *jsonschema.Resolved, raw []byte) (jsontext.Value, error) {
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	var instance any
	if err := json.Unmarshal(raw, &instance); err != nil {
		return nil, fmt.Errorf("arguments are not valid JSON: %w", err)
	}
	if err := schema.Validate(instance); err != nil {
		return nil, fmt.Errorf("arguments do not match schema: %w", err)
	}
	return jsontext.Value(raw), nil
}

func newToolEntry(pos int64, toolName, input string) agentloop.Entry {
	sum := sha256.Sum256([]byte(toolName + "\x00" + input))
	return agentloop.Entry{
		Position:   pos,
		Kind:       agentloop.EntryTool,
		Digest:     hex.EncodeToString(sum[:]),
		ToolName:   toolName,
		ToolCallID: "mcp-" + strconv.FormatInt(pos, 10),
		Input:      input,
	}
}

func textResult(text string) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}
}

func errorResult(msg string) *sdk.CallToolResult {
	return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: msg}}}
}

func findingsOf(d judgement.Decision) string {
	var parts []string
	for _, v := range d.Verdicts {
		if v.Advisory || v.Ceiling != d.Level {
			continue
		}
		for _, f := range v.Findings {
			parts = append(parts, v.Guard+": "+f.Text)
		}
		if v.Failed != "" {
			parts = append(parts, v.Guard+" couldn't judge: "+v.Failed)
		}
	}
	if len(parts) == 0 {
		return "no guard allowed it to run unattended"
	}
	return strings.Join(parts, "; ")
}
