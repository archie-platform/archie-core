// Package store holds the deliveries module's SQL: the messages each channel
// carries.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/internal/platform/notify"
)

// Message is one notification or approval request on one channel.
type Message struct {
	Seq     int64         `db:"seq"`
	ID      uuid.UUID     `db:"id"`
	OrgID   string        `db:"org_id"`
	Channel string        `db:"channel"`
	Kind    string        `db:"kind"`
	RunID   uuid.NullUUID `db:"run_id"`
	Title   string        `db:"title"`
	Body    string        `db:"body"`
	Key     string        `db:"key"`
	// RecipientID is the Archie identity ID the message is addressed to, or
	// empty for a broadcast message.
	RecipientID string `db:"recipient_id"`
	// Recipient is the linked channel identity (subject) on an external
	// channel, or empty for composer or broadcast deliveries.
	Recipient string `db:"recipient"`
	// RequestID is the approval request a person answers, on a message that
	// carries one.
	RequestID uuid.NullUUID `db:"request_id"`
	ExpiresAt sql.NullTime  `db:"expires_at"`
	CreatedAt time.Time     `db:"created_at"`
	// NextAttemptAt is when the message next becomes claimable. A claim returns
	// it before it pushes it out by the backoff.
	NextAttemptAt time.Time `db:"next_attempt_at"`
	// Sent is set on a message its channel has confirmed. Composer messages
	// count as sent as soon as they are stored.
	Sent     bool `db:"-"`
	Attempts int  `db:"attempts"`
}

// Store is the deliveries module's Postgres store.
type Store struct {
	db    *sqlx.DB
	audit Recorder
}

// New returns a store on db.
func New(db *sqlx.DB) *Store { return &Store{db: db} }

// Insert stores m unless a message with its key exists on its channel, and
// returns the stored message's position either way. A new message is audited
// in the same transaction.
func (s *Store) Insert(ctx context.Context, m Message) (int64, bool, error) {
	if s.audit == nil {
		return 0, false, errors.New("audit recorder is not configured")
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, false, fmt.Errorf("begin insert message: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var seq int64
	err = tx.GetContext(ctx, &seq, `
		INSERT INTO deliveries.messages (id, org_id, channel, kind, run_id, title, body, key, recipient_id, recipient, request_id, expires_at, sent_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, CASE WHEN $13 THEN now() END)
		ON CONFLICT (org_id, channel, recipient, key) DO NOTHING
		RETURNING seq`, m.ID, m.OrgID, m.Channel, m.Kind, m.RunID, m.Title, m.Body, m.Key, m.RecipientID, m.Recipient, m.RequestID, m.ExpiresAt, m.Sent)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.GetContext(ctx, &seq, `
			SELECT seq FROM deliveries.messages WHERE org_id = $1 AND channel = $2 AND recipient = $3 AND key = $4`,
			m.OrgID, m.Channel, m.Recipient, m.Key)
		if err != nil {
			return 0, false, fmt.Errorf("read existing message: %w", err)
		}
		return seq, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("insert message: %w", err)
	}
	after, err := readMessage(ctx, tx, seq)
	if err != nil {
		return 0, false, err
	}
	done, err := s.recordMessage(ctx, tx, "create", nil, after, nil)
	if err != nil {
		return 0, false, err
	}
	// The sender waits on a wake, and a second instance's sender is only woken
	// by the notification this commit sends.
	if err := notify.Notify(ctx, tx, notify.Deliveries); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("commit insert message: %w", err)
	}
	done()
	return seq, true, nil
}

// After returns a channel's messages after seq, oldest first.
// After returns the messages after seq, oldest first, for a person: an
// org-wide message and one addressed to them.
func (s *Store) After(ctx context.Context, orgID, channel, person string, seq int64, limit int) ([]Message, error) {
	var out []Message
	if err := s.db.SelectContext(ctx, &out, `
		SELECT seq, id, org_id, channel, kind, run_id, title, body, key, recipient_id, recipient, request_id, expires_at, created_at
		FROM deliveries.messages WHERE org_id = $1 AND channel = $2 AND seq > $3 AND (recipient_id = '' OR recipient_id = $4)
		ORDER BY seq LIMIT $5`, orgID, channel, seq, person, limit); err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	return out, nil
}

// Latest returns a channel's newest messages, oldest first, for a person: an
// org-wide message and one addressed to them.
func (s *Store) Latest(ctx context.Context, orgID, channel, person string, limit int) ([]Message, error) {
	var out []Message
	if err := s.db.SelectContext(ctx, &out, `
		SELECT * FROM (
			SELECT seq, id, org_id, channel, kind, run_id, title, body, key, recipient_id, recipient, request_id, expires_at, created_at
			FROM deliveries.messages WHERE org_id = $1 AND channel = $2 AND (recipient_id = '' OR recipient_id = $3)
			ORDER BY seq DESC LIMIT $4) latest
		ORDER BY seq`, orgID, channel, person, limit); err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	return out, nil
}

// ReadCursor returns the highest composer message seq person has marked read,
// or 0 when they have never marked any message read.
func (s *Store) ReadCursor(ctx context.Context, orgID, person string) (int64, error) {
	var seq int64
	err := s.db.GetContext(ctx, &seq, `
		SELECT read_seq FROM deliveries.composer_reads WHERE org_id = $1 AND person_id = $2`, orgID, person)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read composer cursor: %w", err)
	}
	return seq, nil
}

// MarkRead advances person's composer read cursor to at least seq and returns
// the resulting cursor. When seq is 0, it marks every current message visible
// to person on channel read.
func (s *Store) MarkRead(ctx context.Context, orgID, channel, person string, seq int64) (int64, error) {
	target := seq
	if target == 0 {
		if err := s.db.GetContext(ctx, &target, `
			SELECT coalesce(max(seq), 0) FROM deliveries.messages
			WHERE org_id = $1 AND channel = $2 AND (recipient_id = '' OR recipient_id = $3)`,
			orgID, channel, person); err != nil {
			return 0, fmt.Errorf("read latest composer seq: %w", err)
		}
	}
	var out int64
	if err := s.db.GetContext(ctx, &out, `
		INSERT INTO deliveries.composer_reads (org_id, person_id, read_seq, updated_at)
		VALUES ($1, $2, $3, now())
		ON CONFLICT (org_id, person_id) DO UPDATE
		SET read_seq = GREATEST(deliveries.composer_reads.read_seq, EXCLUDED.read_seq),
		    updated_at = now()
		RETURNING read_seq`, orgID, person, target); err != nil {
		return 0, fmt.Errorf("update composer cursor: %w", err)
	}
	return out, nil
}

// dueMessages is the predicate that makes a message claimable now. Claim and
// QueueDepth both read it, so the queue's depth counts exactly what a claim
// would take.
const dueMessages = `sent_at IS NULL AND failed_at IS NULL AND next_attempt_at <= now()`

// Claim takes the oldest unconfirmed message whose next attempt is due, across
// every channel, and first pushes that attempt out by the backoff. The push is
// the lease, so a crash mid-delivery retries after it rather than never.
func (s *Store) Claim(ctx context.Context, backoff func(attempts int) time.Duration) (Message, bool, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return Message{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var m Message
	err = tx.GetContext(ctx, &m, `
		SELECT seq, id, org_id, channel, kind, run_id, title, body, key, recipient_id, recipient, request_id, expires_at, created_at, next_attempt_at, attempts
		FROM deliveries.messages
		WHERE `+dueMessages+`
		ORDER BY seq LIMIT 1 FOR UPDATE SKIP LOCKED`)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, fmt.Errorf("claim message: %w", err)
	}
	m.Attempts++
	if _, err := tx.ExecContext(ctx, `
		UPDATE deliveries.messages SET attempts = $2, next_attempt_at = now() + make_interval(secs => $3) WHERE seq = $1`,
		m.Seq, m.Attempts, backoff(m.Attempts).Seconds()); err != nil {
		return Message{}, false, fmt.Errorf("lease message: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Message{}, false, fmt.Errorf("lease message: %w", err)
	}
	return m, true, nil
}

// QueueDepth returns how many messages are claimable now and how long the
// oldest has been claimable.
func (s *Store) QueueDepth(ctx context.Context) (int, time.Duration, error) {
	var d struct {
		Claimable int     `db:"claimable"`
		Oldest    float64 `db:"oldest"`
	}
	err := s.db.GetContext(ctx, &d, `
		SELECT count(*) AS claimable, coalesce(EXTRACT(EPOCH FROM (now() - min(next_attempt_at))), 0)::float8 AS oldest
		FROM deliveries.messages WHERE `+dueMessages)
	if err != nil {
		return 0, 0, fmt.Errorf("read deliveries queue depth: %w", err)
	}
	return d.Claimable, time.Duration(d.Oldest * float64(time.Second)), nil
}

// NextDue is when the next unsent message may be claimed, if any is pending.
// The sender sleeps until then instead of polling, and the predicate matches
// the messages_due index.
func (s *Store) NextDue(ctx context.Context) (sql.NullTime, error) {
	var due sql.NullTime
	if err := s.db.GetContext(ctx, &due, `
		SELECT min(next_attempt_at) FROM deliveries.messages
		WHERE sent_at IS NULL AND failed_at IS NULL`); err != nil {
		return sql.NullTime{}, fmt.Errorf("read the next delivery: %w", err)
	}
	return due, nil
}

// Attempt is one delivery attempt as the dashboard shows it.
type Attempt struct {
	// Key is the message key the attempt's channel row shares with the
	// composer message.
	Key        string    `db:"key"`
	Channel    string    `db:"channel"`
	Recipient  string    `db:"recipient"`
	MessageSeq int64     `db:"message_seq"`
	Attempt    int       `db:"attempt"`
	At         time.Time `db:"at"`
	OK         bool      `db:"ok"`
	Response   string    `db:"response"`
	Error      string    `db:"error"`
	DurationMS int64     `db:"duration_ms"`
}

// Sent records that a channel confirmed a message, with the attempt that
// confirmed it.
func (s *Store) Sent(ctx context.Context, seq int64, attempt int, externalID string, took time.Duration) error {
	return s.attempt(ctx, seq, attempt, "sent", attemptOutcome{ok: true, response: externalID, took: took},
		`UPDATE deliveries.messages SET sent_at = now(), external_id = $2, last_error = NULL WHERE seq = $1`, externalID)
}

// SentBy finds a message its channel confirmed under any of ids, and returns
// the run that sent it. The run is invalid when the message belonged to none.
func (s *Store) SentBy(ctx context.Context, orgID, channel string, ids []string) (uuid.NullUUID, bool, error) {
	var run uuid.NullUUID
	err := s.db.GetContext(ctx, &run, `
		SELECT run_id FROM deliveries.messages
		WHERE org_id = $1 AND channel = $2 AND external_id = ANY($3) LIMIT 1`, orgID, channel, ids)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.NullUUID{}, false, nil
	}
	if err != nil {
		return uuid.NullUUID{}, false, fmt.Errorf("find sent message: %w", err)
	}
	return run, true, nil
}

// RequestByExternalID finds the approval request associated with a confirmed
// change_request delivery matching externalID on channel.
func (s *Store) RequestByExternalID(ctx context.Context, orgID, channel, externalID string) (uuid.UUID, bool, error) {
	var id uuid.NullUUID
	err := s.db.GetContext(ctx, &id, `
		SELECT request_id FROM deliveries.messages
		WHERE org_id = $1 AND channel = $2 AND kind = 'change_request'
		  AND external_id = $3 AND request_id IS NOT NULL
		LIMIT 1`, orgID, channel, externalID)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("find change request message: %w", err)
	}
	return id.UUID, id.Valid, nil
}

// Failed records why an attempt failed, along with the attempt that failed.
// The lease that Claim set still decides when the next attempt is due.
func (s *Store) Failed(ctx context.Context, seq int64, attempt int, reason string, took time.Duration) error {
	return s.attempt(ctx, seq, attempt, "attempt_failed", attemptOutcome{failure: reason, took: took},
		`UPDATE deliveries.messages SET last_error = $2 WHERE seq = $1`, reason)
}

// GaveUp records the final attempt of a delivery and marks the message failed,
// so no worker claims it again.
func (s *Store) GaveUp(ctx context.Context, seq int64, attempt int, reason string, took time.Duration) error {
	return s.attempt(ctx, seq, attempt, "gave_up", attemptOutcome{failure: reason, took: took},
		`UPDATE deliveries.messages SET failed_at = now(), last_error = $2 WHERE seq = $1`, reason)
}

// attemptOutcome is one attempt's result.
type attemptOutcome struct {
	ok       bool
	response string
	failure  string
	took     time.Duration
}

// attempt marks the message row, stores the attempt and writes the audit row
// in one transaction, so a retried message never loses the reason it was
// retried and a change never commits unaudited. action names how the attempt
// ended.
func (s *Store) attempt(ctx context.Context, seq int64, attempt int, action string, outcome attemptOutcome, mark, value string) error {
	if s.audit == nil {
		return errors.New("audit recorder is not configured")
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	before, err := readMessage(ctx, tx, seq)
	if err != nil {
		return err
	}
	if before == nil {
		return fmt.Errorf("record delivery: message %d not found", seq)
	}
	if _, err := tx.ExecContext(ctx, mark, seq, value); err != nil {
		return fmt.Errorf("record delivery: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO deliveries.attempts (message_seq, attempt, ok, response, error, duration_ms)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		seq, attempt, outcome.ok, outcome.response, outcome.failure, outcome.took.Milliseconds()); err != nil {
		return fmt.Errorf("record delivery attempt: %w", err)
	}
	after, err := readMessage(ctx, tx, seq)
	if err != nil {
		return err
	}
	done, err := s.recordMessage(ctx, tx, action, before, after, map[string]any{"attempt": attempt})
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record delivery attempt: %w", err)
	}
	done()
	return nil
}

// AttemptsFor returns the attempts of every connector delivery carrying one of
// keys. Composer rows have none: they are stored already sent.
func (s *Store) AttemptsFor(ctx context.Context, orgID string, keys []string) ([]Attempt, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	var out []Attempt
	if err := s.db.SelectContext(ctx, &out, `
		SELECT m.key, m.channel, m.recipient, a.message_seq, a.attempt, a.at, a.ok, a.response, a.error, a.duration_ms
		FROM deliveries.attempts a
		JOIN deliveries.messages m ON m.seq = a.message_seq
		WHERE m.org_id = $1 AND m.key = ANY($2) AND m.channel <> 'composer'
		ORDER BY m.key, m.channel, m.recipient, a.attempt`, orgID, keys); err != nil {
		return nil, fmt.Errorf("list delivery attempts: %w", err)
	}
	return out, nil
}
