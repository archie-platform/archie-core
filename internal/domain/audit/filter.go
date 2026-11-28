package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Page limits. A zero limit means the default; a caller cannot ask for more
// than MaxLimit in one page.
const (
	DefaultLimit = 100
	MaxLimit     = 500
)

// Filter bounds. They keep one request from carrying an unbounded predicate
// into the read model; repeated-value filters are deduplicated first.
const (
	maxFilterValues      = 10
	maxFilterValueLength = 128
	maxQueryLength       = 200
)

// ErrInvalidFilter reports a filter the read model cannot evaluate.
var ErrInvalidFilter = errors.New("invalid audit filter")

// Filter selects the entries a page returns. Every field is evaluated on the
// server; an empty list means no restriction. From is inclusive and To is
// exclusive, so adjacent windows neither overlap nor skip a row.
type Filter struct {
	Categories  []string
	Actions     []string
	Kinds       []string
	Actor       string
	TargetKinds []string
	TargetIDs   []string
	Severities  []string
	Outcomes    []string
	From        time.Time
	To          time.Time
	Query       string
}

// Normalize validates the closed vocabularies, trims and deduplicates the
// open ones, applies the caps and checks the time range. It sorts every list
// so the filter hash is stable for equal filters.
func (f *Filter) Normalize() error {
	categories, err := normalizeClosed(f.Categories, "category", func(value string) bool {
		return Category(value).Valid()
	})
	if err != nil {
		return err
	}
	severities, err := normalizeClosed(f.Severities, "severity", func(value string) bool {
		return Severity(value).Valid()
	})
	if err != nil {
		return err
	}
	outcomes, err := normalizeClosed(f.Outcomes, "outcome", func(value string) bool {
		return Outcome(value).Valid()
	})
	if err != nil {
		return err
	}
	f.Categories = categories
	f.Severities = severities
	f.Outcomes = outcomes
	if f.Actions, err = normalizeOpen(f.Actions, "action"); err != nil {
		return err
	}
	if f.Kinds, err = normalizeOpen(f.Kinds, "kind"); err != nil {
		return err
	}
	if f.TargetKinds, err = normalizeOpen(f.TargetKinds, "target kind"); err != nil {
		return err
	}
	if f.TargetIDs, err = normalizeOpen(f.TargetIDs, "target id"); err != nil {
		return err
	}
	f.Actor = strings.TrimSpace(f.Actor)
	if len(f.Actor) > maxFilterValueLength {
		return fmt.Errorf("%w: actor is too long", ErrInvalidFilter)
	}
	f.Query = strings.TrimSpace(f.Query)
	if len(f.Query) > maxQueryLength {
		return fmt.Errorf("%w: query is too long", ErrInvalidFilter)
	}
	if !f.From.IsZero() && !f.To.IsZero() && !f.From.Before(f.To) {
		return fmt.Errorf("%w: from must be before to", ErrInvalidFilter)
	}
	return nil
}

// NormalizeLimit resolves a requested page size against the feed's bounds.
func NormalizeLimit(limit int) int {
	if limit <= 0 {
		return DefaultLimit
	}
	if limit > MaxLimit {
		return MaxLimit
	}
	return limit
}

// Hash is the fingerprint of the normalised filter a cursor is bound to. A
// cursor replayed with a different filter would resume at a position that no
// longer means the same page, so the reader refuses it.
func (f *Filter) Hash() string {
	sum := sha256.New()
	writeList(sum, "categories", f.Categories)
	writeList(sum, "actions", f.Actions)
	writeList(sum, "kinds", f.Kinds)
	writeString(sum, "actor", f.Actor)
	writeList(sum, "target_kinds", f.TargetKinds)
	writeList(sum, "target_ids", f.TargetIDs)
	writeList(sum, "severities", f.Severities)
	writeList(sum, "outcomes", f.Outcomes)
	writeString(sum, "from", formatBound(f.From))
	writeString(sum, "to", formatBound(f.To))
	writeString(sum, "query", f.Query)
	return hex.EncodeToString(sum.Sum(nil))[:16]
}

func normalizeClosed(values []string, name string, valid func(string) bool) ([]string, error) {
	normalized, err := normalizeOpen(values, name)
	if err != nil {
		return nil, err
	}
	for _, value := range normalized {
		if !valid(value) {
			return nil, fmt.Errorf("%w: unknown %s %q", ErrInvalidFilter, name, value)
		}
	}
	return normalized, nil
}

// normalizeOpen trims, drops empties, deduplicates and sorts one open list.
func normalizeOpen(values []string, name string) ([]string, error) {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if len(value) > maxFilterValueLength {
			return nil, fmt.Errorf("%w: %s is too long", ErrInvalidFilter, name)
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	if len(out) > maxFilterValues {
		return nil, fmt.Errorf("%w: too many %s values", ErrInvalidFilter, name)
	}
	slices.Sort(out)
	return out, nil
}

func formatBound(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func writeList(sum hash.Hash, key string, values []string) {
	writeString(sum, key, strconv.Itoa(len(values)))
	for _, value := range values {
		writeString(sum, "", value)
	}
}

func writeString(sum hash.Hash, key, value string) {
	_, _ = sum.Write([]byte(key))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(value))
	_, _ = sum.Write([]byte{1})
}
