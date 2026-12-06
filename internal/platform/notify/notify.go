// Package notify wakes workers in other processes. Every in-process wake says
// "work arrived" to the process that produced it; a second instance serving the
// same database learns nothing from that and finds the work at its fallback
// sweep. A NOTIFY inside the transaction that writes the work reaches every
// listening process when, and only when, that transaction commits.
package notify

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jmoiron/sqlx"
)

// The channels a producer notifies, one per queue. A queue's channel names the
// work a wake is about, so a process wakes only the loop that has something to
// claim.
const (
	Runs       = "archie_runs"
	Events     = "archie_events"
	Deliveries = "archie_deliveries"
	Chat       = "archie_chat"
	Schedules  = "archie_schedules"
)

// Channels is every channel a listener listens on.
var Channels = []string{Runs, Events, Deliveries, Chat, Schedules}

// Notify tells every listening process that work on channel is committed. It
// runs inside the caller's transaction, so the wake and the row it is about
// share one commit. The payload is empty: the claim query is the source of
// truth, and a wake only says "look now".
func Notify(ctx context.Context, tx sqlx.ExecerContext, channel string) error {
	if tx == nil {
		return errors.New("notify needs the transaction that wrote the work")
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_notify($1, '')`, channel); err != nil {
		return fmt.Errorf("notify %s: %w", channel, err)
	}
	return nil
}

// InTx runs write in a transaction and notifies channel when it commits, so a
// process waiting on the channel learns about the work only once it is durable.
// A write that changed no rows wakes nothing, and neither does one that rolls
// back.
func InTx(ctx context.Context, db *sqlx.DB, channel string, write func(context.Context, *sqlx.Tx) (sql.Result, error)) (sql.Result, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin %s write: %w", channel, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := write(ctx, tx)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return res, nil
	}
	if err := Notify(ctx, tx, channel); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("commit %s write: %w", channel, err)
	}
	return res, nil
}

// Waker is what a listener calls when a channel's work is committed. It must
// not block: the listener is the only reader of its connection, so a slow wake
// would hold up every other channel.
type Waker func()

// Listener holds one dedicated connection, listens on the channels, and calls
// each channel's wake. It owns no queue state: a wake says "look now", and the
// claim query decides what there is.
type Listener struct {
	url    string
	log    *slog.Logger
	wakes  map[string]Waker
	onOpen func()
}

// New returns a listener of the database at url. wakes maps a channel to the
// function called when it is notified, and onOpen runs after every successful
// connection, so a process that missed notifications while disconnected
// sweeps once instead of waiting for the fallback. Call Listen to run it.
func New(url string, log *slog.Logger, wakes map[string]Waker, onOpen func()) *Listener {
	return &Listener{url: url, log: log, wakes: wakes, onOpen: onOpen}
}

// reconnect delays, doubling to the ceiling, so a database that is restarting
// is not hammered and a dropped notification is recovered promptly.
const (
	reconnectMin = 250 * time.Millisecond
	reconnectMax = 30 * time.Second
)

// Listen holds a connection and dispatches notifications until ctx ends. It
// reconnects after a dropped connection, waking every channel once it is back.
func (l *Listener) Listen(ctx context.Context) {
	delay := reconnectMin
	for ctx.Err() == nil {
		connected, err := l.listen(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if connected {
				// The connection worked, so the next attempt starts from the
				// short delay again.
				delay = reconnectMin
			}
			l.log.WarnContext(ctx, "listener disconnected; reconnecting", "error", err, "in", delay)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if delay < reconnectMax {
			delay = min(delay*2, reconnectMax)
		}
	}
}

// listen opens one connection, listens on every channel and dispatches until the
// connection fails. It reports whether the connection was established, so a
// working connection that later drops resets the backoff.
func (l *Listener) listen(ctx context.Context) (connected bool, err error) {
	cfg, err := pgx.ParseConfig(l.url)
	if err != nil {
		return false, fmt.Errorf("read the database url: %w", err)
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return false, fmt.Errorf("connect: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	for _, channel := range Channels {
		if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
			return false, fmt.Errorf("listen on %s: %w", channel, err)
		}
	}
	if l.onOpen != nil {
		// Work committed while this process was not listening waits for a sweep
		// unless it looks now.
		l.onOpen()
	}
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return true, fmt.Errorf("wait for notification: %w", err)
		}
		if wake, ok := l.wakes[n.Channel]; ok {
			wake()
		}
	}
}
