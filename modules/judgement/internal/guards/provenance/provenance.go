package provenance

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

// Events says where a run came from. The events module implements it, so the
// guard never reads another module's tables.
type Events interface {
	// Provenance reports whether a verified source started the run, and the
	// free text that source's event carried. A run no event started is not
	// verified.
	Provenance(ctx context.Context, runID uuid.UUID) (verified bool, untrusted []string, err error)
}

// Name is the guard's name in verdicts.
const Name = "provenance"

// Guard holds a changing action when nobody verified who asked, or when
// text a stranger wrote has found its way into the action's input.
type Guard struct {
	Events Events
}

func (Guard) Name() string { return Name }

func (Guard) Description() string {
	return "Holds changing actions from unverified sources or with untrusted input text."
}

// Advisory is false.
func (Guard) Advisory() bool { return false }

// minOverlap is the shortest input text worth comparing with untrusted text.
const minOverlap = 8

// Judge returns the provenance ceiling. Reading changes nothing a stranger
// could steer, so it passes.
func (p Guard) Judge(ctx context.Context, a guard.Action) (guard.Verdict, error) {
	if a.Effect.ReadOnly {
		return guard.Verdict{Ceiling: guard.ActQuietly}, nil
	}
	verified, untrusted, err := p.Events.Provenance(ctx, guard.RunOf(ctx).RunID)
	if err != nil {
		return guard.Verdict{}, fmt.Errorf("read run provenance: %w", err)
	}
	var findings []guard.Finding
	if !verified {
		findings = append(findings, guard.Finding{Text: "no verified source started this run"})
	}
	if text, ok := carriesUntrusted(a.Input, untrusted); ok {
		findings = append(findings, guard.Finding{Text: "the action's input carries untrusted text from the event", Evidence: text})
	}
	if len(findings) > 0 {
		return guard.Verdict{Ceiling: guard.ProposeAndWait, Findings: findings}, nil
	}
	return guard.Verdict{Ceiling: guard.ActQuietly}, nil
}

// carriesUntrusted reports whether a phrase in input (text with a space in it,
// so not an identifier or a path) overlaps text the event carried, and returns
// that phrase.
func carriesUntrusted(input jsontext.Value, untrusted []string) (string, bool) {
	if len(untrusted) == 0 || len(input) == 0 {
		return "", false
	}
	var v any
	if err := json.Unmarshal(input, &v); err != nil {
		return string(input), true
	}
	var found string
	walkStrings(v, func(s string) {
		if found != "" || len(s) < minOverlap || !strings.ContainsAny(s, " \t\n") {
			return
		}
		for _, u := range untrusted {
			if strings.Contains(s, u) || strings.Contains(u, s) {
				found = s
				return
			}
		}
	})
	return found, found != ""
}

func walkStrings(v any, fn func(string)) {
	switch x := v.(type) {
	case string:
		fn(x)
	case []any:
		for _, e := range x {
			walkStrings(e, fn)
		}
	case map[string]any:
		for _, e := range x {
			walkStrings(e, fn)
		}
	}
}
