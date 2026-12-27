// Package events is how Archie hears: sources deliver payloads, a connector
// turns each verified payload into typed events, and every event is stored
// before it is acknowledged. A source whose connector holds its own connection
// (a chat long poll) streams its events instead, resuming from a stored
// cursor. A dispatcher then claims each new event, settles an approval it
// answers, links a resolve to what it resolves, and starts a run for every
// trigger it matches.
package events

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/internal/platform/httpjson"
	"github.com/archie-platform/archie-core/modules/alerts"
	"github.com/archie-platform/archie-core/modules/approvals"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/events/internal/expr"
	"github.com/archie-platform/archie-core/modules/events/internal/mapping"
	"github.com/archie-platform/archie-core/modules/events/internal/match"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runs"
)

var validName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// Connectors finds the running connector a source reads with, and says what a
// connector declared when it last loaded.
// Connector is what events needs of a running connector: parsing deliveries,
// and streaming events for a source whose connector listens.
type Connector interface {
	Parse(ctx context.Context, body []byte, headers map[string]string) ([]connectors.Event, error)
	Listens() bool
	Listen(ctx context.Context, cursor string, store func(events []connectors.Event, cursor string) error) error
}

type Connectors interface {
	Get(ctx context.Context, name string) (Connector, bool)
	Capabilities(ctx context.Context, connector string) (connectors.Capabilities, bool, error)
}

// Runs starts runs for matched triggers, and says whether a trigger could
// start its workflow.
type Runs interface {
	Start(ctx context.Context, req runs.StartRequest) (uuid.UUID, error)
	CheckTrigger(ctx context.Context, orgID string, workflow uuid.UUID) error
	CheckTriggerWithInputs(ctx context.Context, orgID string, workflow uuid.UUID, supplied ...string) error
	WorkflowInputs(ctx context.Context, orgID string, workflow uuid.UUID) (map[string]runs.InputSpec, error)
	WorkflowActionClasses(ctx context.Context, orgID string, workflow uuid.UUID) ([]string, error)
	WorkflowName(ctx context.Context, orgID string, workflow uuid.UUID) (string, error)
	Cancel(ctx context.Context, orgID string, id uuid.UUID) error
	SignalTask(ctx context.Context, orgID, connector, key string, payload jsontext.Value) error
}

// Deliveries recognises the echo of a message Archie sent. It returns the run
// that sent the message the ids name on channel, which is nil when the message
// belonged to no run.
type Deliveries interface {
	SentBy(ctx context.Context, channel string, ids ...string) (run uuid.UUID, found bool, err error)
	// RequestByExternalID resolves a confirmed change_request's external ID
	// back to its approval request ID.
	RequestByExternalID(ctx context.Context, channel, externalID string) (uuid.UUID, bool, error)
	// Send writes text to one chat on a channel.
	Send(ctx context.Context, channel, chatID, text, key string) error
}

// Answers settles the approval requests answer events name.
type Answers interface {
	Settle(ctx context.Context, id uuid.UUID, who governance.Subject, via string, approved bool) (bool, error)
	SettleChangeRequest(ctx context.Context, id uuid.UUID, connector, changeNumber string, approved bool) (bool, error)
}

// Links binds the channel accounts that account.link events name to the
// accounts that issued their codes.
type Links interface {
	CompleteLink(ctx context.Context, issuer, subject, name, code string) (governance.Identity, error)
	// LinkingURL is the dashboard page where a person links a channel account.
	LinkingURL(ctx context.Context) (string, error)
}

// The events a channel emits. An answer carries the approval request and the
// person's decision; a link carries the code the person sent to the channel.
// Both name the sender as "<connector>:<channel user id>" in by, and may name
// the chat to reply to in chat_id.
const (
	answerType         = "approval.answer"
	linkType           = "account.link"
	changeApprovedType = "change.approved"
	changeRejectedType = "change.rejected"
)

// withdrawType is the event a source emits when the subject of an earlier event
// no longer qualifies: an issue that was closed, lost its label or lost its
// assignee. It stops the runs that subject started.
const withdrawType = "issue.withdrawn"

// taskFinishedType is the event a connector emits when a previously pending
// action finishes. It resumes the run waiting on that action's idempotency key.
const taskFinishedType = "task.finished"

// intakePerPass caps how many runs one dispatch pass starts, so a burst of
// events queues its work over several passes instead of starting every matching
// run at once. The events left over stay undispatched for the next pass.
const intakePerPass = 20

// fallback is how long a loop waits when nothing woke it: the dispatcher with
// nothing to claim, and the listener check. Every producer of their work wakes
// them, so this only covers a wake that arrived while the loop was busy, and a
// source whose connector comes up after boot.
const fallback = 300 * time.Second

// retryDelay is how soon a query that failed is tried again, so a short
// database outage costs a second rather than the fallback.
const retryDelay = time.Second

// intakePause is how long a pass that started its cap of runs waits before
// starting more, so a burst queues its work over several passes.
const intakePause = time.Second

// listenRetry is how long a listener waits after its stream breaks.
const listenRetry = 5 * time.Second

// dispatchTimeout bounds one event's dispatch, so a dependency that stops
// answering fails that event instead of holding the dispatch transaction and
// stopping dispatch for every event behind it.
const dispatchTimeout = 30 * time.Second

// replyTimeout bounds one reply to a channel, sent after the dispatch commits.
const replyTimeout = 10 * time.Second

// Alerts follows the alerts a source's events open and resolve.
type Alerts interface {
	Observe(ctx context.Context, tx *sqlx.Tx, e alerts.Event) (*alerts.Alert, func(), error)
	AttachRun(ctx context.Context, tx *sqlx.Tx, alert alerts.Alert, runID uuid.UUID) error
}

// UseAlerts makes dispatch open and resolve alerts for sources that declare
// them.
func (m *Module) UseAlerts(a Alerts) { m.alerts = a }

// Module hears events for one organisation.
type Module struct {
	alerts Alerts
	// afterCommit holds what the event being dispatched asks to run once its
	// transaction commits.
	afterCommit []func(context.Context)
	orgID       string
	store       *store.Store
	// sourceLister lists the org's sources; it is the store except in tests.
	sourceLister sourceLister
	artefacts    *artefacts.Store
	reader       sourceReader
	inserter     eventInserter
	types        typeReader
	delivery     governance.DeliveryAuthorizer
	proxies      func(context.Context) ([]netip.Prefix, error)
	sealer       Sealer
	parse        func(ctx context.Context, connector string, body []byte, headers map[string]string) ([]connectors.Event, error)
	connectors   Connectors
	runs         Runs
	answers      Answers
	links        Links
	deliveries   Deliveries
	log          *slog.Logger
	// metrics is where the two queues are reported; nil in tests.
	metrics QueueMetrics
	// scheduleWake carries a signal that a schedule write may have moved the
	// next due time. nextPrune is only touched by the Work goroutine.
	scheduleWake chan struct{}
	// dispatchWake carries a signal that save stored a new event, so the
	// dispatcher wakes instead of waiting out the fallback.
	dispatchWake chan struct{}
	// listenerWake carries a signal that a source changed, so the listener
	// check runs now instead of waiting out its interval.
	listenerWake chan struct{}
	nextPrune    time.Time
	// runsThisPass counts the runs the current dispatch pass has started.
	runsThisPass int
}

// NewModule returns the events module for orgID.
func NewModule(db *sqlx.DB, log *slog.Logger, orgID string, sealer Sealer, c Connectors, r Runs, a Answers, l Links, d Deliveries) *Module {
	st := store.New(db)
	m := &Module{orgID: orgID, store: st, sourceLister: st, reader: st, inserter: st, types: st, sealer: sealer, connectors: c, runs: r, answers: a, links: l, deliveries: d, log: log, scheduleWake: make(chan struct{}, 1), dispatchWake: make(chan struct{}, 1), listenerWake: make(chan struct{}, 1)}
	m.parse = m.parseWith
	return m
}

// QueueMetrics is where the module reports the events and schedules queues.
type QueueMetrics interface {
	// ClaimAttempt records a claim query on queue, whether or not it returned an item.
	ClaimAttempt(queue string)
	// Claimed records a claim on queue that returned an item that waited for it.
	Claimed(queue string, waited time.Duration)
	// UseQueueDepth makes queue's depth readable by read at scrape time.
	UseQueueDepth(queue string, read func(ctx context.Context) (claimable int, oldest time.Duration, err error))
}

// Queue names in the queue metrics.
const (
	queueEvents    = "events"
	queueSchedules = "schedules"
)

// UseQueueMetrics makes the module report its two queues, and their depths, to
// q. Without it the module reports nothing.
func (m *Module) UseQueueMetrics(q QueueMetrics) {
	m.metrics = q
	q.UseQueueDepth(queueEvents, m.store.EventDepth)
	q.UseQueueDepth(queueSchedules, func(ctx context.Context) (int, time.Duration, error) {
		return m.store.ScheduleDepth(ctx, m.orgID)
	})
}

// Auditor writes an audit row inside the transaction that makes a change, and
// returns a function to run after that transaction commits.
type Auditor interface {
	RecordTx(ctx context.Context, tx sqlx.ExecerContext, e audit.Event) (func(), error)
}

// UseAudit sets the auditor that every change to a source, event type, mapping
// or trigger writes through. Until it is set those changes fail.
func (m *Module) UseAudit(a Auditor) { m.store.UseAudit(a) }

// sourceReader looks up sources by ID or an existing webhook alias.
type sourceReader interface {
	SourceByPath(ctx context.Context, orgID, path string) (store.Source, error)
	Source(ctx context.Context, orgID string, id uuid.UUID) (store.Source, error)
}

// sourceLister lists an org's sources, for the listener check.
type sourceLister interface {
	Sources(ctx context.Context, orgID string) ([]store.Source, error)
}

// eventInserter stores an event, and reports false when its source event id
// was stored before.
type eventInserter interface {
	Insert(ctx context.Context, e store.Event) (isNew bool, err error)
}

// UseDeliveryPolicy gives intake the policy that decides, per source and
// sender address, who may deliver. Until it is set every delivery is refused.
func (m *Module) UseDeliveryPolicy(d governance.DeliveryAuthorizer) { m.delivery = d }

const webhookPrefix = "/hooks/id/"

func webhookURL(id uuid.UUID) string { return webhookPrefix + id.String() }

// Routes adds the webhook intake outside the API because sources verify their own deliveries.
func (m *Module) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+webhookPrefix+"{sourceID}", m.intake)
	// Keep issued URLs working without letting an alias shadow a UUID route.
	mux.HandleFunc("POST /hooks/{path}", m.intake)
}

func (m *Module) webhookSource(r *http.Request) (store.Source, error) {
	if path := r.PathValue("path"); path != "" {
		return m.reader.SourceByPath(r.Context(), m.orgID, path)
	}
	id, err := uuid.Parse(r.PathValue("sourceID"))
	if err != nil {
		return store.Source{}, store.ErrNotFound
	}
	return m.reader.Source(r.Context(), m.orgID, id)
}

// intake verifies a delivery, checks the source's delivery policy, parses it
// with the source's connector and stores each event before responding. A
// redelivered event violates a uniqueness constraint, is counted as a
// duplicate and is not dispatched again.
func (m *Module) intake(w http.ResponseWriter, r *http.Request) {
	d, status, err := m.accept(r)
	if err != nil {
		httpjson.Error(w, status, err.Error())
		return
	}
	stored, duplicates, err := m.save(r.Context(), d.admission, d.events, d.body, d.arrival)
	if err != nil {
		httpjson.Error(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	httpjson.Write(w, http.StatusAccepted, map[string]int{"stored": stored, "duplicates": duplicates})
}

// delivery is a webhook delivery that passed verification and was parsed.
type delivery struct {
	src store.Source
	// admission is set after the source's delivery policy allows the sender.
	admission admission
	events    []connectors.Event
	body      []byte
	arrival   arrival
}

// accept verifies a delivery against its source's scheme, then passes it to
// the connector for parsing. A delivery that fails verification is rejected
// with 401 before the connector sees its body, and the rejection is logged.
// An unknown source and a failed verification get the same response, so a
// caller cannot use it to discover webhook paths.
func (m *Module) accept(r *http.Request) (d delivery, status int, err error) {
	ctx := r.Context()
	src, err := m.webhookSource(r)
	if errors.Is(err, store.ErrNotFound) {
		return d, http.StatusUnauthorized, errUnknown
	}
	if err != nil {
		return d, http.StatusServiceUnavailable, errors.New("events store unavailable")
	}
	d.src = src
	// A token is checked before the body is read. A signature covers the body,
	// so it is checked on the raw bytes as soon as they are read. A source that
	// checks nothing takes deliveries only once a person approved that.
	switch src.Verification {
	case store.Token:
		if err := checkToken(src, r); err != nil {
			return m.refuse(ctx, d, err)
		}
		d.arrival.verification = store.TokenVerified
	case store.HMAC:
		d.arrival.verification = store.Signed
	case store.None:
		if !src.UnsignedApproved {
			return m.refuse(ctx, d, fmt.Errorf("%w: the source isn't approved for unsigned deliveries", errUnverified))
		}
		d.arrival.verification = store.Unsigned
	default:
		return m.refuse(ctx, d, fmt.Errorf("unknown verification %q", src.Verification))
	}
	d.body, err = httpjson.Body(r)
	if err != nil {
		return d, http.StatusRequestEntityTooLarge, err
	}
	if src.Verification == store.HMAC {
		if err := m.verifyHMAC(src, r.Header, d.body); err != nil {
			return m.refuse(ctx, d, err)
		}
	}
	addr := m.clientAddr(ctx, r)
	d.admission, status, err = m.admit(ctx, src, addr)
	if err != nil {
		return d, status, err
	}
	d.events, err = m.parse(ctx, src.Connector, d.body, map[string]string{"Content-Type": r.Header.Get("Content-Type")})
	if errors.Is(err, errConnectorDown) {
		return d, http.StatusServiceUnavailable, err
	}
	if err != nil {
		return d, http.StatusBadRequest, err
	}
	d.arrival.addr = addr
	d.arrival.headers = r.Header
	return d, 0, nil
}

var (
	errUnknown       = errors.New("unknown source or failed verification")
	errConnectorDown = errors.New("connector isn't running")
)

// refuse logs why a delivery was rejected and chooses the status: 401 when
// verification failed, 503 when verification could not run.
func (m *Module) refuse(ctx context.Context, d delivery, err error) (delivery, int, error) {
	m.log.WarnContext(ctx, "refused webhook delivery", "source", d.src.ID, "verification", d.src.Verification, "reason", err.Error())
	if errors.Is(err, errUnverified) {
		return d, http.StatusUnauthorized, errUnknown
	}
	return d, http.StatusServiceUnavailable, errors.New("couldn't verify the delivery")
}

var (
	errDeliveryDenied      = errors.New("delivery not permitted")
	errDeliveryUnavailable = errors.New("delivery policy unavailable")
)

// admission records that the source's delivery policy allowed a sender. Only
// admit creates one and save requires one, so no intake path can store events
// without evaluating the policy.
type admission struct {
	src store.Source
}

// admit evaluates the source's delivery policy against the sender's address.
// The address is empty for a source without a remote sender, such as a
// connector's listener stream. Verified deliveries are evaluated too. If the
// policy chain returns no decision, admit returns 503 so that a webhook sender
// retries, and nothing is stored.
func (m *Module) admit(ctx context.Context, src store.Source, addr string) (admission, int, error) {
	if m.delivery == nil {
		return admission{}, http.StatusServiceUnavailable, errDeliveryUnavailable
	}
	// Delivery policies belong to the operating organisation, whatever the
	// source's own org id says.
	d := m.delivery.AuthorizeDelivery(ctx, governance.DefaultOrgID, src.ID.String(), addr)
	switch {
	case d.Allowed:
		return admission{src: src}, 0, nil
	case errors.Is(d.Err, governance.ErrChainUnavailable):
		m.log.WarnContext(ctx, "delivery policy unavailable", "source", src.ID)
		return admission{}, http.StatusServiceUnavailable, errDeliveryUnavailable
	}
	m.log.WarnContext(ctx, "refused delivery", "source", src.ID, "reason", "delivery policy", "level", d.Level, "policies", d.Deciders)
	return admission{}, http.StatusForbidden, errDeliveryDenied
}

// clientAddr returns the request's client address: the connection's peer
// address, or the forwarded client address when the peer is a trusted proxy.
func (m *Module) clientAddr(ctx context.Context, r *http.Request) string {
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	return forwardedClient(peer, r.Header.Values("X-Forwarded-For"), m.trustedProxies(ctx))
}

// forwardedClient returns the client address from X-Forwarded-For. The header
// lists the client first, followed by each proxy that relayed the request.
// Only entries appended by trusted proxies are reliable, because a client can
// set any value at the left end, so the list is read from right to left and
// the first address that is not a trusted proxy is returned. The peer address
// is returned when the peer is not trusted or the header can't be parsed.
func forwardedClient(peer string, forwarded []string, trusted []netip.Prefix) string {
	if len(trusted) == 0 || !isTrusted(peer, trusted) {
		return peer
	}
	hops := strings.Split(strings.Join(forwarded, ","), ",")
	for i, hop := range slices.Backward(hops) {
		hop := strings.TrimSpace(hop)
		addr, err := netip.ParseAddr(hop)
		if err != nil {
			return peer
		}
		if i == 0 || !isTrusted(hop, trusted) {
			return addr.Unmap().String()
		}
	}
	return peer
}

// isTrusted reports whether addr is inside any of the trusted prefixes.
func isTrusted(addr string, trusted []netip.Prefix) bool {
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return false
	}
	a = a.Unmap()
	return slices.ContainsFunc(trusted, func(p netip.Prefix) bool { return p.Contains(a) })
}

// trustedProxies returns the configured trusted proxy prefixes.
func (m *Module) trustedProxies(ctx context.Context) []netip.Prefix {
	if m.proxies == nil {
		return nil
	}
	prefixes, err := m.proxies(ctx)
	if err != nil {
		m.log.WarnContext(ctx, "read trusted proxies", "error", err)
		return nil
	}
	return prefixes
}

// UseTrustedProxies sets the function that reads the trusted reverse proxies.
// If it is not set, X-Forwarded-For is ignored.
func (m *Module) UseTrustedProxies(read func(context.Context) ([]netip.Prefix, error)) {
	m.proxies = read
}

// parseWith has a running connector parse a delivery.
func (m *Module) parseWith(ctx context.Context, connector string, body []byte, headers map[string]string) ([]connectors.Event, error) {
	conn, ok := m.connectors.Get(ctx, connector)
	if !ok {
		return nil, fmt.Errorf("connector %s: %w", connector, errConnectorDown)
	}
	return conn.Parse(ctx, body, headers)
}

// save stores each event with the payload it arrived in, recording at arrival
// whether it echoes a delivery Archie sent, so those never reach grouping.
func (m *Module) save(ctx context.Context, adm admission, parsed []connectors.Event, body []byte, a arrival) (stored, duplicates int, err error) {
	// A batch that fails part way leaves the events stored before the failure,
	// so it wakes the dispatcher on the way out however it ends.
	defer func() {
		if stored > 0 {
			m.wakeDispatch()
		}
	}()
	src := adm.src
	if len(keyPaths(src)) == 0 {
		if fields := m.declaredKeyFields(ctx, src.Connector); len(fields) > 0 {
			if raw, err := json.Marshal(fields); err == nil {
				src.KeyFields = raw
			}
		}
	}
	for i, e := range parsed {
		run, own, err := m.deliveries.SentBy(ctx, src.Connector, e.SourceEventID, e.LinkKey)
		if err != nil {
			return stored, duplicates, fmt.Errorf("check delivery provenance: %w", err)
		}
		row := newRow(m.orgID, src, e, body, own, run)
		if err := m.decorate(ctx, &row, src, a, i); err != nil {
			return stored, duplicates, err
		}
		isNew, err := m.inserter.Insert(ctx, row)
		if err != nil {
			return stored, duplicates, err
		}
		if isNew {
			stored++
		} else {
			duplicates++
		}
	}
	return stored, duplicates, nil
}

// wakeDispatch wakes the dispatch loop in-process once a new event is stored.
func (m *Module) wakeDispatch() {
	select {
	case m.dispatchWake <- struct{}{}:
	default:
	}
}

// Wake wakes every loop of the module after another process committed work it
// would claim: an event to dispatch, a source to listen to, or a schedule whose
// next due time changed.
func (m *Module) Wake() {
	m.wakeDispatch()
	m.wakeListeners()
	m.wakeSchedules()
}

// wakeListeners makes the Work loop check its listeners now, after a source
// was created, changed or deleted.
func (m *Module) wakeListeners() {
	select {
	case m.listenerWake <- struct{}{}:
	default:
	}
}

// Work listens to every listening source and dispatches stored events until
// ctx ends. It sleeps only when there is nothing to do: a stored event or a
// changed source wakes it in-process, and the fallback only covers a wake that
// arrived while it was busy.
func (m *Module) Work(ctx context.Context) {
	var listeners sync.WaitGroup
	defer listeners.Wait()
	listening := map[uuid.UUID]*listener{}
	nextCheck, nextSchedule := time.Time{}, time.Time{}
	for ctx.Err() == nil {
		nextSchedule, nextCheck = m.drainWakes(nextSchedule, nextCheck)
		if now := time.Now(); !now.Before(nextSchedule) {
			nextSchedule = m.tick(ctx, now)
		}
		if !time.Now().Before(nextCheck) {
			nextCheck = m.checkListeners(ctx, &listeners, listening)
		}
		if m.runsThisPass >= intakePerPass {
			// The pass has started its cap of runs, so it waits one short pause
			// before starting more, whatever wakes it. The events left over stay
			// undispatched for the next pass.
			m.runsThisPass = 0
			if !m.pause(ctx, intakePause) {
				return
			}
			continue
		}
		dispatched, err := m.dispatchOnce(ctx)
		if dispatched {
			continue
		}
		if err != nil {
			// A claim that failed has no event to wait on and no wake coming, so
			// it is tried again soon rather than at the fallback.
			m.runsThisPass = 0
			if !m.pause(ctx, retryDelay) {
				return
			}
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(fallback):
		case <-m.scheduleWake:
			nextSchedule = time.Time{}
		case <-m.dispatchWake:
		case <-m.listenerWake:
			nextCheck = time.Time{}
		}
		// A wait with nothing to dispatch ends the pass.
		m.runsThisPass = 0
	}
}

// pause sleeps for d or until ctx ends, and reports whether to keep going.
func (m *Module) pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// drainWakes consumes pending wake signals, clearing the times they reset.
func (m *Module) drainWakes(nextSchedule, nextCheck time.Time) (time.Time, time.Time) {
	select {
	case <-m.scheduleWake:
		nextSchedule = time.Time{}
	default:
	}
	select {
	case <-m.listenerWake:
		nextCheck = time.Time{}
	default:
	}
	return nextSchedule, nextCheck
}

// dispatchOnce dispatches one stored event, if any, and runs the after-commit
// callbacks of the dispatch. It reports whether an event was dispatched, and
// the error that stopped the claim.
func (m *Module) dispatchOnce(ctx context.Context) (bool, error) {
	dctx, cancel := context.WithTimeout(ctx, dispatchTimeout)
	claimed, found, err := m.store.Dispatch(dctx, m.dispatch)
	cancel()
	m.reportClaim(claimed, found)
	if err != nil {
		m.log.ErrorContext(ctx, "dispatch event", "error", err)
		m.afterCommit = nil
	}
	for _, done := range m.afterCommit {
		done(ctx)
	}
	m.afterCommit = nil
	return found, err
}

// reportClaim records the events queue's claim attempt, and the claim and its
// wait when the attempt returned an event.
func (m *Module) reportClaim(e store.Event, claimed bool) {
	if m.metrics == nil {
		return
	}
	m.metrics.ClaimAttempt(queueEvents)
	if claimed {
		m.metrics.Claimed(queueEvents, time.Since(e.ReceivedAt))
	}
}

// SourceCount reports how many event sources exist for the organisation.
func (m *Module) SourceCount(ctx context.Context) (int, error) {
	sources, err := m.store.Sources(ctx, m.orgID)
	if err != nil {
		return 0, err
	}
	return len(sources), nil
}

// listener is one running source listener: the source as it was when the
// listener started, the cancel that stops it, and done, closed when its
// goroutine has exited.
type listener struct {
	src    store.Source
	cancel context.CancelFunc
	done   chan struct{}
}

// exited reports whether the listener's goroutine has finished.
func (l *listener) exited() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

// checkListeners reconciles the running listeners with the stored sources: it
// stops a listener whose source was deleted or whose connector changed, and
// starts one for each source whose connector listens and has none running yet.
// A stopped listener stays in the map until its goroutine exits, so a changed
// source never gets two listeners at once. It reports when to check again: soon
// after a sources query that failed, and after the fallback otherwise.
func (m *Module) checkListeners(ctx context.Context, wg *sync.WaitGroup, listening map[uuid.UUID]*listener) time.Time {
	lister := m.sourceLister
	if lister == nil {
		lister = m.store
	}
	if lister == nil {
		return time.Now().Add(fallback)
	}
	sources, err := lister.Sources(ctx, m.orgID)
	if err != nil {
		m.log.ErrorContext(ctx, "list sources", "error", err)
		return time.Now().Add(retryDelay)
	}
	byID := make(map[uuid.UUID]store.Source, len(sources))
	for _, src := range sources {
		byID[src.ID] = src
	}
	for id, l := range listening {
		if l.exited() {
			delete(listening, id)
			continue
		}
		if current, ok := byID[id]; !ok || current.Connector != l.src.Connector {
			l.cancel()
		}
	}
	for _, src := range sources {
		if l, ok := listening[src.ID]; ok && !l.exited() {
			continue
		}
		conn, ok := m.connectors.Get(ctx, src.Connector)
		if !ok || !conn.Listens() {
			continue
		}
		lctx, cancel := context.WithCancel(ctx)
		l := &listener{src: src, cancel: cancel, done: make(chan struct{})}
		listening[src.ID] = l
		wg.Go(func() {
			m.listen(lctx, src)
			close(l.done)
			// The stopped listener is replaced by the next check, so wake it
			// rather than leaving the source unlistened until the fallback.
			m.wakeListeners()
		})
	}
	return time.Now().Add(fallback)
}

// listen streams one source's events, storing each batch before its cursor,
// so a restart fetches again anything not yet stored and dedupe drops what
// was. A broken stream is opened again from the stored cursor.
func (m *Module) listen(ctx context.Context, src store.Source) {
	cursor := src.Cursor
	for ctx.Err() == nil {
		conn, ok := m.connectors.Get(ctx, src.Connector)
		var err error
		if !ok {
			err = fmt.Errorf("connector %q isn't running", src.Connector)
		} else {
			err = conn.Listen(ctx, cursor, func(events []connectors.Event, next string) error {
				if err := m.listenBatch(ctx, src, events, next); err != nil {
					return err
				}
				cursor = next
				return nil
			})
		}
		if ctx.Err() != nil {
			return
		}
		m.log.WarnContext(ctx, "listening stopped", "source", src.ID, "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(listenRetry):
		}
	}
}

// listenBatch stores one streamed batch, then moves the source's cursor past it.
func (m *Module) listenBatch(ctx context.Context, src store.Source, events []connectors.Event, next string) error {
	if err := m.storeListened(ctx, src, events); err != nil {
		return err
	}
	return m.store.SetCursor(ctx, m.orgID, src.ID, next)
}

// storeListened stores a batch streamed by a connector listener if the source's
// delivery policy allows it. A listener has no remote sender, so the policy is
// evaluated with an empty address: rules on the source apply, and a rule that
// allows only specific addresses denies every listener. A denied batch is
// dropped without an error, because evaluating it again would return the same
// decision.
func (m *Module) storeListened(ctx context.Context, src store.Source, events []connectors.Event) error {
	adm, _, err := m.admit(ctx, src, "")
	if errors.Is(err, errDeliveryDenied) {
		return nil
	}
	if err != nil {
		return err
	}
	_, _, err = m.save(ctx, adm, events, received(events), arrival{})
	return err
}

// answer settles the approval request an answer event names. An answer that
// can't settle it is logged and done with: the request's own record already
// says why. A channel account no account has linked is told how to link it.
func (m *Module) answer(ctx context.Context, e store.Event) error {
	var a struct {
		RequestID uuid.UUID `json:"request_id"`
		Approved  bool      `json:"approved"`
		By        string    `json:"by"`
		ChatID    string    `json:"chat_id"`
	}
	if err := json.Unmarshal(e.Fields, &a); err != nil {
		m.log.WarnContext(ctx, "unreadable approval answer", "event", e.ID, "error", err)
		return nil
	}
	src, who, ok := m.sender(ctx, e, a.By)
	if !ok {
		return nil
	}
	settled, err := m.answers.Settle(ctx, a.RequestID, who, src.Connector, a.Approved)
	if errors.Is(err, approvals.ErrUnlinked) {
		m.replyUnlinked(ctx, e, src, a.ChatID)
		return nil
	}
	if err != nil {
		return fmt.Errorf("settle approval %s: %w", a.RequestID, err)
	}
	if !settled {
		m.log.InfoContext(ctx, "approval answer changed nothing", "event", e.ID, "request", a.RequestID)
	}
	return nil
}

// settleChange resolves a confirmed change number from change.approved or
// change.rejected back to the pending change-request approval and settles it.
func (m *Module) settleChange(ctx context.Context, e store.Event, approved bool) error {
	if !e.SourceID.Valid || m.reader == nil || m.deliveries == nil || m.answers == nil {
		return nil
	}
	src, err := m.reader.Source(ctx, e.OrgID, e.SourceID.UUID)
	if err != nil {
		m.log.WarnContext(ctx, "change event from an unknown source", "event", e.ID, "source", e.SourceID.UUID, "error", err)
		return nil
	}
	var changeNumber string
	if e.LinkKey.Valid {
		changeNumber = strings.TrimSpace(e.LinkKey.String)
	}
	if changeNumber == "" {
		var f struct {
			Number string `json:"number"`
		}
		if err := json.Unmarshal(e.Fields, &f); err == nil {
			changeNumber = strings.TrimSpace(f.Number)
		}
	}
	if changeNumber == "" {
		m.log.WarnContext(ctx, "change event missing link key or change number", "event", e.ID)
		return nil
	}
	reqID, found, err := m.deliveries.RequestByExternalID(ctx, src.Connector, changeNumber)
	if err != nil {
		return fmt.Errorf("lookup change request %s: %w", changeNumber, err)
	}
	if !found {
		return nil
	}
	settled, err := m.answers.SettleChangeRequest(ctx, reqID, src.Connector, changeNumber, approved)
	if err != nil {
		return fmt.Errorf("settle change request %s: %w", reqID, err)
	}
	if !settled {
		m.log.InfoContext(ctx, "change request decision changed nothing", "event", e.ID, "request", reqID, "change", changeNumber)
	}
	return nil
}

// link binds the channel account that sent a link code to the account that
// issued the code, and tells the sender how it went. A code that doesn't work
// is not retried.
func (m *Module) link(ctx context.Context, e store.Event) error {
	var l struct {
		By     string `json:"by"`
		Code   string `json:"code"`
		Name   string `json:"name"`
		ChatID string `json:"chat_id"`
	}
	if err := json.Unmarshal(e.Fields, &l); err != nil {
		m.log.WarnContext(ctx, "unreadable link request", "event", e.ID, "error", err)
		return nil
	}
	src, who, ok := m.sender(ctx, e, l.By)
	if !ok {
		return nil
	}
	account, err := m.links.CompleteLink(ctx, who.Issuer, who.Subject, l.Name, l.Code)
	switch {
	case errors.Is(err, governance.ErrLinkCode):
		m.reply(e, src, l.ChatID, "That link code didn't work. Start again from your account page in the dashboard.")
	case errors.Is(err, governance.ErrLinkTaken):
		m.reply(e, src, l.ChatID, "That "+src.Connector+" account is already linked to another account.")
	case err != nil:
		return fmt.Errorf("link %s account: %w", src.Connector, err)
	default:
		m.log.InfoContext(ctx, "channel account linked", "event", e.ID, "connector", src.Connector, "account", account.ID)
		m.reply(e, src, l.ChatID, "Linked to "+account.DisplayName+".")
	}
	return nil
}

// sender reads who sent a channel event. The connector comes from the event's
// source, so a connector can only speak for its own accounts: by must name the
// source's connector.
func (m *Module) sender(ctx context.Context, e store.Event, by string) (store.Source, governance.Subject, bool) {
	if !e.SourceID.Valid {
		m.log.WarnContext(ctx, "channel event from no source", "event", e.ID)
		return store.Source{}, governance.Subject{}, false
	}
	src, err := m.reader.Source(ctx, e.OrgID, e.SourceID.UUID)
	if err != nil {
		m.log.WarnContext(ctx, "channel event from an unknown source", "event", e.ID, "source", e.SourceID.UUID, "error", err)
		return store.Source{}, governance.Subject{}, false
	}
	prefix, subject, found := strings.Cut(by, ":")
	if !found || prefix != src.Connector || subject == "" {
		m.log.WarnContext(ctx, "channel event names a sender outside its connector", "event", e.ID, "source", e.SourceID.UUID)
		return store.Source{}, governance.Subject{}, false
	}
	return src, governance.Subject{Issuer: src.Connector, Subject: subject}, true
}

// replyUnlinked tells an unlinked channel account where to link it.
func (m *Module) replyUnlinked(ctx context.Context, e store.Event, src store.Source, chatID string) {
	url, err := m.links.LinkingURL(ctx)
	if err != nil {
		m.log.WarnContext(ctx, "read the linking URL", "event", e.ID, "error", err)
		return
	}
	m.reply(e, src, chatID, "That "+src.Connector+" account isn't linked to an account, so your answer wasn't counted. Link it at "+url+" and answer again.")
}

// reply sends text to the chat an event came from once the dispatch commits,
// so a slow channel never holds the dispatch transaction open. A reply that
// fails is logged and dropped: the event itself is already handled.
func (m *Module) reply(e store.Event, src store.Source, chatID, text string) {
	if chatID == "" {
		return
	}
	m.afterCommit = append(m.afterCommit, func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, replyTimeout)
		defer cancel()
		if err := m.deliveries.Send(ctx, src.Connector, chatID, text, "reply:"+e.ID.String()); err != nil {
			m.log.WarnContext(ctx, "reply to a channel event", "event", e.ID, "error", err)
		}
	})
}

// dispatch links a resolve to the event it resolves and starts no work for
// it. Any other event starts one run per matching trigger, keyed so a retried
// dispatch never starts a second run.
func (m *Module) dispatch(ctx context.Context, tx *sqlx.Tx, e store.Event) (bool, error) {
	if handled, err := m.dispatchBuiltin(ctx, tx, e); handled || err != nil {
		return false, err
	}
	linked, err := store.Link(ctx, tx, e)
	if err != nil || linked {
		return false, err
	}
	alert, err := m.observeAlert(ctx, tx, e)
	if err != nil {
		return false, err
	}
	candidates, err := store.Triggers(ctx, tx, e.OrgID, e.SourceID, e.DeclaredEventType, e.EventTypeID)
	if err != nil {
		return false, err
	}
	triggers, err := m.armedTriggers(ctx, e.OrgID, candidates)
	if err != nil {
		return false, err
	}
	matched, refused := false, false
	for _, t := range triggers {
		outcome, err := m.fire(ctx, tx, e, t, alert)
		if err != nil {
			return false, err
		}
		switch outcome {
		case fired:
			matched = true
		case noRun:
			refused = true
		}
	}
	if !matched && !refused {
		return false, m.noteUnmatched(ctx, tx, e)
	}
	return matched, nil
}

// alertStateFilter is a trigger filter key that matches the state of the
// alert the event opened or resolved, instead of a field of the event.
const alertStateFilter = "alert.state"

// alertStateMatches reports whether the trigger's alert state condition, if it
// has one, holds. A trigger that names a state matches only an event that
// changed an alert into it.
func alertStateMatches(filter map[string]string, alert *alerts.Alert) bool {
	want, ok := filter[alertStateFilter]
	if !ok {
		return true
	}
	return alert != nil && alert.State == want
}

// observeAlert lets the alerts module open or resolve the alert e describes,
// and stops the run that was working an alert when the alert resolves.
func (m *Module) observeAlert(ctx context.Context, tx *sqlx.Tx, e store.Event) (*alerts.Alert, error) {
	if m.alerts == nil || !e.SourceID.Valid {
		return nil, nil
	}
	alert, done, err := m.alerts.Observe(ctx, tx, alerts.Event{
		ID: e.ID, OrgID: e.OrgID, SourceID: e.SourceID.UUID, DeclaredType: e.DeclaredEventType,
		Fields: e.Fields, OccurredAt: e.OccurredAt.Time, Own: e.Own,
	})
	if err != nil {
		return nil, fmt.Errorf("follow alert for event %s: %w", e.ID, err)
	}
	m.afterCommit = append(m.afterCommit, func(context.Context) { done() })
	if alert != nil && alert.State == alerts.StateResolved && alert.RunID != nil {
		// Stopping the run takes its own transaction, so it runs after the
		// dispatch commits rather than holding a second pooled connection
		// inside this one. A failure is logged, not rolled back: the alert
		// resolution is already recorded.
		runID := *alert.RunID
		m.afterCommit = append(m.afterCommit, func(ctx context.Context) {
			err := m.runs.Cancel(governance.WithPrincipal(ctx, governance.WorkloadPrincipal(governance.DefaultOrgID)), e.OrgID, runID)
			if err != nil && !errors.Is(err, runs.ErrEnded) {
				m.log.WarnContext(ctx, "stop the run working the resolved alert", "alert", alert.ID, "run", runID, "error", err)
			}
		})
	}
	return alert, nil
}

// withdraw stops the runs the event's subject started once its source says the
// subject no longer qualifies. The runs are found by the subject key the events
// already carry, so what the issue was is not worked out again here.
func (m *Module) withdraw(ctx context.Context, tx *sqlx.Tx, e store.Event) error {
	if !e.SourceID.Valid || e.SubjectKey == "" {
		// Nothing says what this event is about, so nothing is withdrawn.
		m.log.InfoContext(ctx, "withdrawal ignored: the source's key fields identify no subject", "event", e.ID, "source", e.SourceID.UUID)
		return nil
	}
	stopped, err := store.RunsForSubject(ctx, tx, e.OrgID, e.SourceID.UUID, e.SubjectKey, e.ID)
	if err != nil {
		return err
	}
	if len(stopped) == 0 {
		return nil
	}
	// Stopping a run takes its own transaction, so it runs after the dispatch
	// commits rather than holding a second pooled connection inside this one.
	m.afterCommit = append(m.afterCommit, func(ctx context.Context) {
		for _, runID := range stopped {
			err := m.runs.Cancel(governance.WithPrincipal(ctx, governance.WorkloadPrincipal(governance.DefaultOrgID)), e.OrgID, runID)
			switch {
			case errors.Is(err, runs.ErrEnded):
				// The run had already finished on its own.
			case err != nil:
				m.log.WarnContext(ctx, "stop the run of a withdrawn subject", "event", e.ID, "run", runID, "error", err)
			default:
				m.log.InfoContext(ctx, "withdrew the run of a subject that no longer qualifies", "event", e.ID, "run", runID)
			}
		}
	})
	return nil
}

// finishTask delivers a connector's task.finished event to the waiting run
// whose action idempotency key launched the task.
func (m *Module) finishTask(ctx context.Context, e store.Event) error {
	if !e.SourceID.Valid || m.reader == nil || m.runs == nil {
		return nil
	}
	src, err := m.reader.Source(ctx, e.OrgID, e.SourceID.UUID)
	if err != nil {
		m.log.WarnContext(ctx, "task.finished from an unknown source", "event", e.ID, "source", e.SourceID.UUID, "error", err)
		return nil
	}
	key := ""
	if e.LinkKey.Valid {
		key = strings.TrimSpace(e.LinkKey.String)
	}
	if key == "" {
		var f struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(e.Fields, &f); err == nil {
			key = strings.TrimSpace(f.Key)
		}
	}
	if key == "" {
		m.log.WarnContext(ctx, "task.finished event missing link key", "event", e.ID)
		return nil
	}
	if err := m.runs.SignalTask(ctx, e.OrgID, src.Connector, key, e.Fields); err != nil {
		return fmt.Errorf("signal task %s: %w", key, err)
	}
	return nil
}

func (m *Module) dispatchBuiltin(ctx context.Context, tx *sqlx.Tx, e store.Event) (bool, error) {
	switch e.DeclaredEventType {
	case changeApprovedType:
		return true, m.settleChange(ctx, e, true)
	case changeRejectedType:
		return true, m.settleChange(ctx, e, false)
	case withdrawType:
		return true, m.withdraw(ctx, tx, e)
	case taskFinishedType:
		return true, m.finishTask(ctx, e)
	}
	if e.Own {
		// Archie's own message coming back starts nothing and proposes nothing.
		return true, nil
	}
	switch e.DeclaredEventType {
	case answerType:
		return true, m.answer(ctx, e)
	case linkType:
		if err := m.link(ctx, e); err != nil {
			return true, err
		}
		return true, m.redactHandledLink(ctx, tx, e)
	}
	return false, nil
}

// outcome is the result of evaluating a trigger against an event: notMatched
// (its filter didn't match), noRun (it matched but started no run, and the
// dispatch records why) or fired (a run started).
type outcome int

const (
	notMatched outcome = iota
	noRun
	fired
)

// fire starts the run trigger t asks for when e matches its filter and CEL
// condition, and records the dispatch.
func (m *Module) fire(ctx context.Context, tx *sqlx.Tx, e store.Event, t store.Trigger, alert *alerts.Alert) (outcome, error) {
	var mappingRow *store.Mapping
	if t.MappingID.Valid {
		row, err := store.MappingIn(ctx, tx, e.OrgID, t.MappingID.UUID)
		if err != nil {
			return noRun, err
		}
		mappingRow = &row
	}
	var specs map[string]runs.InputSpec
	if m.runs != nil && len(t.Inputs) > 0 && string(t.Inputs) != "{}" {
		if s, err := m.runs.WorkflowInputs(ctx, e.OrgID, t.WorkflowID); err == nil {
			specs = s
		}
	}
	eval := m.evaluateTrigger(ctx, e, t, mappingRow, alert, specs)
	if !eval.matched {
		if eval.why != nil {
			return noRun, recordNoRun(ctx, tx, e, t, eval.why)
		}
		return notMatched, nil
	}
	if eval.why == nil {
		var runID uuid.UUID
		var err error
		runID, eval.why, err = m.startRun(ctx, e, t, eval.input)
		if err != nil {
			return noRun, err
		}
		if eval.why == nil {
			return fired, m.recordStarted(ctx, tx, e, t, runID, eval.mapped, alert)
		}
	}
	return noRun, recordNoRun(ctx, tx, e, t, eval.why)
}

type triggerEvalResult struct {
	matched      bool
	input        jsontext.Value
	mappedInputs map[string]any
	mapped       bool
	why          *noRunReason
}

// evaluateTrigger checks filter and CEL `when`, resolves any mapping and CEL
// workflow `inputs`, and returns either the encoded run input or why no run
// could start. Used by both live dispatch and dry-run preview.
func (m *Module) evaluateTrigger(ctx context.Context, e store.Event, t store.Trigger, mappingRow *store.Mapping, alert *alerts.Alert, specs map[string]runs.InputSpec) triggerEvalResult {
	if why, ok := matchTriggerFilter(e, t, alert); why != nil || !ok {
		return triggerEvalResult{why: why}
	}
	mappingFields, mappedValues, mappingFailures, why := resolveTriggerMapping(mappingRow, e.Body)
	if why != nil {
		return triggerEvalResult{matched: true, why: why}
	}
	env := expr.NewEnv(mappingFields...)
	celCtx := celContextFor(e, mappedValues, alert)
	matched, why := m.evalTriggerCondition(ctx, env, celCtx, e, t, mappingRow, mappingFailures)
	if !matched {
		return triggerEvalResult{matched: false, why: why}
	}
	if why != nil {
		return triggerEvalResult{matched: true, why: why}
	}
	if len(mappingFailures) > 0 {
		return triggerEvalResult{matched: true, why: &noRunReason{outcome: store.OutcomeFailed, Code: reasonMappingMismatch, Mapping: mappingRow.Name, Failures: mappingFailures}}
	}
	extra, why := evalTriggerInputs(env, celCtx, t.Inputs, specs)
	if why != nil {
		return triggerEvalResult{matched: true, why: why}
	}
	var mappedForInput map[string]any
	mapped := false
	if mappingRow != nil {
		mappedForInput = mappedValues
		mapped = true
	}
	return triggerEvalResult{
		matched:      true,
		input:        runInputWith(e, mappedForInput, extra),
		mappedInputs: extra,
		mapped:       mapped,
	}
}

func matchTriggerFilter(e store.Event, t store.Trigger, alert *alerts.Alert) (*noRunReason, bool) {
	var filter map[string]string
	if len(t.Filter) > 0 {
		if err := json.Unmarshal(t.Filter, &filter); err != nil {
			return &noRunReason{outcome: store.OutcomeFailed, Code: reasonConditionError, Detail: fmt.Sprintf("trigger %s filter: %v", t.ID, err)}, false
		}
	}
	if !alertStateMatches(filter, alert) {
		return nil, false
	}
	delete(filter, alertStateFilter)
	return nil, match.Fields(e.Fields, filter)
}

func resolveTriggerMapping(mappingRow *store.Mapping, body []byte) ([]mapping.Field, map[string]any, []mapping.Failure, *noRunReason) {
	if mappingRow == nil {
		return nil, nil, nil, nil
	}
	var fields []mapping.Field
	if err := json.Unmarshal(mappingRow.Fields, &fields); err != nil {
		return nil, nil, nil, &noRunReason{outcome: store.OutcomeFailed, Code: reasonMappingMismatch, Mapping: mappingRow.Name, Detail: err.Error()}
	}
	values, failures := mapping.Resolve(fields, body)
	return fields, values, failures, nil
}

func (m *Module) evalTriggerCondition(ctx context.Context, env *expr.Env, celCtx expr.Context, e store.Event, t store.Trigger, mappingRow *store.Mapping, failures []mapping.Failure) (bool, *noRunReason) {
	if strings.TrimSpace(t.When) == "" {
		return true, nil
	}
	prg, err := env.CompileCondition(t.When)
	if err != nil {
		return true, &noRunReason{outcome: store.OutcomeFailed, Code: reasonConditionError, Detail: err.Error()}
	}
	ok, err := env.EvalBool(prg, celCtx)
	if err == nil {
		return ok, nil
	}
	if len(failures) > 0 && mappingRow != nil {
		return true, &noRunReason{outcome: store.OutcomeFailed, Code: reasonMappingMismatch, Mapping: mappingRow.Name, Failures: failures}
	}
	if m != nil && m.log != nil {
		m.log.WarnContext(ctx, "trigger condition evaluation failed", "trigger", t.ID, "event", e.ID, "error", err)
	}
	return false, nil
}

func evalTriggerInputs(env *expr.Env, celCtx expr.Context, raw jsontext.Value, specs map[string]runs.InputSpec) (map[string]any, *noRunReason) {
	var inputExprs map[string]string
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &inputExprs); err != nil {
			return nil, &noRunReason{outcome: store.OutcomeFailed, Code: reasonInputMappingFailed, Detail: err.Error()}
		}
	}
	if len(inputExprs) == 0 {
		return nil, nil
	}
	extra := make(map[string]any, len(inputExprs))
	for _, name := range slices.Sorted(maps.Keys(inputExprs)) {
		val, err := evalOneTriggerInput(env, celCtx, name, inputExprs[name], specs)
		if err != nil {
			return nil, &noRunReason{outcome: store.OutcomeFailed, Code: reasonInputMappingFailed, Detail: err.Error()}
		}
		extra[name] = val
	}
	return extra, nil
}

func evalOneTriggerInput(env *expr.Env, celCtx expr.Context, name, rawExpr string, specs map[string]runs.InputSpec) (any, error) {
	wantType := ""
	if spec, ok := specs[name]; ok {
		wantType = spec.Type
	}
	prg, err := env.CompileInput(rawExpr, wantType)
	if err != nil {
		return nil, fmt.Errorf("input %q: %w", name, err)
	}
	val, err := env.Eval(prg, celCtx)
	if err != nil {
		return nil, fmt.Errorf("input %q: %w", name, err)
	}
	if !expr.ValueFitsWorkflowType(val, wantType) {
		return nil, fmt.Errorf("input %q value does not match workflow type %s", name, wantType)
	}
	return val, nil
}

func celContextFor(e store.Event, mappedValues map[string]any, alert *alerts.Alert) expr.Context {
	eventDoc := map[string]any{
		"id":                  e.ID.String(),
		"source_id":           "",
		"declared_event_type": e.DeclaredEventType,
		"fields":              expr.DecodeJSONMap(e.Fields),
		"payload":             expr.DecodeJSONMap(e.Body),
		"received_at":         e.ReceivedAt,
	}
	if e.SourceID.Valid {
		eventDoc["source_id"] = e.SourceID.UUID.String()
	}
	if e.OccurredAt.Valid {
		eventDoc["occurred_at"] = e.OccurredAt.Time
	}
	if e.EventTypeID.Valid {
		eventDoc["event_type_id"] = e.EventTypeID.UUID.String()
	}
	var alertDoc map[string]any
	if alert != nil {
		alertDoc = map[string]any{
			"id":    alert.ID.String(),
			"state": alert.State,
		}
	}
	norm := expr.NormalizeForCEL(mappedValues)
	return expr.Context{
		Event:  eventDoc,
		Mapped: norm,
		Alert:  alertDoc,
		Values: norm,
	}
}

// recordStarted records the run trigger t started for e, and counts the match
// against the trigger's mapping when one was applied.
func (m *Module) recordStarted(ctx context.Context, tx *sqlx.Tx, e store.Event, t store.Trigger, runID uuid.UUID, mapped bool, alert *alerts.Alert) error {
	if alert != nil {
		if err := m.alerts.AttachRun(ctx, tx, *alert, runID); err != nil {
			return err
		}
	}
	if mapped {
		if err := store.CountMatch(ctx, tx, t.MappingID.UUID); err != nil {
			return err
		}
	}
	if err := store.RecordDispatch(ctx, tx, e.ID, t.ID, runID); err != nil {
		return err
	}
	m.runsThisPass++
	m.log.InfoContext(ctx, "trigger started run", "event", e.ID, "trigger", t.ID, "run", runID)
	return nil
}

// recordNoRun stores why trigger t matched e but started no run.
func recordNoRun(ctx context.Context, tx *sqlx.Tx, e store.Event, t store.Trigger, why *noRunReason) error {
	reason, err := json.Marshal(why)
	if err != nil {
		return fmt.Errorf("encode no-run reason: %w", err)
	}
	return store.RecordNoRun(ctx, tx, e.ID, t.ID, why.outcome, reason)
}

// noteUnmatched files an event no trigger took into a group for review.
func (m *Module) noteUnmatched(ctx context.Context, tx *sqlx.Tx, e store.Event) error {
	created, err := store.NoteUnmatched(ctx, tx, e)
	if err != nil {
		return err
	}
	if created {
		m.log.InfoContext(ctx, "unmatched events started a group", "source", e.SourceID.UUID, "declared_event_type", e.DeclaredEventType)
	}
	return nil
}

// startRun starts the run trigger t asks for, as the workload principal, so
// the start is decided by the same policy chain as any other caller. A policy
// refusal or a disabled workflow is final: it returns the reason no run started
// and no error. A policy chain that can't decide returns an error instead,
// which rolls the dispatch back so the event stays queued and is dispatched
// again.
func (m *Module) startRun(ctx context.Context, e store.Event, t store.Trigger, input jsontext.Value) (uuid.UUID, *noRunReason, error) {
	ctx = governance.WithPrincipal(ctx, governance.WorkloadPrincipal(governance.DefaultOrgID))
	var deadline *time.Time
	if t.WithinSeconds.Valid && t.WithinSeconds.Int64 > 0 {
		anchor := e.ReceivedAt
		if e.OccurredAt.Valid && !e.OccurredAt.Time.IsZero() {
			anchor = e.OccurredAt.Time
		}
		if anchor.IsZero() {
			anchor = time.Now().UTC()
		}
		d := anchor.Add(time.Duration(t.WithinSeconds.Int64) * time.Second).UTC()
		deadline = &d
	}
	runID, err := m.runs.Start(ctx, runs.StartRequest{
		OrgID: e.OrgID, WorkflowID: t.WorkflowID, Key: e.ID.String() + ":" + t.ID.String(), Input: input, DeadlineAt: deadline,
	})
	if errors.Is(err, governance.ErrDenied) {
		m.log.WarnContext(ctx, "trigger not permitted to start its workflow", "event", e.ID, "trigger", t.ID, "error", err)
		return uuid.Nil, &noRunReason{outcome: store.OutcomeDenied, Code: reasonAccessDenied, WorkflowID: t.WorkflowID, Workflow: m.workflowName(ctx, t.WorkflowID), Detail: err.Error()}, nil
	}
	if errors.Is(err, runs.ErrDisabled) {
		m.log.InfoContext(ctx, "trigger started no run: the workflow is disabled", "event", e.ID, "trigger", t.ID, "workflow", t.WorkflowID)
		return uuid.Nil, &noRunReason{outcome: store.OutcomeDisabled, Code: reasonWorkflowDisabled, WorkflowID: t.WorkflowID, Workflow: m.workflowName(ctx, t.WorkflowID)}, nil
	}
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("start run for trigger %s: %w", t.ID, err)
	}
	return runID, nil, nil
}

// Origin returns the event and trigger that started a run.
func (m *Module) Origin(ctx context.Context, runID uuid.UUID) (runs.Origin, bool, error) {
	o, ok, err := m.store.OriginOf(ctx, m.orgID, runID)
	if err != nil || !ok {
		return runs.Origin{}, ok, err
	}
	trigger := o.Trigger
	if trigger == "" && o.TriggerID.Valid {
		trigger = m.triggerName(ctx, o.TriggerID.UUID)
	}
	return runs.Origin{
		EventID: o.EventID, SourceID: o.SourceID.UUID, Source: o.Source, DeclaredEventType: o.DeclaredEventType, Fields: o.Fields,
		ReceivedAt: o.ReceivedAt, TriggerID: o.TriggerID.UUID, Trigger: trigger, Filter: o.Filter,
	}, true, nil
}

func runInput(e store.Event) jsontext.Value {
	return runInputWith(e, nil, nil)
}

// runInputWith is the run input for e, with mapped payload values under
// "mapped" and any trigger-mapped workflow inputs merged at the top level.
func runInputWith(e store.Event, mapped, extra map[string]any) jsontext.Value {
	doc := map[string]any{"event": map[string]any{
		"id": e.ID, "source_id": e.SourceID.UUID, "declared_event_type": e.DeclaredEventType, "fields": e.Fields, "occurred_at": e.OccurredAt.Time,
	}}
	if mapped != nil {
		doc["mapped"] = mapped
	}
	maps.Copy(doc, extra)
	input, err := json.Marshal(doc)
	if err != nil {
		return jsontext.Value("null")
	}
	return input
}

// Codes for why a trigger that matched an event started no run.
const (
	reasonMappingMismatch    = "mapping_mismatch"
	reasonConditionError     = "condition_error"
	reasonInputMappingFailed = "input_mapping_failed"
	reasonAccessDenied       = "access_denied"
	reasonWorkflowDisabled   = "workflow_disabled"
)

// noRunReason explains why a trigger matched an event but started no run. It
// is stored as the dispatch's reason and shown on the capture and the trigger.
type noRunReason struct {
	// outcome is the dispatch outcome stored with this reason.
	outcome string

	Code     string            `json:"code"`
	Mapping  string            `json:"mapping,omitempty"`
	Failures []mapping.Failure `json:"failures,omitempty"`
	// WorkflowID is the workflow the trigger starts, and Workflow its name
	// when the dispatch was refused.
	WorkflowID uuid.UUID `json:"workflow_id,omitzero"`
	Workflow   string    `json:"workflow,omitempty"`
	Detail     string    `json:"detail,omitempty"`
}

// workflowName returns the name of a workflow, or its id when the name can't
// be read.
func (m *Module) workflowName(ctx context.Context, id uuid.UUID) string {
	name, err := m.runs.WorkflowName(ctx, m.orgID, id)
	if err != nil {
		return id.String()
	}
	return name
}

// applyMapping applies the mapping row to the event's payload.
func applyMapping(e store.Event, row store.Mapping) (input jsontext.Value, mapped bool, failure *noRunReason, err error) {
	res := (&Module{}).evaluateTrigger(context.Background(), e, store.Trigger{MappingID: uuid.NullUUID{UUID: row.ID, Valid: true}}, &row, nil, nil)
	return res.input, res.mapped, res.why, nil
}

func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// received renders a batch a listening connector streamed, so the stored body
// is what reached the run rather than only the fields parsed from it.
func received(events []connectors.Event) []byte {
	body, err := json.Marshal(events)
	if err != nil {
		return nil
	}
	return body
}
