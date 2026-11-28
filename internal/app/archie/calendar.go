package archie

import (
	"context"
	"time"
)

// hold says whether an action that changes something must wait at now, and
// why.
type hold interface {
	Hold(ctx context.Context, now time.Time) (string, bool, error)
}

// blackoutSource reports a blackout from a system of record.
type blackoutSource interface {
	Blackout(ctx context.Context, now time.Time) (string, bool, error)
}

// calendar holds an action when the organisation's own schedule does, or when
// a connected change calendar has a blackout in force.
type calendar struct {
	schedule hold
	external blackoutSource
}

func (c calendar) Hold(ctx context.Context, now time.Time) (string, bool, error) {
	if reason, held, err := c.schedule.Hold(ctx, now); err != nil || held {
		return reason, held, err
	}
	return c.external.Blackout(ctx, now)
}
