// Package cron parses 5-field cron expressions and macros and computes
// timezone-aware next-run times for schedule artefacts.
package cron

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Timing kinds supported by a schedule.
const (
	KindCron     = "cron"
	KindInterval = "interval"
	KindOnce     = "once"
)

// MinInterval is the shortest allowed fixed interval between scheduled runs.
const MinInterval = time.Minute

// ErrInvalidSpec reports a malformed cron expression, duration, or timezone.
var ErrInvalidSpec = errors.New("invalid schedule specification")

// Spec describes when a schedule fires. Times are stored as UTC instants; cron
// expressions are evaluated in TimeZone (UTC when empty).
type Spec struct {
	Kind         string     `json:"kind"`
	Cron         string     `json:"cron,omitzero"`
	EverySeconds int64      `json:"every_s,omitzero"`
	At           *time.Time `json:"at,omitzero"`
	TimeZone     string     `json:"time_zone,omitzero"`
	Start        time.Time  `json:"start,omitzero"`
}

// ParseLocation resolves name as an IANA timezone, defaulting empty to time.UTC.
func ParseLocation(name string) (*time.Location, error) {
	if strings.TrimSpace(name) == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(strings.TrimSpace(name))
	if err != nil {
		return nil, fmt.Errorf("%w: unknown time zone %q: %w", ErrInvalidSpec, name, err)
	}
	return loc, nil
}

// Validate checks that s names a supported kind with a valid expression,
// interval or timestamp, and a valid timezone.
func (s Spec) Validate() error {
	if _, err := ParseLocation(s.TimeZone); err != nil {
		return err
	}
	switch s.Kind {
	case KindCron:
		if _, err := parseCronSpec(s.Cron); err != nil {
			return err
		}
	case KindInterval:
		if s.EverySeconds < int64(MinInterval/time.Second) {
			return fmt.Errorf("%w: interval must be at least 60 seconds, got %d", ErrInvalidSpec, s.EverySeconds)
		}
	case KindOnce:
		if s.At == nil || s.At.IsZero() {
			return fmt.Errorf("%w: a once schedule needs an at time", ErrInvalidSpec)
		}
	default:
		return fmt.Errorf("%w: unknown schedule kind %q", ErrInvalidSpec, s.Kind)
	}
	return nil
}

// Next returns the first firing instant strictly after after, or false when the
// schedule will never fire again. Interval grids align cleanly without drifting
// on late runs; cron expressions obey TimeZone including DST shifts.
func (s Spec) Next(after time.Time) (time.Time, bool, error) {
	loc, err := ParseLocation(s.TimeZone)
	if err != nil {
		return time.Time{}, false, err
	}
	switch s.Kind {
	case KindInterval:
		if s.EverySeconds < int64(MinInterval/time.Second) {
			return time.Time{}, false, fmt.Errorf("%w: interval must be at least 60 seconds, got %d", ErrInvalidSpec, s.EverySeconds)
		}
		step := time.Duration(s.EverySeconds) * time.Second
		if s.Start.IsZero() {
			slot := after.UTC().Truncate(step).Add(step)
			return slot, true, nil
		}
		if after.Before(s.Start) {
			return s.Start.UTC(), true, nil
		}
		steps := int64(after.Sub(s.Start)/step) + 1
		return s.Start.Add(time.Duration(steps) * step).UTC(), true, nil
	case KindOnce:
		if s.At != nil && s.At.After(after) {
			return s.At.UTC(), true, nil
		}
		return time.Time{}, false, nil
	case KindCron:
		parsed, err := parseCronSpec(s.Cron)
		if err != nil {
			return time.Time{}, false, err
		}
		next, err := nextCronRun(parsed, after.In(loc))
		if err != nil {
			return time.Time{}, false, err
		}
		return next.UTC(), true, nil
	default:
		return time.Time{}, false, fmt.Errorf("%w: unknown schedule kind %q", ErrInvalidSpec, s.Kind)
	}
}

type cronSlots uint64

func (s cronSlots) has(v int) bool { return v >= 0 && v < 64 && s&(1<<v) != 0 }

// cronSpec is a parsed 5-field cron expression. A time matches only when every
// field holds (day-of-month and day-of-week are ANDed).
type cronSpec struct {
	minutes, hours, days, months, weekdays cronSlots
}

func (c *cronSpec) due(t time.Time) bool {
	return c.minutes.has(t.Minute()) && c.hours.has(t.Hour()) && c.days.has(t.Day()) &&
		c.months.has(int(t.Month())) && c.weekdays.has(int(t.Weekday()))
}

var macros = map[string]string{
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
	"@monthly":  "0 0 1 * *",
	"@weekly":   "0 0 * * 0",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@hourly":   "0 * * * *",
}

func parseCronSpec(expr string) (*cronSpec, error) {
	spec, err := parseCron(strings.TrimSpace(expr))
	if err != nil {
		return nil, fmt.Errorf("%w: cron expression %q: %w", ErrInvalidSpec, expr, err)
	}
	return spec, nil
}

func parseCron(expr string) (*cronSpec, error) {
	if macro, ok := macros[expr]; ok {
		expr = macro
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, errors.New("must be a macro or exactly 5 fields")
	}
	bounds := [5][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}}
	var slots [5]cronSlots
	for i, field := range fields {
		parsed, err := parseSegment(field, bounds[i][0], bounds[i][1])
		if err != nil {
			return nil, err
		}
		slots[i] = parsed
	}
	return &cronSpec{minutes: slots[0], hours: slots[1], days: slots[2], months: slots[3], weekdays: slots[4]}, nil
}

func parseSegment(segment string, lo, hi int) (cronSlots, error) {
	var slots cronSlots
	for part := range strings.SplitSeq(segment, ",") {
		base, stepText, stepped := strings.Cut(part, "/")
		step := 1
		if stepped {
			n, err := strconv.Atoi(stepText)
			if err != nil || n < 1 || n > hi {
				return 0, fmt.Errorf("step %q must be between 1 and %d", stepText, hi)
			}
			step = n
		}
		first, last, err := parseRange(base, part, stepped, lo, hi)
		if err != nil {
			return 0, err
		}
		for v := first; v <= last; v += step {
			slots |= 1 << v
		}
	}
	return slots, nil
}

func parseRange(base, part string, stepped bool, lo, hi int) (first, last int, err error) {
	if base == "*" {
		return lo, hi, nil
	}
	from, to, ranged := strings.Cut(base, "-")
	if !ranged && stepped {
		return 0, 0, fmt.Errorf("step in %q needs a wildcard or a range", part)
	}
	if first, err = cronValue(from, lo, hi); err != nil {
		return 0, 0, err
	}
	if !ranged {
		return first, first, nil
	}
	if last, err = cronValue(to, first, hi); err != nil {
		return 0, 0, err
	}
	return first, last, nil
}

func cronValue(text string, lo, hi int) (int, error) {
	v, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("value %q is not a number", text)
	}
	if v < lo || v > hi {
		return 0, fmt.Errorf("value %d must be between %d and %d", v, lo, hi)
	}
	return v, nil
}

// cronHorizon bounds the next-run scan so an unsatisfiable expression such as
// "0 0 30 2 *" returns ErrInvalidSpec rather than looping forever.
const cronHorizon = 5 * 365 * 24 * time.Hour

func nextCronRun(sched *cronSpec, from time.Time) (time.Time, error) {
	loc := from.Location()
	t := from.Truncate(time.Minute).Add(time.Minute)
	for limit := from.Add(cronHorizon); t.Before(limit); {
		if !sched.months.has(int(t.Month())) {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !sched.hours.has(t.Hour()) {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if sched.due(t) && !repeatedWallClock(t) {
			return t, nil
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, fmt.Errorf("%w: cron expression does not match any minute within five years", ErrInvalidSpec)
}

func repeatedWallClock(t time.Time) bool {
	earlier := t.Add(-time.Hour)
	return earlier.Hour() == t.Hour() && earlier.Day() == t.Day()
}
