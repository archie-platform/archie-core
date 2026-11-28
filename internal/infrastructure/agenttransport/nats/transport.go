// Package nats implements the agent worker's broker and RPC boundaries over NATS.
// Raw NATS SDK types and wire encoding stay in this infrastructure package.
package nats

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	natsio "github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/archie-platform/archie-core/internal/agentexec"
	"github.com/archie-platform/archie-core/internal/domain/workflow"
	"github.com/archie-platform/archie-core/internal/domain/workflow/task"
	"github.com/archie-platform/archie-core/internal/events"
	"github.com/archie-platform/archie-core/internal/forgerpc"
	eventbus "github.com/archie-platform/archie-core/internal/infrastructure/eventbus/nats"
	"github.com/archie-platform/archie-core/internal/infrastructure/staterpc"
	"github.com/archie-platform/archie-core/internal/messagerpc"
	"github.com/archie-platform/archie-core/internal/natsrpc"
	"github.com/archie-platform/archie-core/internal/taskrun"
	"github.com/archie-platform/archie-core/internal/worktreerpc"
)

// Config contains the broker endpoint and credential for the worker transport,
// plus the State Store gRPC target. StateStoreURL is required: the agent is
// fully on gRPC for its store calls, and the legacy NATS storerpc path is
// deleted
type Config struct {
	URL string
	// The worker logs in as TaskID with StateStoreToken, its run credential,
	// which reaches only its own task's subjects.
	TaskID int64

	StateStoreURL   string
	StateStoreToken string
	// StateStoreCA is the PEM CA the State Store's certificate chains to.
	// Empty dials plaintext, which only a loopback target allows.
	StateStoreCA []byte
}

const (
	taskSubscriptionFlushTimeout = 5 * time.Second
)

type sdkSubscription interface {
	Unsubscribe() error
}

// Transport owns the worker's core-NATS connection. Full-task handoff, RPC,
// logs, and events are all request/reply or fire-and-forget core subjects; the
// worker has no JetStream consumer.
type Transport struct {
	conn *natsio.Conn
	// stopTracing flushes the container's spans; Close runs it before the
	// connection goes.
	tracingOnce sync.Once
	stopTracing func()
	// state is the State Store client; closeState closes its connection.
	state      *staterpc.Client
	closeState func()

	subscribe func(string, natsio.MsgHandler) (sdkSubscription, error)
	flush     func(time.Duration) error
}

// Connect opens the worker's NATS connection and its State Store connection.
func Connect(ctx context.Context, config Config, log *slog.Logger) (*Transport, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	options := []natsio.Option{natsio.Name("archie-agent")}
	if config.StateStoreToken != "" {
		options = append(options,
			natsio.UserInfo(fmt.Sprintf("%s%d", eventbus.TaskUserPrefix, config.TaskID), config.StateStoreToken),
			natsio.CustomInboxPrefix(eventbus.TaskInboxPrefix(config.TaskID)))
	}
	conn, err := natsio.Connect(config.URL, options...)
	if err != nil {
		return nil, fmt.Errorf("connect core NATS: %w", err)
	}
	if err := ctx.Err(); err != nil {
		conn.Close()
		return nil, err
	}
	log.InfoContext(ctx, "worker transport connected", "url", conn.ConnectedUrl())

	// The agent is fully on gRPC for its store calls; the legacy NATS storerpc
	// path is deleted. A missing StateStoreURL fails fast rather than letting
	// Store() hand back a client over a nil connection.
	if config.StateStoreURL == "" {
		conn.Close()
		return nil, fmt.Errorf("state store target is required: archie-agent no longer supports the legacy NATS storerpc path (docs/prds/state-store-contract.md §12 step 4)")
	}
	state, closeState, err := staterpc.DialTask(config.StateStoreURL, config.StateStoreCA, config.StateStoreToken)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("connect state store: %w", err)
	}
	log.InfoContext(ctx, "worker state store transport connected", "url", config.StateStoreURL)

	return &Transport{
		conn:       conn,
		state:      state,
		closeState: closeState,
		subscribe: func(subject string, handler natsio.MsgHandler) (sdkSubscription, error) {
			return conn.Subscribe(subject, handler)
		},
		flush: conn.FlushTimeout,
	}, nil
}

// Close releases all broker resources.
func (t *Transport) Close() {
	if t.stopTracing != nil {
		t.stopTracing()
	}
	t.conn.Close()
	if t.closeState != nil {
		t.closeState()
	}
}

// LogPublisher returns the narrow fire-and-forget capability used by system logs.
func (t *Transport) LogPublisher() agentexec.LogPublisher { return t.conn }

// EventPublisher returns the narrow fire-and-forget capability used to ship
// a task's workflow events (stage progress, outcome, parking) back to the
// daemon over NATS.
func (t *Transport) EventPublisher() agentexec.EventPublisher { return t.conn }

// RemoteTrees is the proxied half of workflow.Trees.
type RemoteTrees interface {
	Push(ctx context.Context) error
	workflow.BaselineLedger
}

// Forger constructs the identity-scoped forge RPC client.
func (t *Transport) Forger(identity, credential string, timeout time.Duration) workflow.Forger {
	return &forgerpc.Client{Conn: t.conn, Timeout: timeout, Identity: identity, Credential: credential}
}

// Messenger constructs the identity-scoped message.send RPC client.
func (t *Transport) Messenger(identity, credential string, timeout time.Duration) workflow.Messenger {
	return &messagerpc.Client{Conn: t.conn, Timeout: timeout, Identity: identity, Credential: credential}
}

// Store returns the State Store client, bounding each call by timeout when
// ctx has no deadline.
func (t *Transport) Store(timeout time.Duration) workflow.Store {
	return deadlineStore{Store: t.state, timeout: timeout}
}

// Calls constructs the workflow.call RPC client over the same long-lived
// State Store client, bounded by timeout the
// same way Store() is.
func (t *Transport) Calls(timeout time.Duration) task.Caller {
	return deadlineCaller{Caller: t.state, timeout: timeout}
}

// deadlineCaller applies a default per-call timeout to task.Caller calls
// whose context carries no deadline of its own, matching deadlineStore.
type deadlineCaller struct {
	task.Caller
	timeout time.Duration
}

func (d deadlineCaller) withDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok || d.timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d.timeout)
}

func (d deadlineCaller) StartCall(ctx context.Context, callerTaskID int64, callKey, wf string, inputs map[string]any) (*task.Task, error) {
	ctx, cancel := d.withDeadline(ctx)
	defer cancel()
	return d.Caller.StartCall(ctx, callerTaskID, callKey, wf, inputs)
}

func (d deadlineCaller) Handoff(ctx context.Context, fromTaskID int64, wf, detail string) (*task.Task, error) {
	ctx, cancel := d.withDeadline(ctx)
	defer cancel()
	return d.Caller.Handoff(ctx, fromTaskID, wf, detail)
}

func (d deadlineCaller) CallStatus(ctx context.Context, callerTaskID, callTaskID int64) (string, string, map[string]any, error) {
	ctx, cancel := d.withDeadline(ctx)
	defer cancel()
	return d.Caller.CallStatus(ctx, callerTaskID, callTaskID)
}

// deadlineStore applies a default per-call timeout to workflow.Store calls
// whose context carries no deadline of its own, matching storerpc.Client's
// Timeout field semantics for the gRPC path.
type deadlineStore struct {
	workflow.Store
	timeout time.Duration
}

func (d deadlineStore) withDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok || d.timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d.timeout)
}

func (d deadlineStore) Update(ctx context.Context, t *workflow.Task) error {
	ctx, cancel := d.withDeadline(ctx)
	defer cancel()
	return d.Store.Update(ctx, t)
}

func (d deadlineStore) Transition(ctx context.Context, taskID int64, from, to, detail string) error {
	ctx, cancel := d.withDeadline(ctx)
	defer cancel()
	return d.Store.Transition(ctx, taskID, from, to, detail)
}

func (d deadlineStore) ParkTask(ctx context.Context, taskID int64, from, detail, class, blocker string) error {
	ctx, cancel := d.withDeadline(ctx)
	defer cancel()
	return d.Store.ParkTask(ctx, taskID, from, detail, class, blocker)
}

func (d deadlineStore) InsertEvent(ctx context.Context, e events.Event) (int64, error) {
	ctx, cancel := d.withDeadline(ctx)
	defer cancel()
	return d.Store.InsertEvent(ctx, e)
}

func (d deadlineStore) StartStep(ctx context.Context, s task.StepStart) (int64, events.Event, error) {
	ctx, cancel := d.withDeadline(ctx)
	defer cancel()
	return d.Store.StartStep(ctx, s)
}

func (d deadlineStore) FinishStep(ctx context.Context, s task.StepFinish) (events.Event, error) {
	ctx, cancel := d.withDeadline(ctx)
	defer cancel()
	return d.Store.FinishStep(ctx, s)
}

// Trees constructs the identity-scoped worktree RPC client.
func (t *Transport) Trees(identity, grant string, timeout time.Duration) RemoteTrees {
	return &worktreerpc.Client{Conn: t.conn, Timeout: timeout, Identity: identity, Grant: grant}
}

// TaskHandler executes one decoded full-task request.
type TaskHandler func(context.Context, taskrun.Request) (*taskrun.Response, error)

// Subscription is a taskrun subscription owned by the worker lifecycle.
type Subscription interface {
	Close() error
}

type subscription struct{ sub sdkSubscription }

func (s subscription) Close() error { return s.sub.Unsubscribe() }

const (
	taskRunSubjectPrefix = "archie.taskrun."
)

// SubjectForTask returns the canonical core-NATS subject for one full-task handoff.
func SubjectForTask(taskID int64) string {
	return fmt.Sprintf("%s%d", taskRunSubjectPrefix, taskID)
}

func taskIDFromSubject(subject string) (int64, error) {
	value, ok := strings.CutPrefix(subject, taskRunSubjectPrefix)
	if !ok || value == "" {
		return 0, fmt.Errorf("invalid taskrun subject %q", subject)
	}
	taskID, err := strconv.ParseInt(value, 10, 64)
	if err != nil || taskID <= 0 || SubjectForTask(taskID) != subject {
		return 0, fmt.Errorf("invalid taskrun subject %q", subject)
	}
	return taskID, nil
}

// SubscribeTasks serves the one task named by the worker's mandatory boot
// metadata. Wire decoding, task correlation, and inbox replies remain here.
func (t *Transport) SubscribeTasks(ctx context.Context, taskID int64, handler TaskHandler, log *slog.Logger) (Subscription, error) {
	callback := func(msg *natsio.Msg) { t.handleTask(ctx, msg, taskID, handler, log) }
	subscribe := t.subscribe
	if subscribe == nil {
		subscribe = func(subject string, handler natsio.MsgHandler) (sdkSubscription, error) {
			return t.conn.Subscribe(subject, handler)
		}
	}
	flush := t.flush
	if flush == nil {
		flush = t.conn.FlushTimeout
	}

	log.InfoContext(ctx, "taskrun: dedicated per-task subscription", "task", taskID)
	sub, err := subscribe(SubjectForTask(taskID), callback)
	if err != nil {
		return nil, err
	}
	if err := flush(taskSubscriptionFlushTimeout); err != nil {
		if cleanupErr := sub.Unsubscribe(); cleanupErr != nil {
			log.WarnContext(ctx, "task subscription cleanup failed after flush failure", "err", cleanupErr)
		}
		return nil, fmt.Errorf("flush task subscription: %w", err)
	}
	return subscription{sub: sub}, nil
}

func (t *Transport) handleTask(
	ctx context.Context,
	msg *natsio.Msg,
	bootTaskID int64,
	handler TaskHandler,
	log *slog.Logger,
) {
	var request taskrun.Request
	if err := json.Unmarshal(msg.Data, &request); err != nil {
		log.ErrorContext(ctx, "taskrun decode failed", "err", err)
		t.respondTask(ctx, msg, nil, fmt.Errorf("decode taskrun request: %w", err), log)
		return
	}
	if err := validateTaskRequest(msg.Subject, request, bootTaskID); err != nil {
		log.ErrorContext(ctx, "taskrun validation failed", "subject", msg.Subject, "err", err)
		t.respondTask(ctx, msg, nil, fmt.Errorf("validate taskrun request: %w", err), log)
		return
	}
	t.startTracing(ctx, request, log)
	ctx = otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier(request.Trace))
	ctx, span := natsrpc.StartServer(ctx, msg)
	defer span.End()
	response, err := handler(ctx, request)
	t.respondTask(ctx, msg, response, err, log)
}

func validateTaskRequest(subject string, request taskrun.Request, bootTaskID int64) error {
	subjectTaskID, err := taskIDFromSubject(subject)
	if err != nil {
		return err
	}
	if err := request.Validate(); err != nil {
		return err
	}
	if request.Task.ID != subjectTaskID {
		return fmt.Errorf("task ID %d does not match subject task ID %d", request.Task.ID, subjectTaskID)
	}
	if subjectTaskID != bootTaskID {
		return fmt.Errorf("task ID %d does not match boot task ID %d", subjectTaskID, bootTaskID)
	}
	return nil
}

func (*Transport) respondTask(ctx context.Context, msg *natsio.Msg, response *taskrun.Response, runErr error, log *slog.Logger) {
	if response == nil {
		response = &taskrun.Response{}
	}
	if runErr != nil {
		response.Error = runErr.Error()
	}
	data, err := json.Marshal(response)
	if err != nil {
		log.ErrorContext(ctx, "taskrun encode response failed", "err", err)
		return
	}
	if err := msg.RespondMsg(&natsio.Msg{Data: data}); err != nil {
		log.ErrorContext(ctx, "taskrun respond failed", "err", err)
	}
}
