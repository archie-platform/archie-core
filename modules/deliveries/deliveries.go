// Package deliveries carries what Archie tells people on each channel. It
// holds no approval state: approvals own the request and its answer, and use
// deliveries to carry them. The composer, the chat box in the dashboard, is
// the first channel: its messages are rows a client reads from a cursor, with
// a live stream that only says when to read. Every accepted connector that
// delivers messages is another channel: each gets its own row, retried until
// the connector confirms it, rejects it permanently, or the retry limit is
// reached.
package deliveries

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/internal/platform/hub"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/deliveries/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

const (
	channelComposer = "composer"
	topicComposer   = "composer"
	pageSize        = 100
	heartbeat       = 25 * time.Second
	maxBackoff      = 10 * time.Minute
	// maxAttempts ends a delivery that keeps failing: with the backoff capped
	// at maxBackoff it is about a day of trying.
	maxAttempts = 150
)

// The kinds of message a channel carries.
const (
	// KindNotification tells people what happened or was done.
	KindNotification = "notification"
	// KindApprovalRequest is an action waiting for someone's answer.
	KindApprovalRequest = "approval_request"
	// KindApprovalAnswer records what they answered.
	KindApprovalAnswer = "approval_answer"
	// KindChangeRequest opens an external change request for an approval.
	KindChangeRequest = "change_request"
	// KindChangeRequestWithdraw withdraws an open external change request.
	KindChangeRequestWithdraw = "change_request_withdraw"
)

// Notification is something a run tells people: what happened, what was done,
// what is needed.
type Notification struct {
	RunID uuid.UUID
	// Key makes the notification idempotent; a workflow passes its step key so
	// a replayed step doesn't notify twice.
	Key   string
	Title string
	Body  string
}

// ApprovalRequest is one judged action waiting for a person's answer. It is
// carried like a notification, and adds the approval request an answer refers
// to and when the request expires.
type ApprovalRequest struct {
	RunID     uuid.UUID
	RequestID uuid.UUID
	// Key makes the request idempotent, as a notification's does.
	Key       string
	Title     string
	Body      string
	ExpiresAt time.Time
}

// ChangeRequest is an approval routed through an external ITSM system.
type ChangeRequest struct {
	RunID            uuid.UUID
	RequestID        uuid.UUID
	Key              string
	ShortDescription string
	Description      string
}

// Message is a composer message as the API shows it. Attempts are the delivery
// attempts recorded on the connector rows that carry the same message, one per
// channel.
type Message struct {
	Seq       int64      `json:"seq"`
	ID        uuid.UUID  `json:"id"`
	Kind      string     `json:"kind"`
	RunID     *uuid.UUID `json:"run_id,omitzero"`
	RequestID *uuid.UUID `json:"request_id,omitzero"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	ExpiresAt *time.Time `json:"expires_at,omitzero"`
	CreatedAt time.Time  `json:"created_at"`
	Attempts  []Attempt  `json:"attempts,omitzero"`
}

// Attempt is one delivery attempt on one channel.
type Attempt struct {
	Channel    string    `json:"channel"`
	Attempt    int       `json:"attempt"`
	At         time.Time `json:"at"`
	OK         bool      `json:"ok"`
	Response   string    `json:"response,omitzero"`
	Error      string    `json:"error,omitzero"`
	DurationMS int64     `json:"duration_ms"`
}

// Channels are the running connectors a message can go out on.
type Channels interface {
	Delivering(ctx context.Context, delivery string) []*connectors.Connector
	Get(ctx context.Context, name string) (*connectors.Connector, bool)
}

// Module delivers one organisation's notifications, approval requests and
// answers.
type Module struct {
	orgID    string
	store    *store.Store
	outcomes outcomes
	access   governance.Authorizer
	hub      *hub.Hub
	channels Channels
	log      *slog.Logger
	poll     time.Duration
}

// outcomes records how each attempt to deliver a message ended.
type outcomes interface {
	Sent(ctx context.Context, seq int64, attempt int, externalID string, took time.Duration) error
	Failed(ctx context.Context, seq int64, attempt int, reason string, took time.Duration) error
	GaveUp(ctx context.Context, seq int64, attempt int, reason string, took time.Duration) error
}

// Auditor writes an audit row inside the transaction that makes a change, and
// returns a function to run after that transaction commits.
type Auditor interface {
	RecordTx(ctx context.Context, tx sqlx.ExecerContext, e audit.Event) (func(), error)
}

// UseAudit sets the auditor that every message change writes through. Until it
// is set nothing is stored.
func (m *Module) UseAudit(a Auditor) { m.store.UseAudit(a) }

// UseAccess gives the module the policy chain that decides, each time a
// worker claims a message, whether it may go out. Until it is set nothing is
// delivered.
func (m *Module) UseAccess(a governance.Authorizer) { m.access = a }

// NewModule returns the deliveries module for orgID, announcing new messages
// on h and sending them on every connector in channels that delivers them.
func NewModule(db *sqlx.DB, log *slog.Logger, orgID string, h *hub.Hub, channels Channels) *Module {
	st := store.New(db)
	return &Module{orgID: orgID, store: st, outcomes: st, hub: h, channels: channels, log: log, poll: time.Second}
}

// Notify delivers n on every channel. Delivering the same key again changes
// nothing.
func (m *Module) Notify(ctx context.Context, n Notification) error {
	if n.Key == "" {
		return errors.New("a notification needs a key")
	}
	return m.send(ctx, store.Message{
		ID: uuid.New(), Kind: KindNotification, RunID: uuid.NullUUID{UUID: n.RunID, Valid: n.RunID != uuid.Nil},
		Title: n.Title, Body: n.Body, Key: n.Key,
	})
}

// Send delivers text to one chat on the named channel, and returns when the
// channel has accepted it. The key makes the delivery idempotent on the
// channel, so a step that is replayed after a crash does not send twice.
func (m *Module) Send(ctx context.Context, channel, chatID, text, key string) error {
	c, ok := m.channels.Get(ctx, channel)
	if !ok {
		return fmt.Errorf("connector %q isn't running", channel)
	}
	raw, err := json.Marshal(map[string]string{"chat_id": chatID, "text": text})
	if err != nil {
		return err
	}
	if _, err := c.Deliver(ctx, connectors.DeliveryChatMessage, raw, key); err != nil {
		return fmt.Errorf("send to %s chat %s: %w", channel, chatID, err)
	}
	return nil
}

// Ask delivers an approval request on every channel. Asking again for the same
// key changes nothing.
func (m *Module) Ask(ctx context.Context, a ApprovalRequest) error {
	if a.Key == "" {
		return errors.New("an approval request needs a key")
	}
	return m.send(ctx, store.Message{
		ID: uuid.New(), Kind: KindApprovalRequest, RunID: uuid.NullUUID{UUID: a.RunID, Valid: a.RunID != uuid.Nil},
		RequestID: uuid.NullUUID{UUID: a.RequestID, Valid: a.RequestID != uuid.Nil},
		Title:     a.Title, Body: a.Body, Key: a.Key, ExpiresAt: sql.NullTime{Time: a.ExpiresAt, Valid: !a.ExpiresAt.IsZero()},
	})
}

// Told records what someone answered, so the composer shows the answer beside
// the request it settles.
func (m *Module) Told(ctx context.Context, a ApprovalRequest, answer string) error {
	return m.send(ctx, store.Message{
		ID: uuid.New(), Kind: KindApprovalAnswer, RunID: uuid.NullUUID{UUID: a.RunID, Valid: a.RunID != uuid.Nil},
		RequestID: uuid.NullUUID{UUID: a.RequestID, Valid: a.RequestID != uuid.Nil},
		Title:     a.Title, Body: answer, Key: a.Key + ":answer",
	})
}

// OpenChangeRequest queues a change_request delivery on every running connector
// that declares it, failing closed when no such connector is running.
func (m *Module) OpenChangeRequest(ctx context.Context, cr ChangeRequest) error {
	if cr.Key == "" {
		return errors.New("a change request needs a key")
	}
	targets := m.channels.Delivering(ctx, connectors.DeliveryChangeRequest)
	if len(targets) == 0 {
		return errors.New("no running connector supports change_request delivery")
	}
	if _, _, err := m.store.Insert(ctx, store.Message{
		ID: uuid.New(), OrgID: m.orgID, Channel: channelComposer, Kind: KindNotification,
		RunID: uuid.NullUUID{UUID: cr.RunID, Valid: cr.RunID != uuid.Nil},
		Title: cr.ShortDescription, Body: cr.Description, Key: cr.Key + ":change_request:opened", Sent: true,
	}); err != nil {
		return err
	}
	for _, c := range targets {
		if _, _, err := m.store.Insert(ctx, store.Message{
			ID: uuid.New(), OrgID: m.orgID, Channel: c.Name(), Kind: KindChangeRequest,
			RunID:     uuid.NullUUID{UUID: cr.RunID, Valid: cr.RunID != uuid.Nil},
			RequestID: uuid.NullUUID{UUID: cr.RequestID, Valid: cr.RequestID != uuid.Nil},
			Title:     cr.ShortDescription, Body: cr.Description, Key: cr.Key + ":change_request", Sent: false,
		}); err != nil {
			return err
		}
	}
	return nil
}

// WithdrawChangeRequest queues a change_request_withdraw delivery on every
// running connector that declares it.
func (m *Module) WithdrawChangeRequest(ctx context.Context, runID, requestID uuid.UUID, key, reason string) error {
	if key == "" {
		return errors.New("a change request withdrawal needs a key")
	}
	for _, c := range m.channels.Delivering(ctx, connectors.DeliveryChangeRequestWithdraw) {
		if _, _, err := m.store.Insert(ctx, store.Message{
			ID: uuid.New(), OrgID: m.orgID, Channel: c.Name(), Kind: KindChangeRequestWithdraw,
			RunID:     uuid.NullUUID{UUID: runID, Valid: runID != uuid.Nil},
			RequestID: uuid.NullUUID{UUID: requestID, Valid: requestID != uuid.Nil},
			Title:     reason, Body: key + ":change_request", Key: key + ":change_request_withdraw", Sent: false,
		}); err != nil {
			return err
		}
	}
	return nil
}

// RequestByExternalID resolves an external change number confirmed on channel
// back to its Archie approval request ID.
func (m *Module) RequestByExternalID(ctx context.Context, channel, externalID string) (uuid.UUID, bool, error) {
	if externalID == "" {
		return uuid.Nil, false, nil
	}
	return m.store.RequestByExternalID(ctx, m.orgID, channel, externalID)
}

// send writes msg to the composer, which wakes its readers, and queues it for
// every connector that delivers messages. Work sends the queued rows.
func (m *Module) send(ctx context.Context, msg store.Message) error {
	msg.OrgID, msg.Channel, msg.Sent = m.orgID, channelComposer, true
	seq, created, err := m.store.Insert(ctx, msg)
	if err != nil {
		return err
	}
	if created {
		m.hub.Publish(hub.Note{Topic: topicComposer, Seq: seq})
	}
	for _, c := range m.channels.Delivering(ctx, connectors.DeliveryMessage) {
		// Each channel keeps its own row, so each carries its own id.
		row := msg
		row.ID, row.Channel, row.Sent = uuid.New(), c.Name(), false
		if _, _, err := m.store.Insert(ctx, row); err != nil {
			return err
		}
	}
	return nil
}

// SentBy reports whether the channel confirmed a message under any of ids, and
// returns the run that sent it. An id is the identifier a source's event
// carries when it echoes back what Archie sent. The run is empty when no
// message matched.
func (m *Module) SentBy(ctx context.Context, channel string, ids ...string) (uuid.UUID, bool, error) {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" })
	if len(ids) == 0 {
		return uuid.Nil, false, nil
	}
	run, found, err := m.store.SentBy(ctx, m.orgID, channel, ids)
	return run.UUID, found, err
}

// Work sends queued messages to their connectors until ctx ends. A failed send
// is tried again after a backoff that grows to maxBackoff. A connector's
// permanent refusal, or the maxAttempts-th failure, marks the message failed
// with its reason.
func (m *Module) Work(ctx context.Context) {
	for ctx.Err() == nil {
		msg, found, err := m.store.Claim(ctx, backoff)
		if err != nil {
			m.log.ErrorContext(ctx, "claim delivery", "error", err)
		}
		if found {
			m.deliver(ctx, msg)
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(m.poll):
		}
	}
}

// deliver sends a claimed message when the workload principal may still deliver
// on its channel. Each attempt is decided afresh, so a retry after a backoff or
// a restart honours a revocation made in the meantime. A refusal marks the
// message failed. When the policy chain can't decide, the message stays queued
// for its next attempt.
func (m *Module) deliver(ctx context.Context, msg store.Message) {
	err := governance.RequireWorkload(ctx, m.access, governance.ActionDeliver, governance.Resource{
		Kind: governance.KindDelivery, ID: msg.Channel,
	})
	switch {
	case errors.Is(err, governance.ErrDenied):
		m.recordFailure(ctx, msg, fmt.Errorf("%w: %w", connectors.ErrRejected, err), 0)
		return
	case err != nil:
		m.log.WarnContext(ctx, "delivery waits for access policies", "channel", msg.Channel, "message", msg.ID, "error", err)
		return
	}
	start := time.Now()
	external, err := m.sendTo(ctx, msg)
	took := time.Since(start)
	if err != nil {
		m.log.WarnContext(ctx, "delivery failed", "channel", msg.Channel, "message", msg.ID, "attempt", msg.Attempts, "error", err)
		m.recordFailure(ctx, msg, err, took)
		return
	}
	if err := m.outcomes.Sent(ctx, msg.Seq, msg.Attempts, external, took); err != nil {
		m.log.ErrorContext(ctx, "record delivery", "error", err)
	}
}

// recordFailure records why an attempt failed. It marks the delivery failed
// when the channel rejected it permanently or the retry limit is reached.
func (m *Module) recordFailure(ctx context.Context, msg store.Message, cause error, took time.Duration) {
	record := m.outcomes.Failed
	reason := cause.Error()
	switch {
	case errors.Is(cause, connectors.ErrRejected):
		record = m.outcomes.GaveUp
	case msg.Attempts >= maxAttempts:
		record = m.outcomes.GaveUp
		reason = fmt.Sprintf("gave up after %d attempts: %s", msg.Attempts, reason)
	}
	if err := record(ctx, msg.Seq, msg.Attempts, reason, took); err != nil {
		m.log.ErrorContext(ctx, "record failed delivery", "error", err)
	}
}

func (m *Module) sendTo(ctx context.Context, msg store.Message) (string, error) {
	c, ok := m.channels.Get(ctx, msg.Channel)
	if !ok {
		return "", fmt.Errorf("connector %q isn't running", msg.Channel)
	}
	deliveryType, raw, err := deliveryPayload(msg)
	if err != nil {
		return "", err
	}
	return c.Deliver(ctx, deliveryType, raw, msg.Key)
}

func deliveryPayload(msg store.Message) (deliveryType string, raw []byte, err error) {
	switch msg.Kind {
	case KindChangeRequest:
		raw, err = json.Marshal(map[string]string{
			"short_description": msg.Title,
			"description":       msg.Body,
		})
		return connectors.DeliveryChangeRequest, raw, err
	case KindChangeRequestWithdraw:
		raw, err = json.Marshal(map[string]string{
			"key":    msg.Body,
			"reason": msg.Title,
		})
		return connectors.DeliveryChangeRequestWithdraw, raw, err
	default:
		input := map[string]string{"title": msg.Title}
		if msg.Body != "" {
			input["body"] = msg.Body
		}
		if msg.Kind == KindApprovalRequest && msg.RequestID.Valid {
			input["approval_request_id"] = msg.RequestID.UUID.String()
		}
		raw, err = json.Marshal(input)
		return connectors.DeliveryMessage, raw, err
	}
}

// backoff returns the wait before the next attempt, given the number of
// attempts made so far.
func backoff(attempts int) time.Duration {
	if attempts >= 10 {
		return maxBackoff
	}
	return min(time.Duration(1<<attempts)*time.Second, maxBackoff)
}

// Register adds the composer API.
func (m *Module) Register(api huma.API) {
	tags := []string{"Composer"}
	httpapi.Register(api, httpapi.AdminAuthorized(governance.ActionRead, governance.KindDelivery), huma.Operation{
		OperationID: "list-composer-messages", Method: http.MethodGet, Path: "/api/composer/messages",
		Summary: "List composer messages with their delivery attempts", Tags: tags,
	}, m.messages)
	httpapi.Register(api, httpapi.AdminAuthorized(governance.ActionRead, governance.KindDelivery), huma.Operation{
		OperationID: "stream-composer", Method: http.MethodGet, Path: "/api/composer/stream",
		Summary: "Stream the seq of each new composer message", Tags: tags,
		Responses: map[string]*huma.Response{"200": {
			Description: "Server-sent events: a message event carrying {\"seq\": n} for each new message, and a keepalive comment while idle",
			Content:     map[string]*huma.MediaType{"text/event-stream": {Schema: &huma.Schema{Type: huma.TypeString}}},
		}},
	}, m.stream)
}

type messagesInput struct {
	After string `query:"after" doc:"Only messages after this seq; the latest page by default"`
}

// messages returns the newest page, or the messages after ?after=seq.
func (m *Module) messages(ctx context.Context, in *messagesInput) (*httpapi.Reply[[]Message], error) {
	var (
		rows []store.Message
		err  error
	)
	if in.After != "" {
		seq, perr := strconv.ParseInt(in.After, 10, 64)
		if perr != nil || seq < 0 {
			return nil, huma.NewError(http.StatusBadRequest, "after is a message seq")
		}
		rows, err = m.store.After(ctx, m.orgID, channelComposer, seq, pageSize)
	} else {
		rows, err = m.store.Latest(ctx, m.orgID, channelComposer, pageSize)
	}
	if err != nil {
		m.log.ErrorContext(ctx, "list composer messages", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't list messages")
	}
	keys := make([]string, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, row.Key)
	}
	attempts, err := m.store.AttemptsFor(ctx, m.orgID, keys)
	if err != nil {
		m.log.ErrorContext(ctx, "list delivery attempts", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't list messages")
	}
	byKey := make(map[string][]Attempt, len(rows))
	for _, a := range attempts {
		byKey[a.Key] = append(byKey[a.Key], Attempt{
			Channel: a.Channel, Attempt: a.Attempt, At: a.At, OK: a.OK,
			Response: a.Response, Error: a.Error, DurationMS: a.DurationMS,
		})
	}
	out := make([]Message, 0, len(rows))
	for _, row := range rows {
		msg := Message{Seq: row.Seq, ID: row.ID, Kind: row.Kind, Title: row.Title, Body: row.Body, CreatedAt: row.CreatedAt, Attempts: byKey[row.Key]}
		if row.RunID.Valid {
			msg.RunID = &row.RunID.UUID
		}
		if row.RequestID.Valid {
			msg.RequestID = &row.RequestID.UUID
		}
		if row.ExpiresAt.Valid {
			msg.ExpiresAt = &row.ExpiresAt.Time
		}
		out = append(out, msg)
	}
	return httpapi.OK(out), nil
}

// stream sends a server-sent event each time a composer message lands. It
// carries only the new seq: the client reads the messages themselves. A
// client that falls behind is cut off and reconnects with its cursor.
func (m *Module) stream(_ context.Context, _ *struct{}) (*huma.StreamResponse, error) {
	return &huma.StreamResponse{Body: func(hc huma.Context) {
		w := hc.BodyWriter()
		flusher, ok := w.(http.Flusher)
		if !ok {
			hc.SetStatus(http.StatusInternalServerError)
			return
		}
		notes, stop := m.hub.Subscribe(topicComposer)
		defer stop()
		hc.SetHeader("Content-Type", "text/event-stream")
		hc.SetHeader("Cache-Control", "no-store")
		hc.SetStatus(http.StatusOK)
		flusher.Flush()
		tick := time.NewTicker(heartbeat)
		defer tick.Stop()
		for {
			select {
			case <-hc.Context().Done():
				return
			case <-tick.C:
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
			case n, ok := <-notes:
				if !ok {
					return
				}
				if _, err := fmt.Fprintf(w, "event: message\ndata: {\"seq\":%d}\n\n", n.Seq); err != nil {
					return
				}
			}
			flusher.Flush()
		}
	}}, nil
}
