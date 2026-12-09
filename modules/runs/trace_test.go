package runs

import (
	"encoding/json/jsontext"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// TestRunExportsRunAndStepSpans guards the trace a run exports: one run span
// carrying the run id and outcome, and a step span per step, so a collector
// sees the whole run under one trace.
func TestRunExportsRunAndStepSpans(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(t.Context())
	})

	doc, err := ParseDocument(t.Context(), `workflow({ repository: "none" }, async () => { await tools.notify({ title: "done" }); });`)
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}
	deps := Deps{Settings: onePersonPath{}, Notifier: &notices{}}
	e := newEngine(nil, &fakeWork{}, slog.New(slog.DiscardHandler), Options{})
	useWorkflow(e, deps.Compile(doc))
	run := store.Run{ID: uuid.New(), OrgID: "org", Workflow: "traced", Version: 1, Input: jsontext.Value(`null`)}
	e.execute(t.Context(), run, uuid.New())

	var runSpan, stepSpan sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		switch s.Name() {
		case "workflow.run":
			runSpan = s
		case "workflow.step":
			stepSpan = s
		}
	}
	if runSpan == nil {
		t.Fatalf("no workflow.run span in %v", sr.Ended())
	}
	if !hasAttr(runSpan.Attributes(), attrRun, run.ID.String()) {
		t.Errorf("run span lacks %s=%s: %v", attrRun, run.ID, runSpan.Attributes())
	}
	if !hasAttr(runSpan.Attributes(), attrOutcome, store.StateSucceeded) {
		t.Errorf("run span outcome = %v, want %s", runSpan.Attributes(), store.StateSucceeded)
	}
	if runSpan.Parent().IsValid() {
		t.Errorf("run span should be the trace root, parent %v", runSpan.Parent())
	}
	if stepSpan == nil {
		t.Fatalf("no workflow.step span in %v", sr.Ended())
	}
	if !hasAttr(stepSpan.Attributes(), attrStepType, primNotify) {
		t.Errorf("step span lacks %s=%s: %v", attrStepType, primNotify, stepSpan.Attributes())
	}
	if stepSpan.Parent().SpanID() != runSpan.SpanContext().SpanID() {
		t.Errorf("step span parent = %v, want the run span %v", stepSpan.Parent(), runSpan.SpanContext().SpanID())
	}
	if stepSpan.SpanContext().TraceID() != runSpan.SpanContext().TraceID() {
		t.Errorf("step span trace = %v, want the run's %v", stepSpan.SpanContext().TraceID(), runSpan.SpanContext().TraceID())
	}
}

func hasAttr(attrs []attribute.KeyValue, key attribute.Key, want string) bool {
	for _, a := range attrs {
		if a.Key == key && a.Value.AsString() == want {
			return true
		}
	}
	return false
}
