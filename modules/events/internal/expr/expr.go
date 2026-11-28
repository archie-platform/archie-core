// Package expr compiles and evaluates CEL `when` conditions and workflow input
// mappings for event triggers, and extracts the event fields an expression
// reads for artefact dependency tracking.
package expr

import (
	stdjson "encoding/json"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"

	"github.com/archie-platform/archie-core/modules/events/internal/mapping"
)

// DefaultCostLimit bounds evaluation of every trigger CEL expression.
const DefaultCostLimit = 100_000

var celIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Context is the read-only data available to a trigger's CEL expressions.
type Context struct {
	Event  map[string]any
	Mapped map[string]any
	Alert  map[string]any
	Values map[string]any
}

// Env is a CEL environment for compiling trigger `when` conditions and input
// mappings, optionally declaring typed variables from a trigger's mapping.
type Env struct {
	celEnv      *cel.Env
	mappedNames map[string]struct{}
	costLimit   uint64
}

// NewEnv constructs a trigger CEL environment with `event`, `mapped` and
// `alert` roots plus any non-colliding mapped field names.
func NewEnv(fields ...mapping.Field) *Env {
	opts := []cel.EnvOption{
		cel.Variable("event", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("mapped", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("alert", cel.MapType(cel.StringType, cel.DynType)),
	}
	mappedNames := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		name := strings.TrimSpace(f.Name)
		if name == "" || name == "event" || name == "mapped" || name == "alert" || !celIdent.MatchString(name) {
			continue
		}
		if _, seen := mappedNames[name]; seen {
			continue
		}
		mappedNames[name] = struct{}{}
		opts = append(opts, cel.Variable(name, celType(f.Type)))
	}
	celEnv, err := cel.NewEnv(opts...)
	if err != nil {
		// Static environment construction only fails on programming errors.
		panic(err)
	}
	return &Env{celEnv: celEnv, mappedNames: mappedNames, costLimit: DefaultCostLimit}
}

func celType(t mapping.FieldType) *cel.Type {
	switch t {
	case mapping.TypeString:
		return cel.StringType
	case mapping.TypeNumber:
		return cel.DoubleType
	case mapping.TypeBool:
		return cel.BoolType
	case mapping.TypeObject:
		return cel.MapType(cel.StringType, cel.DynType)
	case mapping.TypeArray:
		return cel.ListType(cel.DynType)
	default:
		return cel.DynType
	}
}

// Program is a compiled, cost-limited trigger CEL expression.
type Program struct {
	prg     cel.Program
	outType *cel.Type
	refs    []string
}

// CompileCondition compiles a trigger `when` expression and verifies its checked
// output type can produce a boolean.
func (e *Env) CompileCondition(src string) (*Program, error) {
	src = strings.TrimSpace(src)
	if src == "" {
		return nil, nil
	}
	prg, err := e.compile(src)
	if err != nil {
		return nil, err
	}
	if prg.outType != nil && !prg.outType.IsExactType(cel.BoolType) && prg.outType.Kind() != types.DynKind {
		return nil, fmt.Errorf("condition must evaluate to a bool, not %s", prg.outType)
	}
	return prg, nil
}

// CompileInput compiles a trigger input mapping expression and checks that its
// static output type fits wantType (a workflow InputSpec.Type).
func (e *Env) CompileInput(src, wantType string) (*Program, error) {
	src = strings.TrimSpace(src)
	if src == "" {
		return nil, fmt.Errorf("input expression cannot be empty")
	}
	prg, err := e.compile(src)
	if err != nil {
		return nil, err
	}
	if !FitsWorkflowType(prg.outType, wantType) {
		return nil, fmt.Errorf("expression returns %s, want %s", prg.outType, wantType)
	}
	return prg, nil
}

func (e *Env) compile(src string) (*Program, error) {
	ast, issues := e.celEnv.Compile(src)
	if issues != nil && issues.Err() != nil {
		return nil, issues.Err()
	}
	prg, err := e.celEnv.Program(ast, cel.CostLimit(e.costLimit))
	if err != nil {
		return nil, err
	}
	return &Program{
		prg:     prg,
		outType: ast.OutputType(),
		refs:    extractFieldRefs(ast, e.mappedNames),
	}, nil
}

// EvalBool evaluates a compiled condition against ctx.
func (e *Env) EvalBool(prg *Program, ctx Context) (bool, error) {
	if prg == nil {
		return true, nil
	}
	v, err := e.eval(prg, ctx)
	if err != nil {
		return false, err
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("condition returned %T, want bool", v)
	}
	return b, nil
}

// Eval evaluates a compiled input expression against ctx and returns a native Go
// value suitable for JSON encoding.
func (e *Env) Eval(prg *Program, ctx Context) (any, error) {
	return e.eval(prg, ctx)
}

func (e *Env) eval(prg *Program, ctx Context) (any, error) {
	data := map[string]any{
		"event":  nonNilMap(ctx.Event),
		"mapped": nonNilMap(ctx.Mapped),
		"alert":  nonNilMap(ctx.Alert),
	}
	for name := range e.mappedNames {
		if v, ok := ctx.Values[name]; ok {
			data[name] = v
		}
	}
	val, _, err := prg.prg.Eval(data)
	if err != nil {
		return nil, err
	}
	return exportCELValue(val), nil
}

// FieldReferences returns the sorted, unique event/mapped field paths read by
// the program.
func (p *Program) FieldReferences() []string {
	if p == nil {
		return nil
	}
	return slices.Clone(p.refs)
}

// CollectFieldReferences merges sorted unique field references across multiple
// compiled programs.
func CollectFieldReferences(programs ...*Program) []string {
	seen := map[string]struct{}{}
	for _, p := range programs {
		if p == nil {
			continue
		}
		for _, r := range p.refs {
			seen[r] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// FitsWorkflowType reports whether celOut can satisfy a workflow input of
// wantType. Dynamic CEL outputs fit any declared type at compile time and are
// checked again after evaluation.
func FitsWorkflowType(celOut *cel.Type, wantType string) bool {
	if wantType == "" || wantType == "any" || celOut == nil || celOut.Kind() == types.DynKind {
		return true
	}
	switch wantType {
	case "string":
		return celOut.IsExactType(cel.StringType)
	case "bool":
		return celOut.IsExactType(cel.BoolType)
	case "number":
		return celOut.IsExactType(cel.IntType) || celOut.IsExactType(cel.UintType) || celOut.IsExactType(cel.DoubleType)
	case "object":
		return celOut.Kind() == types.MapKind
	case "array":
		return celOut.Kind() == types.ListKind
	default:
		return true
	}
}

// ValueFitsWorkflowType checks a runtime evaluated value against a workflow's
// declared InputSpec.Type.
func ValueFitsWorkflowType(val any, wantType string) bool {
	if wantType == "" || wantType == "any" {
		return true
	}
	if val == nil {
		return false
	}
	switch wantType {
	case "string":
		_, ok := val.(string)
		return ok
	case "bool":
		_, ok := val.(bool)
		return ok
	case "number":
		switch val.(type) {
		case int, int64, uint64, float64, stdjson.Number:
			return true
		default:
			return false
		}
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	default:
		return true
	}
}

// NormalizeForCEL converts values produced by mapping.Resolve (such as
// stdjson.Number) into CEL-native Go types.
func NormalizeForCEL(m map[string]any) map[string]any {
	if len(m) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = normalizeValue(v)
	}
	return out
}

func normalizeValue(v any) any {
	switch typed := v.(type) {
	case stdjson.Number:
		if f, err := typed.Float64(); err == nil {
			return f
		}
		return typed.String()
	case map[string]any:
		return NormalizeForCEL(typed)
	case []any:
		out := make([]any, len(typed))
		for i, elem := range typed {
			out[i] = normalizeValue(elem)
		}
		return out
	default:
		return v
	}
}

// DecodeJSONMap decodes a JSON object into a map suitable for CEL context,
// returning an empty map when raw is empty or not a JSON object.
func DecodeJSONMap(raw []byte) map[string]any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// BuildConditionFromFilter renders an exact-match group filter into a canonical
// CEL `when` expression. When sampleFields is supplied, scalar types (numbers,
// booleans) are matched with typed literals instead of quoted strings.
func BuildConditionFromFilter(filter map[string]string, sampleFields jsontext.Value) string {
	if len(filter) == 0 {
		return ""
	}
	sample := DecodeJSONMap(sampleFields)
	keys := slices.Sorted(maps.Keys(filter))
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		val := filter[k]
		if k == "alert.state" {
			parts = append(parts, fmt.Sprintf("alert.state == %s", strconv.Quote(val)))
			continue
		}
		path := celFieldAccess("event.fields", k)
		sampleVal, _ := lookupSample(sample, k)
		lit := celLiteral(val, sampleVal)
		parts = append(parts, path+" == "+lit)
	}
	return strings.Join(parts, " && ")
}

// SuggestInputs builds initial CEL input mappings from a workflow's declared
// inputs and a sample event's fields / group filter.
func SuggestInputs(declared, filter map[string]string, sampleFields jsontext.Value) map[string]string {
	if len(declared) == 0 {
		return nil
	}
	sample := DecodeJSONMap(sampleFields)
	out := make(map[string]string)
	for _, name := range slices.Sorted(maps.Keys(declared)) {
		wantType := declared[name]
		switch name {
		case "event":
			if wantType == "" || wantType == "any" || wantType == "object" {
				out[name] = "event"
			}
			continue
		case "mapped":
			if wantType == "" || wantType == "any" || wantType == "object" {
				out[name] = "mapped"
			}
			continue
		}
		if path, ok := findMatchingFieldPath(name, wantType, filter, sample); ok {
			out[name] = celFieldAccess("event.fields", path)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func findMatchingFieldPath(name, wantType string, filter map[string]string, sample map[string]any) (string, bool) {
	candidates := []string{name, "labels." + name}
	for _, c := range candidates {
		if v, ok := lookupSample(sample, c); ok && ValueFitsWorkflowType(v, wantType) {
			return c, true
		}
	}
	for _, c := range candidates {
		if _, ok := filter[c]; ok && (wantType == "" || wantType == "any" || wantType == "string") {
			return c, true
		}
	}
	return "", false
}

func celFieldAccess(root, dotted string) string {
	var b strings.Builder
	b.WriteString(root)
	for seg := range strings.SplitSeq(dotted, ".") {
		if celIdent.MatchString(seg) {
			b.WriteByte('.')
			b.WriteString(seg)
		} else {
			b.WriteByte('[')
			b.WriteString(strconv.Quote(seg))
			b.WriteByte(']')
		}
	}
	return b.String()
}

func celLiteral(raw string, sample any) string {
	switch sample.(type) {
	case bool:
		if raw == "true" || raw == "false" {
			return raw
		}
	case float64, int64, int:
		if _, err := strconv.ParseFloat(raw, 64); err == nil {
			return raw
		}
	}
	return strconv.Quote(raw)
}

func lookupSample(sample map[string]any, dotted string) (any, bool) {
	var cur any = sample
	for seg := range strings.SplitSeq(dotted, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := obj[seg]
		if !ok {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func extractFieldRefs(ast *cel.Ast, mappedNames map[string]struct{}) []string {
	if ast == nil || ast.NativeRep() == nil {
		return nil
	}
	checked := ast.NativeRep()
	innerSelect := map[int64]bool{}
	markInner := celast.NewExprVisitor(func(e celast.Expr) {
		switch e.Kind() {
		case celast.SelectKind:
			innerSelect[e.AsSelect().Operand().ID()] = true
		case celast.CallKind:
			if c := e.AsCall(); c.FunctionName() == operators.Index && len(c.Args()) == 2 {
				innerSelect[c.Args()[0].ID()] = true
			}
		}
	})
	celast.PreOrderVisit(checked.Expr(), markInner)

	seen := map[string]struct{}{}
	collect := celast.NewExprVisitor(func(e celast.Expr) {
		if innerSelect[e.ID()] {
			return
		}
		root, segs, ok := extractAccessPath(e)
		if !ok {
			return
		}
		if ref, valid := normalizeFieldRef(root, segs, mappedNames); valid {
			seen[ref] = struct{}{}
		}
	})
	celast.PreOrderVisit(checked.Expr(), collect)
	return slices.Sorted(maps.Keys(seen))
}

func extractAccessPath(e celast.Expr) (root string, segs []string, ok bool) {
	switch e.Kind() {
	case celast.IdentKind:
		return e.AsIdent(), nil, true
	case celast.SelectKind:
		r, s, ok := extractAccessPath(e.AsSelect().Operand())
		if !ok {
			return "", nil, false
		}
		return r, append(s, e.AsSelect().FieldName()), true
	case celast.CallKind:
		c := e.AsCall()
		if c.FunctionName() != operators.Index || len(c.Args()) != 2 {
			return "", nil, false
		}
		lit := c.Args()[1]
		if lit.Kind() != celast.LiteralKind || lit.AsLiteral().Type() != types.StringType {
			return "", nil, false
		}
		r, s, ok := extractAccessPath(c.Args()[0])
		if !ok {
			return "", nil, false
		}
		key, _ := lit.AsLiteral().Value().(string)
		return r, append(s, key), true
	default:
		return "", nil, false
	}
}

func normalizeFieldRef(root string, segs []string, mappedNames map[string]struct{}) (string, bool) {
	switch root {
	case "event":
		if len(segs) == 0 {
			return "", false
		}
		if segs[0] == "fields" {
			if len(segs) == 1 {
				return "", false
			}
			return strings.Join(segs[1:], "."), true
		}
		return "event." + strings.Join(segs, "."), true
	case "mapped":
		if len(segs) == 0 {
			return "", false
		}
		return "mapped." + strings.Join(segs, "."), true
	case "alert":
		if len(segs) == 0 {
			return "", false
		}
		return "alert." + strings.Join(segs, "."), true
	default:
		if _, isMapped := mappedNames[root]; isMapped {
			if len(segs) == 0 {
				return "mapped." + root, true
			}
			return "mapped." + root + "." + strings.Join(segs, "."), true
		}
		return "", false
	}
}

func exportCELValue(v ref.Val) any {
	if v == nil {
		return nil
	}
	if scalar, ok := exportScalarCELValue(v); ok {
		return scalar
	}
	if mapper, ok := v.(traits.Mapper); ok {
		return exportMapper(mapper)
	}
	if lister, ok := v.(traits.Lister); ok {
		return exportLister(lister)
	}
	val := v.Value()
	if t, ok := val.(time.Time); ok {
		return t
	}
	return val
}

func exportScalarCELValue(v ref.Val) (any, bool) {
	switch typed := v.(type) {
	case types.Null:
		return nil, true
	case types.Bool:
		return bool(typed), true
	case types.Int:
		return int64(typed), true
	case types.Uint:
		return uint64(typed), true
	case types.Double:
		return float64(typed), true
	case types.String:
		return string(typed), true
	case types.Bytes:
		return []byte(typed), true
	case types.Timestamp:
		return typed.Time, true
	case types.Duration:
		return typed.String(), true
	}
	return nil, false
}

func exportMapper(mapper traits.Mapper) map[string]any {
	sz, _ := mapper.Size().Value().(int64)
	if sz < 0 {
		sz = 0
	}
	out := make(map[string]any, sz)
	it := mapper.Iterator()
	for it.HasNext() == types.True {
		k := it.Next()
		out[fmt.Sprint(k.Value())] = exportCELValue(mapper.Get(k))
	}
	return out
}

func exportLister(lister traits.Lister) []any {
	sz, _ := lister.Size().Value().(int64)
	if sz < 0 {
		sz = 0
	}
	out := make([]any, 0, sz)
	it := lister.Iterator()
	for it.HasNext() == types.True {
		out = append(out, exportCELValue(it.Next()))
	}
	return out
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
