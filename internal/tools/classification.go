package tools

import "strings"

// ToolClassification is a bitmask that describes a tool's behavioural
// characteristics for dispatch gating, guardrail decisions, and per-result
// limit enforcement.
type ToolClassification int

const (
	// ClassIdempotent marks a read-only tool. Idempotent tools can be
	// safely retried and run in parallel with other calls.
	ClassIdempotent ToolClassification = 1 << iota

	// ClassMutating marks a tool that modifies external state (writes files,
	// creates resources, sends messages, etc.). A mutating call with a path
	// argument runs in order with other calls on that path; any other
	// mutating call runs alone.
	ClassMutating

	// RequiresApproval marks a tool that needs operator approval before each call.
	RequiresApproval
)

// IsIdempotent reports whether the classification includes the idempotent
// flag. A zero-value classification reports false.
func (c ToolClassification) IsIdempotent() bool {
	return c&ClassIdempotent != 0
}

// IsMutating reports whether the classification includes the mutating flag.
// A zero-value classification reports false.
func (c ToolClassification) IsMutating() bool {
	return c&ClassMutating != 0
}

// IsApprovalRequired reports whether the classification includes the
// RequiresApproval flag. A zero-value classification reports false.
func (c ToolClassification) IsApprovalRequired() bool {
	return c&RequiresApproval != 0
}

// String returns a human-readable representation of the classification.
func (c ToolClassification) String() string {
	if c == 0 {
		return "default"
	}
	var parts []string
	if c.IsIdempotent() {
		parts = append(parts, "idempotent")
	}
	if c.IsMutating() {
		parts = append(parts, "mutating")
	}
	if c.IsApprovalRequired() {
		parts = append(parts, "requires_approval")
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, "|")
}
