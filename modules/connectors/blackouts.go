package connectors

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"time"
)

// LookupChangeBlackouts is the lookup a change system's connector declares to
// report the windows in which nothing may change. It answers
// {"blackouts":[{"from","to","reason"}]} with RFC 3339 instants.
const LookupChangeBlackouts = "change_blackouts"

// Blackout reports whether a change calendar of any running connector has a
// blackout in force at now, and why. Connectors are asked each time and
// nothing is kept. A connector that fails is an error rather than silence, so
// the Timing guard fails closed.
func (m *Module) Blackout(ctx context.Context, now time.Time) (reason string, held bool, err error) {
	for _, c := range m.connectorsFor(ctx) {
		if _, ok := c.Capabilities().Lookup(LookupChangeBlackouts); !ok {
			continue
		}
		out, found, err := c.Lookup(ctx, LookupChangeBlackouts, jsontext.Value(`{}`))
		if err != nil {
			return "", false, fmt.Errorf("read the %s change calendar: %w", c.Name(), err)
		}
		if !found {
			continue
		}
		reason, held, err := blackoutAt(c.Name(), out, now)
		if err != nil || held {
			return reason, held, err
		}
	}
	return "", false, nil
}

// blackoutAt reads one connector's change_blackouts answer. A window starts
// at from and ends before to.
func blackoutAt(connector, answer string, now time.Time) (reason string, held bool, err error) {
	var calendar struct {
		Blackouts []struct {
			From   time.Time `json:"from"`
			To     time.Time `json:"to"`
			Reason string    `json:"reason"`
		} `json:"blackouts"`
	}
	if err := json.Unmarshal([]byte(answer), &calendar); err != nil {
		return "", false, fmt.Errorf("read the %s change calendar: %w", connector, err)
	}
	for _, b := range calendar.Blackouts {
		if now.Before(b.From) || !now.Before(b.To) {
			continue
		}
		if b.Reason == "" {
			return fmt.Sprintf("a blackout is in force in the %s change calendar", connector), true, nil
		}
		return fmt.Sprintf("a blackout is in force in the %s change calendar: %s", connector, b.Reason), true, nil
	}
	return "", false, nil
}
