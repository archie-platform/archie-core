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
	// fallback is how long the sender waits when no message is pending. Queuing
	// a message wakes it, so this only covers a row another instance queued or a
	// wake that arrived while it was busy.
	fallback = 300 * time.Second
	// retryDelay is how soon a claim or next-due query that failed is tried
	// again, so a short database outage doesn't delay a delivery by the fallback.
	retryDelay = time.Second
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
// what is needed. When RecipientID is set, it routes only to that person's
// linked channel identities; when empty, it broadcasts to every active channel.
type Notification struct {
	RunID uuid.UUID
	// Key makes the notification idempotent; a workflow passes its step key so
	// a replayed step doesn't notify twice.
	Key string
	// RecipientID is the Archie identity ID of the addressee, or empty to
	// broadcast to every active channel.
	RecipientID string
	Title       string
	Body        string
}

// ApprovalRequest is one judged action waiting for a person's answer. It is
// carried like a notification, and adds the approval request an answer refers
// to and when the request expires. When RecipientID is set, it routes only to
// that person's linked channel identities; when empty, it broadcasts.
type ApprovalRequest struct {
	RunID     uuid.UUID
	RequestID uuid.UUID
	// Key makes the request idempotent, as a notification's does.
	Key string
	// RecipientID is the Archie identity ID of the targeted approver, or empty
	// to broadcast to every active channel.
	RecipientID string
	Title       string
	Body        string
	ExpiresAt   time.Time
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
	Seq          int64      `json:"seq"`
	ID           uuid.UUID  `json:"id"`
	Kind         string     `json:"kind"`
	RunID        *uuid.UUID `json:"run_id,omitzero"`
	WorkflowName string     `json:"workflow_name,omitzero"`
	RequestID    *uuid.UUID `json:"request_id,omitzero"`
	RecipientID  string     `json:"recipient_id,omitzero"`
	Title        string     `json:"title"`
	Body         string     `json:"body"`
	Read         bool       `json:"read"`
	ExpiresAt    *time.Time `json:"expires_at,omitzero"`
	CreatedAt    time.Time  `json:"created_at"`
	Attempts     []Attempt  `json:"attempts,omitzero"`
}

// ReadCursor is the caller's server-side composer read position.
type ReadCursor struct {
	ReadSeq int64 `json:"read_seq"`
}

// Attempt is one delivery attempt on one channel.
type Attempt struct {
	Channel    string    `json:"channel"`
	Recipient  string    `json:"recipient,omitzero"`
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

// ChannelLinks resolves an Archie identity ID to its linked channel accounts
// across the named connectors.
type ChannelLinks interface {
	LinkedChannels(ctx context.Context, accountID string, connectors ...string) ([]governance.ChannelLink, error)
}

// RunWorkflows resolves run IDs to their workflow names for composer messages.
type RunWorkflows interface {
	WorkflowNamesForRuns(ctx context.Context, orgID string, ids []uuid.UUID) (map[uuid.UUID]string, error)
}

// Module delivers one organisation's notifications, approval requests and
// answers.
type Module struct {
	orgID    string
	store    *store.Store
	inserts  inserter
	outcomes outcomes
	access   governance.Authorizer
	links    ChannelLinks
	runs     RunWorkflows
	hub      *hub.Hub
	channels Channels
	sender   channelSender
	log      *slog.Logger
	// metrics is where the deliveries queue is reported; nil in tests.
	metrics QueueMetrics
	// wake tells the sender a message was queued. It is buffered to one, so a
	// wake that arrives while the sender is busy is kept.
	wake chan struct{}
}

// inserter stores a queued or composer message row.
type inserter interface {
	Insert(ctx context.Context, m store.Message) (int64, bool, error)
}

// channelSender abstracts channel lookup and delivery so routing and delivery
// can be tested without launching connector processes.
type channelSender interface {
	DeliveringNames(ctx context.Context, delivery string) []string
	DeliverTo(ctx context.Context, channel, deliveryType string, raw []byte, key string) (string, error)
}

type connectorSender struct {
	channels Channels
}

func (s connectorSender) DeliveringNames(ctx context.Context, delivery string) []string {
	list := s.channels.Delivering(ctx, delivery)
	names := make([]string, 0, len(list))
	for _, c := range list {
		names = append(names, c.Name())
	}
	return names
}

func (s connectorSender) DeliverTo(ctx context.Context, channel, deliveryType string, raw []byte, key string) (string, error) {
	c, ok := s.channels.Get(ctx, channel)
	if !ok {
		return "", fmt.Errorf("connector %q isn't running", channel)
	}
	return c.Deliver(ctx, deliveryType, raw, key)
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

// UseLinks sets the lookup that resolves an addressed person's linked channel
// identities. Without it, addressed messages land only in the composer and are
// never broadcast.
func (m *Module) UseLinks(l ChannelLinks) { m.links = l }

// UseRuns sets the lookup that fills workflow_name on composer messages.
func (m *Module) UseRuns(r RunWorkflows) { m.runs = r }

// QueueMetrics is where the module reports the deliveries queue.
type QueueMetrics interface {
	// ClaimAttempt records a claim query on queue, whether or not it returned an item.
	ClaimAttempt(queue string)
	// Claimed records a claim on queue that returned an item that waited for it.
	Claimed(queue string, waited time.Duration)
	// UseQueueDepth makes queue's depth readable by read at scrape time.
	UseQueueDepth(queue string, read func(ctx context.Context) (claimable int, oldest time.Duration, err error))
}

// queueDeliveries is the deliveries queue's name in the queue metrics.
const queueDeliveries = "deliveries"

// UseQueueMetrics makes the module report its queue, and its depth, to q.
// Without it the module reports nothing.
func (m *Module) UseQueueMetrics(q QueueMetrics) {
	m.metrics = q
	q.UseQueueDepth(queueDeliveries, m.store.QueueDepth)
}

// NewModule returns the deliveries module for orgID, announcing new messages
// on h and sending them on every connector in channels that delivers them.
func NewModule(db *sqlx.DB, log *slog.Logger, orgID string, h *hub.Hub, channels Channels) *Module {
	st := store.New(db)
	return &Module{
		orgID: orgID, store: st, inserts: st, outcomes: st, hub: h,
		channels: channels, sender: connectorSender{channels: channels}, log: log, wake: make(chan struct{}, 1),
	}
}

func (m *Module) channelSender() channelSender {
	if m.sender != nil {
		return m.sender
	}
	return connectorSender{channels: m.channels}
}

func (m *Module) messageInserter() inserter {
	if m.inserts != nil {
		return m.inserts
	}
	return m.store
}

// Notify delivers n to the addressee's linked channels, or broadcasts to every
// active channel when RecipientID is empty. Delivering the same key again
// changes nothing.
func (m *Module) Notify(ctx context.Context, n Notification) error {
	if n.Key == "" {
		return errors.New("a notification needs a key")
	}
	return m.send(ctx, store.Message{
		ID: uuid.New(), Kind: KindNotification, RunID: uuid.NullUUID{UUID: n.RunID, Valid: n.RunID != uuid.Nil},
		RecipientID: n.RecipientID, Title: n.Title, Body: n.Body, Key: n.Key,
	})
}

// Send delivers text to one chat on the named channel, and returns when the
// channel has accepted it. The key makes the delivery idempotent on the
// channel, so a step that is replayed after a crash does not send twice.
func (m *Module) Send(ctx context.Context, channel, chatID, text, key string) error {
	raw, err := json.Marshal(map[string]string{"chat_id": chatID, "text": text})
	if err != nil {
		return err
	}
	if _, err := m.channelSender().DeliverTo(ctx, channel, connectors.DeliveryChatMessage, raw, key); err != nil {
		return fmt.Errorf("send to %s chat %s: %w", channel, chatID, err)
	}
	return nil
}

// Ask delivers an approval request to the addressee's linked channels, or
// broadcasts to every active channel when RecipientID is empty. Asking again
// for the same key changes nothing.
func (m *Module) Ask(ctx context.Context, a ApprovalRequest) error {
	if a.Key == "" {
		return errors.New("an approval request needs a key")
	}
	return m.send(ctx, store.Message{
		ID: uuid.New(), Kind: KindApprovalRequest, RunID: uuid.NullUUID{UUID: a.RunID, Valid: a.RunID != uuid.Nil},
		RequestID:   uuid.NullUUID{UUID: a.RequestID, Valid: a.RequestID != uuid.Nil},
		RecipientID: a.RecipientID, Title: a.Title, Body: a.Body, Key: a.Key,
		ExpiresAt: sql.NullTime{Time: a.ExpiresAt, Valid: !a.ExpiresAt.IsZero()},
	})
}

// Told records what someone answered, so the composer shows the answer beside
// the request it settles. When a.RecipientID is set, external delivery routes
// only to that person's linked channels.
func (m *Module) Told(ctx context.Context, a ApprovalRequest, answer string) error {
	return m.send(ctx, store.Message{
		ID: uuid.New(), Kind: KindApprovalAnswer, RunID: uuid.NullUUID{UUID: a.RunID, Valid: a.RunID != uuid.Nil},
		RequestID:   uuid.NullUUID{UUID: a.RequestID, Valid: a.RequestID != uuid.Nil},
		RecipientID: a.RecipientID, Title: a.Title, Body: answer, Key: a.Key + ":answer",
	})
}

// OpenChangeRequest queues a change_request delivery on every running connector
// that declares it, failing closed when no such connector is running.
func (m *Module) OpenChangeRequest(ctx context.Context, cr ChangeRequest) error {
	if cr.Key == "" {
		return errors.New("a change request needs a key")
	}
	targets := m.channelSender().DeliveringNames(ctx, connectors.DeliveryChangeRequest)
	if len(targets) == 0 {
		return errors.New("no running connector supports change_request delivery")
	}
	ins := m.messageInserter()
	if _, _, err := ins.Insert(ctx, store.Message{
		ID: uuid.New(), OrgID: m.orgID, Channel: channelComposer, Kind: KindNotification,
		RunID: uuid.NullUUID{UUID: cr.RunID, Valid: cr.RunID != uuid.Nil},
		Title: cr.ShortDescription, Body: cr.Description, Key: cr.Key + ":change_request:opened", Sent: true,
	}); err != nil {
		return err
	}
	for _, channel := range targets {
		if _, _, err := ins.Insert(ctx, store.Message{
			ID: uuid.New(), OrgID: m.orgID, Channel: channel, Kind: KindChangeRequest,
			RunID:     uuid.NullUUID{UUID: cr.RunID, Valid: cr.RunID != uuid.Nil},
			RequestID: uuid.NullUUID{UUID: cr.RequestID, Valid: cr.RequestID != uuid.Nil},
			Title:     cr.ShortDescription, Body: cr.Description, Key: cr.Key + ":change_request", Sent: false,
		}); err != nil {
			return err
		}
		m.queued()
	}
	return nil
}

// WithdrawChangeRequest queues a change_request_withdraw delivery on every
// running connector that declares it.
func (m *Module) WithdrawChangeRequest(ctx context.Context, runID, requestID uuid.UUID, key, reason string) error {
	if key == "" {
		return errors.New("a change request withdrawal needs a key")
	}
	ins := m.messageInserter()
	for _, channel := range m.channelSender().DeliveringNames(ctx, connectors.DeliveryChangeRequestWithdraw) {
		if _, _, err := ins.Insert(ctx, store.Message{
			ID: uuid.New(), OrgID: m.orgID, Channel: channel, Kind: KindChangeRequestWithdraw,
			RunID:     uuid.NullUUID{UUID: runID, Valid: runID != uuid.Nil},
			RequestID: uuid.NullUUID{UUID: requestID, Valid: requestID != uuid.Nil},
			Title:     reason, Body: key + ":change_request", Key: key + ":change_request_withdraw", Sent: false,
		}); err != nil {
			return err
		}
		m.queued()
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

// deliveryTarget is one external channel and optional linked identity to queue
// a message for.
type deliveryTarget struct {
	channel   string
	recipient string
}

// send writes msg to the composer, which wakes its readers, and queues it for
// external channels. When msg.RecipientID is set, only that person's linked
// channel identities on active connectors receive it; broadcast happens only
// when msg.RecipientID is empty.
func (m *Module) send(ctx context.Context, msg store.Message) error {
	ins := m.messageInserter()
	msg.OrgID, msg.Channel, msg.Recipient, msg.Sent = m.orgID, channelComposer, "", true
	seq, created, err := ins.Insert(ctx, msg)
	if err != nil {
		return err
	}
	if created && m.hub != nil {
		m.hub.Publish(hub.Note{Topic: topicComposer, Seq: seq})
	}
	targets, err := m.externalTargets(ctx, msg.RecipientID)
	if err != nil {
		return err
	}
	for _, target := range targets {
		// Each channel and recipient keeps its own row and id.
		row := msg
		row.ID, row.Channel, row.Recipient, row.Sent = uuid.New(), target.channel, target.recipient, false
		if _, _, err := ins.Insert(ctx, row); err != nil {
			return err
		}
		m.queued()
	}
	return nil
}

// externalTargets returns the external channel rows a message should queue.
// An empty recipientID broadcasts to every active message channel. A non-empty
// recipientID resolves that person's linked identities across active channels
// and never falls back to broadcast.
func (m *Module) externalTargets(ctx context.Context, recipientID string) ([]deliveryTarget, error) {
	active := m.channelSender().DeliveringNames(ctx, connectors.DeliveryMessage)
	if len(active) == 0 {
		return nil, nil
	}
	if recipientID == "" {
		targets := make([]deliveryTarget, 0, len(active))
		for _, ch := range active {
			targets = append(targets, deliveryTarget{channel: ch})
		}
		return targets, nil
	}
	if m.links == nil {
		m.log.WarnContext(ctx, "addressed delivery skipped external channels: channel links lookup not configured", "recipient_id", recipientID)
		return nil, nil
	}
	links, err := m.links.LinkedChannels(ctx, recipientID, active...)
	if err != nil {
		return nil, fmt.Errorf("resolve channel links for %s: %w", recipientID, err)
	}
	activeSet := make(map[string]bool, len(active))
	for _, ch := range active {
		activeSet[ch] = true
	}
	seen := make(map[deliveryTarget]bool, len(links))
	targets := make([]deliveryTarget, 0, len(links))
	for _, link := range links {
		if !activeSet[link.Connector] || link.Subject == "" {
			continue
		}
		t := deliveryTarget{channel: link.Connector, recipient: link.Subject}
		if seen[t] {
			continue
		}
		seen[t] = true
		targets = append(targets, t)
	}
	if len(targets) == 0 {
		m.log.InfoContext(ctx, "addressee has no linked external channels; delivered to composer only", "recipient_id", recipientID)
	}
	return targets, nil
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
//
// The first iteration claims immediately, so rows a crash left due are resumed
// at boot. With nothing due the sender sleeps until the next attempt is due or
// the fallback, and a queued message wakes it, so an idle process claims once
// every fallback rather than once a second.
func (m *Module) Work(ctx context.Context) {
	for ctx.Err() == nil {
		msg, found, err := m.store.Claim(ctx, backoff)
		m.reportClaim(msg, found)
		switch {
		case err != nil:
			m.log.ErrorContext(ctx, "claim delivery", "error", err)
			if !m.wait(ctx, retryDelay) {
				return
			}
			continue
		case found:
			m.deliver(ctx, msg)
			continue
		}
		due, err := m.store.NextDue(ctx)
		if err != nil {
			m.log.ErrorContext(ctx, "read the next delivery", "error", err)
			if !m.wait(ctx, retryDelay) {
				return
			}
			continue
		}
		if !m.wait(ctx, untilDue(due)) {
			return
		}
	}
}

// reportClaim records a claim attempt on the deliveries queue, and the claim
// and its wait when the attempt returned a message.
func (m *Module) reportClaim(msg store.Message, claimed bool) {
	if m.metrics == nil {
		return
	}
	m.metrics.ClaimAttempt(queueDeliveries)
	if claimed {
		m.metrics.Claimed(queueDeliveries, time.Since(msg.NextAttemptAt))
	}
}

// untilDue is how long to wait for the next message: the time until it is due,
// or the fallback when none is pending or the one pending is further off. A
// message whose time has passed was due when the claim ran and another worker
// held it, so the wait is the retry delay rather than none at all.
func untilDue(due sql.NullTime) time.Duration {
	if !due.Valid {
		return fallback
	}
	switch wait := time.Until(due.Time); {
	case wait <= 0:
		return retryDelay
	case wait < fallback:
		return wait
	default:
		return fallback
	}
}

// wait sleeps until a message is queued, the timer expires or ctx ends, and
// reports whether the sender should keep going.
func (m *Module) wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-m.wake:
		return true
	case <-timer.C:
		return true
	}
}

// Wake makes the sender claim now, for a process that learned of a message from
// outside this one.
func (m *Module) Wake() { m.queued() }

// queued tells the sender a message was written, so it claims without waiting
// for the fallback.
func (m *Module) queued() {
	if m.wake == nil {
		return
	}
	select {
	case m.wake <- struct{}{}:
	default:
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
	deliveryType, raw, err := deliveryPayload(msg)
	if err != nil {
		return "", err
	}
	key := msg.Key
	if msg.Recipient != "" {
		key = msg.Key + ":" + msg.Recipient
	}
	return m.channelSender().DeliverTo(ctx, msg.Channel, deliveryType, raw, key)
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
		if msg.Recipient != "" {
			input["recipient"] = msg.Recipient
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
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindDelivery), huma.Operation{
		OperationID: "list-composer-messages", Method: http.MethodGet, Path: "/api/composer/messages",
		Summary: "List composer messages with their delivery attempts", Tags: tags,
	}, m.messages)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindDelivery), huma.Operation{
		OperationID: "mark-composer-read", Method: http.MethodPost, Path: "/api/composer/read",
		Summary: "Mark composer messages read for the caller", Tags: tags,
	}, m.markRead)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindDelivery), huma.Operation{
		OperationID: "stream-composer", Method: http.MethodGet, Path: "/api/composer/stream",
		Summary: "Stream the seq of each new composer message", Tags: tags,
		Responses: map[string]*huma.Response{"200": {
			Description: "Server-sent events: a message event carrying {\"seq\": n} for each new message, and a keepalive comment while idle",
			Content:     map[string]*huma.MediaType{"text/event-stream": {Schema: &huma.Schema{Type: huma.TypeString}}},
		}},
	}, m.stream)
}

type markReadInput struct {
	Body struct {
		Seq int64 `json:"seq,omitzero" minimum:"0" doc:"Highest message seq to mark read; when omitted, marks every current message read"`
	}
}

func (m *Module) markRead(ctx context.Context, in *markReadInput) (*httpapi.Reply[ReadCursor], error) {
	readSeq, err := m.store.MarkRead(ctx, m.orgID, channelComposer, governance.CallerID(ctx), in.Body.Seq)
	if err != nil {
		m.log.ErrorContext(ctx, "mark composer read", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't update read status")
	}
	return httpapi.OK(ReadCursor{ReadSeq: readSeq}), nil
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
	caller := governance.CallerID(ctx)
	if in.After != "" {
		seq, perr := strconv.ParseInt(in.After, 10, 64)
		if perr != nil || seq < 0 {
			return nil, huma.NewError(http.StatusBadRequest, "after is a message seq")
		}
		rows, err = m.store.After(ctx, m.orgID, channelComposer, caller, seq, pageSize)
	} else {
		rows, err = m.store.Latest(ctx, m.orgID, channelComposer, caller, pageSize)
	}
	if err != nil {
		m.log.ErrorContext(ctx, "list composer messages", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't list messages")
	}
	readSeq, err := m.store.ReadCursor(ctx, m.orgID, caller)
	if err != nil {
		m.log.WarnContext(ctx, "read composer cursor", "error", err)
	}
	keys := make([]string, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, row.Key)
	}
	wfNames := m.workflowNamesFor(ctx, rows)
	attempts, err := m.store.AttemptsFor(ctx, m.orgID, keys)
	if err != nil {
		m.log.ErrorContext(ctx, "list delivery attempts", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't list messages")
	}
	byKey := make(map[string][]Attempt, len(rows))
	for _, a := range attempts {
		byKey[a.Key] = append(byKey[a.Key], Attempt{
			Channel: a.Channel, Recipient: a.Recipient, Attempt: a.Attempt, At: a.At, OK: a.OK,
			Response: a.Response, Error: a.Error, DurationMS: a.DurationMS,
		})
	}
	out := make([]Message, 0, len(rows))
	for _, row := range rows {
		msg := Message{
			Seq: row.Seq, ID: row.ID, Kind: row.Kind, RecipientID: row.RecipientID,
			Title: row.Title, Body: row.Body, Read: row.Seq <= readSeq,
			CreatedAt: row.CreatedAt, Attempts: byKey[row.Key],
		}
		if row.RunID.Valid {
			msg.RunID = &row.RunID.UUID
			msg.WorkflowName = wfNames[row.RunID.UUID]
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

func (m *Module) workflowNamesFor(ctx context.Context, rows []store.Message) map[uuid.UUID]string {
	if m.runs == nil {
		return nil
	}
	seen := make(map[uuid.UUID]struct{})
	var runIDs []uuid.UUID
	for _, row := range rows {
		if !row.RunID.Valid {
			continue
		}
		if _, ok := seen[row.RunID.UUID]; ok {
			continue
		}
		seen[row.RunID.UUID] = struct{}{}
		runIDs = append(runIDs, row.RunID.UUID)
	}
	if len(runIDs) == 0 {
		return nil
	}
	names, err := m.runs.WorkflowNamesForRuns(ctx, m.orgID, runIDs)
	if err != nil {
		m.log.WarnContext(ctx, "resolve composer workflow names", "error", err)
		return nil
	}
	return names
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
