package runs

import (
	"context"

	"github.com/samcharles93/ai-sdk/chat"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// Attribute names are stable: a span-metrics generator groups by them, so keep
// their values bounded (ids and names, never free text).
const (
	attrRun      = attribute.Key("archie.run.id")
	attrWorkflow = attribute.Key("archie.workflow")
	attrStep     = attribute.Key("archie.step")
	attrStepType = attribute.Key("archie.step.type")
	attrAttempt  = attribute.Key("archie.attempt")
	attrOutcome  = attribute.Key("archie.outcome")
	attrModel    = attribute.Key("gen_ai.request.model")
	attrInputTok = attribute.Key("gen_ai.usage.input_tokens")
	attrOutTok   = attribute.Key("gen_ai.usage.output_tokens")
	attrConn     = attribute.Key("archie.connector")
	attrTool     = attribute.Key("archie.tool")
	attrToolKind = attribute.Key("archie.tool.kind")
	attrWaitKey  = attribute.Key("archie.approval.key")
)

func tracer() trace.Tracer {
	return otel.Tracer("github.com/archie-platform/archie-core/modules/runs")
}

func runAttrs(run store.Run) []attribute.KeyValue {
	return []attribute.KeyValue{
		attrRun.String(run.ID.String()),
		attrWorkflow.String(run.Workflow),
		attrAttempt.Int(run.Attempts),
	}
}

// startRunSpan opens the span for one run execution; the run's steps, model
// calls and waits nest under it.
func startRunSpan(ctx context.Context, run store.Run) (context.Context, trace.Span) {
	return tracer().Start(ctx, "workflow.run", trace.WithAttributes(runAttrs(run)...))
}

// startStepSpan opens the span for one step.
func startStepSpan(ctx context.Context, run store.Run, name, stepType string) (context.Context, trace.Span) {
	return tracer().Start(ctx, "workflow.step", trace.WithAttributes(
		append(runAttrs(run), attrStep.String(name), attrStepType.String(stepType))...))
}

// startAgentSpan opens the span for one model-backed agent loop.
func startAgentSpan(ctx context.Context, run store.Run, name, model string) (context.Context, trace.Span) {
	return tracer().Start(ctx, "agent.run", trace.WithAttributes(
		append(runAttrs(run), attrStep.String(name), attrModel.String(model))...))
}

// startConnectorSpan opens the span for one connector lookup or action.
func startConnectorSpan(ctx context.Context, run store.Run, connector, tool, kind string) (context.Context, trace.Span) {
	return tracer().Start(ctx, "connector.call", trace.WithAttributes(
		append(runAttrs(run), attrConn.String(connector), attrTool.String(tool), attrToolKind.String(kind))...))
}

// startApprovalWaitSpan opens the span for waiting on people to answer an
// approval request.
func startApprovalWaitSpan(ctx context.Context, run store.Run, key string) (context.Context, trace.Span) {
	return tracer().Start(ctx, "approval.wait", trace.WithAttributes(
		append(runAttrs(run), attrWaitKey.String(key))...))
}

// endSpan records the outcome, marks a failure as an error, and ends span.
func endSpan(span trace.Span, outcome string, err error) {
	span.SetAttributes(attrOutcome.String(outcome))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// setUsage records the call's token counts under the gen_ai conventions.
func setUsage(span trace.Span, u chat.Usage) {
	span.SetAttributes(
		attrInputTok.Int(u.PromptTokens),
		attrOutTok.Int(u.CompletionTokens))
}
