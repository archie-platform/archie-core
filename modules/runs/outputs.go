package runs

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"strings"

	"github.com/samcharles93/ai-sdk/core"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// outputToolPrefix starts the name of the tool that writes a declared output.
// The double underscore keeps it apart from connector tools, which join the
// connector and action names with one.
const outputToolPrefix = "output__"

func outputToolName(name string) string { return outputToolPrefix + name }

// jsonSchemaType maps the input type vocabulary onto JSON Schema types. "any"
// has no constraint.
func jsonSchemaType(vocab string) string {
	switch vocab {
	case "string", "number", "object", "array":
		return vocab
	case "bool":
		return "boolean"
	}
	return ""
}

// outputTools returns one tool for each declared output the run has not
// written. An agent step writes an output by calling the tool named after it
// with {"value": ...}. A null value withdraws the call: the output stays
// unwritten.
func (p *progress) outputTools() core.ToolSet {
	set := core.ToolSet{}
	for _, name := range sortedKeys(p.iface.Outputs) {
		if _, written := p.outputs[name]; written {
			continue
		}
		spec := p.iface.Outputs[name]
		value := map[string]any{"description": fmt.Sprintf("The value of the %q output.", name)}
		if typ := jsonSchemaType(spec.Type); typ != "" {
			value["type"] = []string{typ, "null"}
		}
		schema, err := json.Marshal(map[string]any{
			"type":       "object",
			"properties": map[string]any{"value": value},
			"required":   []string{"value"},
		}, json.Deterministic(true))
		if err != nil {
			// A fixed-shape map of strings cannot fail to encode.
			panic(fmt.Sprintf("output %s tool schema: %v", name, err))
		}
		set[outputToolName(name)] = &core.Tool{
			Name:        outputToolName(name),
			Description: fmt.Sprintf("Write the workflow output %q. Call it once, with the value as the value argument.", name),
			Parameters:  schema,
			Execute: func(_ context.Context, input string) (string, error) {
				if _, _, err := decodeOutput(jsontext.Value(input), name, spec); err != nil {
					return "", err
				}
				return "recorded", nil
			},
		}
	}
	return set
}

// outputToolNames lists the names of the tools outputTools returns.
func (p *progress) outputToolNames() []string {
	var out []string
	for _, name := range sortedKeys(p.iface.Outputs) {
		if _, written := p.outputs[name]; !written {
			out = append(out, outputToolName(name))
		}
	}
	return out
}

// checkOutputTools refuses an agent whose connector tools would share a name
// with an output tool, which the agent could not tell apart.
func (p *progress) checkOutputTools(decls []connectors.Declaration) error {
	for _, d := range decls {
		if name := toolName(d.Connector, d.Name); strings.HasPrefix(name, outputToolPrefix) {
			return fmt.Errorf("tool %q is named like a workflow output tool", name)
		}
	}
	return nil
}

// decodeOutput reads the value of one call to an output tool and checks its
// type. A call with no value, or a null one, writes nothing.
func decodeOutput(raw jsontext.Value, name string, spec OutputSpec) (value any, written bool, err error) {
	var args struct {
		Value jsontext.Value `json:"value"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, false, fmt.Errorf("output %q: %w", name, err)
	}
	if len(args.Value) == 0 || string(args.Value) == "null" {
		return nil, false, nil
	}
	if err := json.Unmarshal(args.Value, &value); err != nil {
		return nil, false, fmt.Errorf("output %q: %w", name, err)
	}
	if got := valueType(value); !typeAccepts(spec.Type, got) {
		return nil, false, fmt.Errorf("output %q is %s, want %s", name, got, spec.Type)
	}
	return value, true, nil
}

// writeCaptured records the outputs an agent step wrote through its output
// tools. It runs once the step has succeeded, so a failed step writes none.
func (p *progress) writeCaptured(captured map[string]jsontext.Value) error {
	for _, name := range sortedKeys(p.iface.Outputs) {
		raw, ok := captured[outputToolName(name)]
		if !ok {
			continue
		}
		value, written, err := decodeOutput(raw, name, p.iface.Outputs[name])
		if err != nil {
			return err
		}
		if written {
			if err := p.write(name, value); err != nil {
				return err
			}
		}
	}
	return nil
}

// write records one output. Each output is written once per execution.
func (p *progress) write(name string, value any) error {
	if _, written := p.outputs[name]; written {
		return fmt.Errorf("output %q has already been written; each output is written once", name)
	}
	p.outputs[name] = value
	return nil
}

// encodeOutputs returns the outputs the run wrote as the document the run
// records, or nil when the workflow declares none.
func (p *progress) encodeOutputs() (jsontext.Value, error) {
	if len(p.iface.Outputs) == 0 {
		return nil, nil
	}
	out, err := json.Marshal(p.outputs, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encode outputs: %w", err)
	}
	return out, nil
}

// finishOutputs attaches the outputs the run wrote to a successful ending. A
// required output the run never wrote, or one of the wrong type, parks the run
// instead, so no caller sees a success that breaks the workflow's own
// declaration. A run that stopped on an action of unknown outcome has told its
// owner already and is not checked.
func (p *progress) finishOutputs(rc *Context) error {
	if rc.ending.State != store.StateSucceeded {
		return nil
	}
	if err := p.iface.checkOutputs(p.outputs); err != nil && !p.stopped {
		rc.End(store.StateParked, err.Error())
		return nil
	}
	raw, err := p.encodeOutputs()
	if err != nil {
		return err
	}
	rc.ending.Outputs = raw
	return nil
}
