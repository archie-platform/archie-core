package runs

import (
	"context"
	stdjson "encoding/json"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/samcharles93/ai-sdk/codemode"
	"github.com/samcharles93/ai-sdk/core"

	"github.com/archie-platform/archie-core/modules/connectors"
)

const (
	codemodeToolName        = "codemode"
	codemodeMaxInlineTokens = 4096
	codemodeSchema          = `{"type":"object","properties":{"code":{"type":"string","description":"Async JavaScript body to execute in the sandbox."},"summary":{"type":"string","description":"Short label describing what this script does."}},"required":["code"]}`
	codemodeIntro           = `Run an async JavaScript body that calls tools via await tools.<name>(args). Nested calls stay out of your context: only text(value) or return output reaches you (use console.log for diagnostics). Failed calls reject with Error, so Promise.allSettled keeps successes.`
)

var agentCodemodeConfig = codemode.Config{
	Timeout:        2 * time.Minute,
	MaxCalls:       64,
	MaxConcurrency: 4,
	MemoryBytes:    32 << 20,
	Executions:     4,
}

type codemodeInput struct {
	Code    string `json:"code"`
	Summary string `json:"summary"`
}

type codemodeExecState struct {
	mu      sync.Mutex
	stopErr error
	cancel  context.CancelFunc
}

func (s *codemodeExecState) recordStop(err error) {
	s.mu.Lock()
	if s.stopErr == nil {
		s.stopErr = err
	}
	s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
}

func (s *codemodeExecState) stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopErr
}

func newCodemodeTool(rc *Context, box Toolbox, judge Judge, mem Memory, decls []connectors.Declaration, withMemory bool) *core.Tool {
	preview := buildCodemodeSpecs(rc, box, judge, mem, decls, withMemory, "", &codemodeExecState{})
	return &core.Tool{
		Name:        codemodeToolName,
		Description: codemodeToolDescription(preview),
		Parameters:  []byte(codemodeSchema),
		Execute: func(outerCtx context.Context, input string) (string, error) {
			return runCodemodeTool(outerCtx, rc, box, judge, mem, decls, withMemory, input)
		},
	}
}

func runCodemodeTool(outerCtx context.Context, rc *Context, box Toolbox, judge Judge, mem Memory, decls []connectors.Declaration, withMemory bool, input string) (string, error) {
	var in codemodeInput
	if err := json.Unmarshal([]byte(input), &in); err != nil {
		return "", fmt.Errorf("invalid codemode input: %w", err)
	}
	if strings.TrimSpace(in.Code) == "" {
		return "", errors.New("codemode: code is required")
	}
	outerKey := core.IdempotencyKey(outerCtx)
	if outerKey == "" {
		outerKey = rc.RunID().String()
	}
	execCtx, execCancel := context.WithCancel(outerCtx)
	defer execCancel()

	state := &codemodeExecState{cancel: execCancel}
	specs := buildCodemodeSpecs(rc, box, judge, mem, decls, withMemory, outerKey, state)
	res, err := codemode.New(specs, agentCodemodeConfig).Execute(execCtx, in.Code, codemode.ExecOptions{})
	if serr := state.stop(); serr != nil {
		return "", serr
	}
	if outerCtx.Err() != nil {
		return "", outerCtx.Err()
	}
	if err != nil {
		return "", err
	}
	text, _ := res.Format(codemode.DefaultMaxOutputTokens)
	if !res.OK {
		return "", errors.New(text)
	}
	return text, nil
}

func buildCodemodeSpecs(rc *Context, box Toolbox, judge Judge, mem Memory, decls []connectors.Declaration, withMemory bool, outerKey string, state *codemodeExecState) []codemode.ToolSpec {
	specs := make([]codemode.ToolSpec, 0, len(decls)+1)
	for _, d := range decls {
		specs = append(specs, connectorToolSpec(rc, box, judge, d, outerKey, state))
	}
	if withMemory && mem != nil {
		specs = append(specs, memoryToolSpec(rc, mem))
	}
	return specs
}

func connectorToolSpec(rc *Context, box Toolbox, judge Judge, d connectors.Declaration, outerKey string, state *codemodeExecState) codemode.ToolSpec {
	return codemode.ToolSpec{
		Name:        toolName(d.Connector, d.Name),
		Description: d.Description,
		InputSchema: d.Schema,
		Execute: func(ctx context.Context, args stdjson.RawMessage) (any, error) {
			idx, ok := codemode.CallIndex(ctx)
			if !ok {
				return nil, errors.New("codemode: missing call index")
			}
			nestedKey := outerKey + ":" + strconv.Itoa(idx)
			out, err := callWithKey(ctx, box, judge, rc, d, args, nestedKey)
			if err != nil {
				if errors.Is(err, core.ErrOutcomeUnknown) || errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, errSuspended) {
					state.recordStop(err)
				}
				return nil, err
			}
			return decodeCodemodeOutput(out), nil
		},
	}
}

func memoryToolSpec(rc *Context, mem Memory) codemode.ToolSpec {
	return codemode.ToolSpec{
		Name:        pastIncidentsToolName,
		Description: pastIncidentsDescription,
		InputSchema: stdjson.RawMessage(targetSchema),
		Execute: func(ctx context.Context, args stdjson.RawMessage) (any, error) {
			return lookupPastIncidents(ctx, mem, rc.RunID(), args)
		},
	}
}

func decodeCodemodeOutput(out string) any {
	var parsed any
	if stdjson.Unmarshal([]byte(out), &parsed) == nil {
		return parsed
	}
	return out
}

func codemodeToolDescription(specs []codemode.ToolSpec) string {
	decls, dropped := codemode.RenderDeclarations(specs, codemodeMaxInlineTokens)
	var b strings.Builder
	b.WriteString(codemodeIntro)
	if decls != "" {
		b.WriteString("\n\n")
		b.WriteString(decls)
	}
	if dropped > 0 {
		fmt.Fprintf(&b, "\n\n%d tools omitted above. Call searchTools(query), describeTool(name), or inspect ALL_TOOLS inside the script.", dropped)
	}
	return b.String()
}
