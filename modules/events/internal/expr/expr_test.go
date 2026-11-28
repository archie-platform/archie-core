package expr

import (
	"encoding/json/jsontext"
	"slices"
	"testing"

	"github.com/archie-platform/archie-core/modules/events/internal/mapping"
)

func TestCompileConditionAndEval(t *testing.T) {
	env := NewEnv(
		mapping.Field{Name: "severity", Type: mapping.TypeString},
		mapping.Field{Name: "count", Type: mapping.TypeNumber},
	)
	if _, err := env.CompileCondition(`"not-a-bool"`); err == nil {
		t.Fatal("expected static non-bool condition to fail compilation")
	}
	prg, err := env.CompileCondition(`event.fields.labels.host == "web-1" && severity in ["high", "critical"] && has(event.fields.alertname)`)
	if err != nil {
		t.Fatalf("CompileCondition: %v", err)
	}
	ctx := Context{
		Event: map[string]any{
			"fields": map[string]any{
				"alertname": "DiskPressure",
				"labels":    map[string]any{"host": "web-1"},
			},
		},
		Values: map[string]any{"severity": "critical"},
	}
	ok, err := env.EvalBool(prg, ctx)
	if err != nil || !ok {
		t.Fatalf("EvalBool = %v, %v, want true", ok, err)
	}
	ctx.Values["severity"] = "low"
	ok, err = env.EvalBool(prg, ctx)
	if err != nil || ok {
		t.Fatalf("EvalBool = %v, %v, want false", ok, err)
	}

	wantRefs := []string{"alertname", "labels.host", "mapped.severity"}
	if got := prg.FieldReferences(); !slices.Equal(got, wantRefs) {
		t.Fatalf("FieldReferences = %v, want %v", got, wantRefs)
	}
}

func TestCompileAndEvalInputs(t *testing.T) {
	env := NewEnv()
	if _, err := env.CompileInput(`"hello"`, "number"); err == nil {
		t.Fatal("expected string expression for number input to fail compilation")
	}
	prg, err := env.CompileInput(`{"host": event.fields["node-name"], "urgent": event.fields.severity == "critical"}`, "object")
	if err != nil {
		t.Fatalf("CompileInput: %v", err)
	}
	val, err := env.Eval(prg, Context{
		Event: map[string]any{
			"fields": map[string]any{
				"node-name": "db-01",
				"severity":  "critical",
			},
		},
	})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	m, ok := val.(map[string]any)
	if !ok || m["host"] != "db-01" || m["urgent"] != true {
		t.Fatalf("unexpected evaluated map: %#v", val)
	}
	wantRefs := []string{"node-name", "severity"}
	if got := prg.FieldReferences(); !slices.Equal(got, wantRefs) {
		t.Fatalf("FieldReferences = %v, want %v", got, wantRefs)
	}
}

func TestBuildConditionAndSuggestInputs(t *testing.T) {
	fields := jsontext.Value(`{"alertname":"DiskFull","code":503,"labels":{"host":"app-1","my-tag":"blue"}}`)
	filter := map[string]string{
		"alertname":     "DiskFull",
		"code":          "503",
		"labels.host":   "app-1",
		"labels.my-tag": "blue",
	}
	cond := BuildConditionFromFilter(filter, fields)
	want := `event.fields.alertname == "DiskFull" && event.fields.code == 503 && event.fields.labels.host == "app-1" && event.fields.labels["my-tag"] == "blue"`
	if cond != want {
		t.Fatalf("BuildConditionFromFilter = %q, want %q", cond, want)
	}
	env := NewEnv()
	prg, err := env.CompileCondition(cond)
	if err != nil {
		t.Fatalf("generated condition failed to compile: %v", err)
	}
	ok, err := env.EvalBool(prg, Context{Event: map[string]any{"fields": DecodeJSONMap(fields)}})
	if err != nil || !ok {
		t.Fatalf("generated condition eval = %v, %v, want true", ok, err)
	}

	suggested := SuggestInputs(map[string]string{
		"event": "object",
		"host":  "string",
		"code":  "number",
	}, filter, fields)
	if suggested["event"] != "event" || suggested["host"] != "event.fields.labels.host" || suggested["code"] != "event.fields.code" {
		t.Fatalf("unexpected suggested inputs: %+v", suggested)
	}
}
