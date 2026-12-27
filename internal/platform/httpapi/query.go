package httpapi

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// sys_query is the filter a list operation takes: conditions joined by ^, all
// of which a row must meet. A condition names a field the operation offers and
// compares the row's value for it as text: field=value keeps the rows that
// equal it, field!=value the rows that differ, and fieldLIKEtext the rows whose
// value contains text. Every comparison ignores case.

// Fields names what a list's filter may compare: each field a condition can
// name, reading one row's value as text.
type Fields[T any] map[string]func(T) string

// Op is how a condition compares a row's value.
type Op int

const (
	// OpEqual keeps rows whose value equals the condition value.
	OpEqual Op = iota
	// OpNotEqual keeps rows whose value differs from the condition value.
	OpNotEqual
	// OpLike keeps rows whose value contains the condition value.
	OpLike
)

// Condition is one parsed sys_query predicate.
type Condition struct {
	Field string
	Op    Op
	Value string
}

// Matches reports whether have satisfies c, ignoring case.
func (c Condition) Matches(have string) bool {
	got := strings.ToLower(have)
	want := strings.ToLower(c.Value)
	switch c.Op {
	case OpEqual:
		return got == want
	case OpNotEqual:
		return got != want
	case OpLike:
		return strings.Contains(got, want)
	default:
		return false
	}
}

// ParseQuery parses raw into structured sys_query conditions restricted to the
// allowlisted field names in allowed. An empty raw returns nil, nil. A
// malformed condition or unallowlisted field returns an error naming what the
// list accepts.
func ParseQuery(raw string, allowed []string) ([]Condition, error) {
	terms := strings.Split(strings.TrimSpace(raw), "^")
	if len(terms) == 1 && terms[0] == "" {
		return nil, nil
	}
	names := slices.Clone(allowed)
	sort.Strings(names)
	allowedSet := make(map[string]struct{}, len(names))
	for _, n := range names {
		allowedSet[n] = struct{}{}
	}
	conds := make([]Condition, 0, len(terms))
	for _, term := range terms {
		c, err := parseCondition(strings.TrimSpace(term), allowedSet, names)
		if err != nil {
			return nil, err
		}
		conds = append(conds, c)
	}
	return conds, nil
}

// SQLColumns maps each allowlisted sys_query field to a fixed SQL expression
// defined by the store. Field names are never interpolated into SQL.
type SQLColumns map[string]string

// SQLWhere translates parsed sys_query conditions into safe parameterised
// PostgreSQL predicates starting at placeholder $nextArg. Every value is bound
// as a query argument, LIKE wildcards are escaped with '\', and comparisons
// ignore case to match Filter.
func SQLWhere(conds []Condition, cols SQLColumns, nextArg int) (clauses []string, args []any, err error) {
	if len(conds) == 0 {
		return nil, nil, nil
	}
	clauses = make([]string, 0, len(conds))
	args = make([]any, 0, len(conds))
	for _, c := range conds {
		expr, ok := cols[c.Field]
		if !ok {
			return nil, nil, fmt.Errorf("sys_query: %q is not a SQL-filterable field", c.Field)
		}
		placeholder := "$" + strconv.Itoa(nextArg)
		nextArg++
		switch c.Op {
		case OpEqual:
			clauses = append(clauses, "lower("+expr+") = lower("+placeholder+")")
			args = append(args, c.Value)
		case OpNotEqual:
			clauses = append(clauses, "lower("+expr+") <> lower("+placeholder+")")
			args = append(args, c.Value)
		case OpLike:
			clauses = append(clauses, `lower(`+expr+`) LIKE lower(`+placeholder+`) ESCAPE '\'`)
			args = append(args, "%"+escapeLike(c.Value)+"%")
		default:
			return nil, nil, fmt.Errorf("sys_query: unsupported operator %d", c.Op)
		}
	}
	return clauses, args, nil
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeLike(s string) string { return likeEscaper.Replace(s) }

// Match keeps the rows whose values meet every parsed condition.
func Match[T any](conds []Condition, fields Fields[T], rows []T) []T {
	if len(conds) == 0 {
		return rows
	}
	out := make([]T, 0, len(rows))
	for _, row := range rows {
		if meets(conds, fields, row) {
			out = append(out, row)
		}
	}
	return out
}

// Filter keeps the rows whose values meet every condition in raw, a list's
// sys_query. An empty raw keeps every row. A malformed condition, or a field
// the list does not offer, is an error for the caller: it names what the list
// accepts, so a list answers a bad filter with a 400 rather than an empty page.
func Filter[T any](raw string, fields Fields[T], rows []T) ([]T, error) {
	conds, err := ParseQuery(raw, FieldNames(fields))
	if err != nil {
		return nil, err
	}
	return Match(conds, fields, rows), nil
}

func parseCondition(term string, allowed map[string]struct{}, sortedNames []string) (Condition, error) {
	field, value, o, ok := splitOperator(term)
	if !ok {
		if term == "" {
			return Condition{}, fmt.Errorf("sys_query: an empty condition; join conditions with ^")
		}
		return Condition{}, fmt.Errorf("sys_query: %q has no operator; write field=value, field!=value or fieldLIKEtext", term)
	}
	if _, offered := allowed[field]; !offered {
		return Condition{}, fmt.Errorf("sys_query: %q is not a field here; filter on %s", field, strings.Join(sortedNames, ", "))
	}
	return Condition{Field: field, Op: o, Value: value}, nil
}

// splitOperator splits a condition at the first operator it contains, so a
// value may itself contain the characters of another one.
func splitOperator(term string) (field, value string, o Op, ok bool) {
	at, width := -1, 0
	o = OpEqual
	consider := func(index, size int, which Op) {
		if index <= 0 || (at >= 0 && index >= at) {
			return
		}
		at, width, o = index, size, which
	}
	consider(strings.Index(term, "!="), 2, OpNotEqual)
	consider(strings.Index(term, "="), 1, OpEqual)
	consider(indexFold(term, "LIKE"), 4, OpLike)
	if at < 0 {
		return "", "", OpEqual, false
	}
	return strings.TrimSpace(term[:at]), strings.TrimSpace(term[at+width:]), o, true
}

func meets[T any](conds []Condition, fields Fields[T], row T) bool {
	for _, c := range conds {
		if !c.Matches(fields[c.Field](row)) {
			return false
		}
	}
	return true
}

// indexFold finds where ASCII needle appears in s, ignoring case. It compares
// windows of the original string so an offset stays a byte offset into s, which
// upper-casing would not guarantee for a field name outside ASCII.
func indexFold(s, needle string) int {
	for i := 0; i+len(needle) <= len(s); i++ {
		if strings.EqualFold(s[i:i+len(needle)], needle) {
			return i
		}
	}
	return -1
}

// FieldNames lists a list's filterable fields in a stable order, for the error
// a bad filter gets and for the list's own reply.
func FieldNames[T any](fields Fields[T]) []string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
