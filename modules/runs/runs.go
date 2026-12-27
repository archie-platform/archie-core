// Package runs is Archie's durable run engine. A run executes a stored
// workflow document step by step; each step's result is saved before the next starts,
// so after a crash the run replays from saved results without repeating a
// finished step. Every write is fenced by the worker's lease.
package runs

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/internal/platform/hub"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// StartRequest specifies the workflow and organisation for a new run.
// A non-empty Key makes the start idempotent within the organisation.
type StartRequest struct {
	OrgID      string
	WorkflowID uuid.UUID
	Key        string
	Input      jsontext.Value
	DeadlineAt *time.Time
}

// Options tune the engine. Zero values take the defaults.
type Options struct {
	Owner string
	// Workers is the boot default for how many runs execute at once. The
	// operator's stored setting overrides it, and MaxRunConcurrency is the
	// ceiling.
	Workers      int
	LeaseTTL     time.Duration
	PollInterval time.Duration
	// Metrics is where the runs queue and the runs executing here are reported.
	// With none the engine reports nothing.
	Metrics Metrics
}

// Metrics is where the engine reports its queue and the runs it executes.
type Metrics interface {
	// ClaimAttempt records a claim query on queue, whether or not it returned a run.
	ClaimAttempt(queue string)
	// Claimed records a claim on queue that returned a run that waited for it.
	Claimed(queue string, waited time.Duration)
	// UseQueueDepth makes queue's depth readable by read at scrape time.
	UseQueueDepth(queue string, read func(ctx context.Context) (claimable int, oldest time.Duration, err error))
	// UseRunsWorkers makes the number of workers that claim runs readable at scrape time.
	UseRunsWorkers(read func() int)
	// RunStarted records a run this process has begun executing.
	RunStarted()
	// RunFinished records that a run this process executed has ended.
	RunFinished()
}

// workerStore is what a worker needs from storage; every write is fenced.
type workerStore interface {
	Claim(ctx context.Context, owner string, token uuid.UUID, ttl time.Duration) (store.Run, bool, error)
	RenewLease(ctx context.Context, id, token uuid.UUID, ttl time.Duration) (bool, error)
	Steps(ctx context.Context, id uuid.UUID) ([]store.Step, error)
	RecordStep(ctx context.Context, token uuid.UUID, step store.Step) error
	Suspend(ctx context.Context, id, token uuid.UUID, wakeAt *time.Time, waitingFor string) error
	Finish(ctx context.Context, id, token uuid.UUID, ended store.Ended) error
	Signalled(ctx context.Context, id uuid.UUID, key string) (jsontext.Value, bool, error)
	CancelRequested(ctx context.Context, id uuid.UUID) (bool, error)
}

// runWork is everything a running workflow needs from storage.
type runWork interface {
	workerStore
	runStarter
}

// canceller is what Cancel needs from storage: it stops a run and the runs it
// called, and records who asked. It is db except in tests.
type canceller interface {
	Cancel(ctx context.Context, orgID string, id uuid.UUID, by string) error
}

// runStarter is what a step that starts another run needs from storage.
type runStarter interface {
	workflowFinder
	StartFor(ctx context.Context, token, parent uuid.UUID, n store.NewRun) (uuid.UUID, error)
}

// Engine starts, executes and resumes runs.
type Engine struct {
	db *store.Store
	wf *workflowStore
	// defs is the stored workflows; it is wf except in tests.
	defs definitions
	// queue starts runs; it is wf except in tests.
	queue runQueue
	// cancel stops a run and writes its trail entry; it is db except in tests.
	cancel canceller
	work   runWork
	log    *slog.Logger
	opts   Options
	mu     sync.RWMutex
	deps   *Deps
	// conc is where the operator's limit on concurrent runs is read from; it is
	// nil until UseConcurrency.
	conc RunConcurrencySettings
	// gate admits runs up to that limit.
	gate *gate
	// referrers finds the triggers that name a workflow.
	referrers Referrers
	// claimFailure is the last failed attempt to claim a run, cleared by the
	// next attempt that succeeds.
	claimFailure atomic.Pointer[claimFailure]
	// load turns a claimed run into the code that executes it.
	load func(ctx context.Context, run store.Run) (Workflow, error)
	// wake parks idle workers until a run is claimable, and re-arms the sweep
	// when a run parks until a time.
	wake *wake
}

// New returns an engine on db. Call UseArtefacts before using workflow storage.
func New(db *sqlx.DB, log *slog.Logger, opts Options) *Engine {
	s := store.New(db)
	wf := newWorkflowStore(s, nil)
	e := newEngine(s, wf, log, opts)
	e.wf = wf
	e.defs = wf
	e.queue = wf
	if opts.Metrics != nil {
		opts.Metrics.UseQueueDepth(queueRuns, s.QueueDepth)
		opts.Metrics.UseRunsWorkers(func() int { return e.gate.current() })
	}
	return e
}

// UseArtefacts attaches the shared artefacts store that holds workflow
// identities, versions and drafts.
func (e *Engine) UseArtefacts(a *artefacts.Store) {
	if e.wf == nil {
		e.wf = newWorkflowStore(e.db, a)
		e.defs = e.wf
		e.queue = e.wf
		if e.work == nil {
			e.work = e.wf
		}
		return
	}
	e.wf.art = a
}

// UseLive publishes a note on the hub whenever a run moves, so a mounted view
// re-reads instead of polling. Call it before Work.
func (e *Engine) UseLive(h *hub.Hub) {
	if h == nil {
		return
	}
	e.db.UseChange(func() { h.Publish(hub.Note{Topic: hub.WorkTopic}) })
}

// UseConcurrency lets an operator change how many runs execute at once. The
// engine re-reads the limit every poll interval, so a change applies without a
// restart and a lowered limit lets the runs in flight finish. Call it before
// Work.
func (e *Engine) UseConcurrency(s RunConcurrencySettings) {
	e.conc = s
}

// Recorder writes an audit event inside the transaction of the change it
// records.
type Recorder interface {
	RecordTx(ctx context.Context, tx sqlx.ExecerContext, e audit.Event) (func(), error)
}

// UseAudit records every workflow, draft and run change an operator or an
// agent makes through r, in the transaction that makes it.
func (e *Engine) UseAudit(r Recorder) {
	if e.db != nil {
		e.db.UseAudit(r)
	}
}

func newEngine(db *store.Store, work runWork, log *slog.Logger, opts Options) *Engine {
	if opts.Workers <= 0 {
		opts.Workers = 4
	}
	if opts.Workers > MaxRunConcurrency {
		opts.Workers = MaxRunConcurrency
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = 30 * time.Second
	}
	if opts.PollInterval <= 0 {
		// The wait between sweeps and between re-reads of the operator's limit.
		// Workers park on the store's wake, so this is not a claim interval.
		opts.PollInterval = idleFallback
	}
	if opts.Owner == "" {
		opts.Owner = "archie"
	}
	wf := newWorkflowStore(db, nil)
	e := &Engine{db: db, wf: wf, defs: wf, queue: wf, cancel: db, work: work, gate: newGate(opts.Workers), log: log, opts: opts, wake: newWake()}
	e.load = e.loadDocument
	// The store tells the engine after the commit of every write that makes a
	// run claimable, and after a run parks until a time. A test engine has no
	// store.
	if db != nil {
		db.UseWake(e.wake.poke, e.wake.reschedule)
	}
	return e
}

// Use gives the engine what a document's steps need. It must be called before
// Work, and is separate from New because the modules those steps use are built
// with the engine.
func (e *Engine) Use(d Deps) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.deps = &d
}

func (e *Engine) steps() (Deps, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.deps == nil {
		return Deps{}, errNoDeps
	}
	return *e.deps, nil
}

// Install stores body as the next version of the workflow called name,
// creating the workflow when none has the name, unless body is what the latest
// version already is. It returns the workflow's id and the version in force. A
// body that doesn't validate is stored as nothing.
func (e *Engine) Install(ctx context.Context, orgID, name, body, by string) (uuid.UUID, int, error) {
	return e.InstallWithMeta(ctx, orgID, name, body, by, WorkflowMeta{Owner: by, Purpose: "Workflow " + name})
}

// InstallWithMeta installs a workflow with explicit artefact metadata (owner,
// purpose, approval).
func (e *Engine) InstallWithMeta(ctx context.Context, orgID, name, body, by string, meta WorkflowMeta) (uuid.UUID, int, error) {
	id, err := e.WorkflowNamed(ctx, orgID, name)
	if errors.Is(err, ErrNoWorkflow) {
		id, err = e.CreateWithMeta(ctx, orgID, name, meta.Owner, meta.Purpose)
	}
	if err != nil {
		return uuid.Nil, 0, err
	}
	version, err := e.PublishWithMeta(ctx, orgID, id, body, by, meta, nil)
	return id, version, err
}

func (e *Engine) validateDocument(ctx context.Context, body string) (Document, error) {
	doc, err := ParseDocument(ctx, body)
	if err != nil {
		return Document{}, err
	}
	problems, err := e.checkWorkflowCapabilities(ctx, doc)
	if err != nil {
		return Document{}, err
	}
	aliases := doc.Uses.modelAliases()
	if len(aliases) > 0 {
		deps, err := e.steps()
		if err != nil {
			return Document{}, err
		}
		for _, alias := range aliases {
			if _, err := deps.Settings.WorkflowModelForAlias(ctx, alias); err != nil {
				switch message, ok := modelProblem(err, alias); {
				case ok:
					problems = append(problems, Problem{Path: "uses.agents", Message: message})
				case errors.Is(err, governance.ErrNoAgentModel):
				default:
					return Document{}, err
				}
			}
		}
	}
	if len(problems) > 0 {
		return Document{}, &InvalidError{Problems: problems}
	}
	return doc, nil
}

// modelProblem describes a model the organisation can't provide as a problem
// with the step. It reports false for an unconfigured default and for any
// other error.
func modelProblem(err error, alias string) (string, bool) {
	switch {
	case errors.Is(err, governance.ErrModelNotAllowed):
		return err.Error(), true
	case errors.Is(err, governance.ErrNoAgentModel) && modelAlias(alias) != "":
		return fmt.Sprintf("unknown agent model alias %q", alias), true
	}
	return "", false
}

// WorkflowNamed returns the id of the workflow called name. It returns
// ErrNoWorkflow when no workflow that isn't deleted has the name.
func (e *Engine) WorkflowNamed(ctx context.Context, orgID, name string) (uuid.UUID, error) {
	w, err := e.wf.Named(ctx, orgID, name)
	if err != nil {
		return uuid.Nil, err
	}
	return w.ID, nil
}

// WorkflowName returns the name of a workflow, deleted or not.
func (e *Engine) WorkflowName(ctx context.Context, orgID string, id uuid.UUID) (string, error) {
	w, err := e.wf.Identity(ctx, orgID, id)
	if err != nil {
		return "", err
	}
	return w.Name, nil
}

// runQueue reads the workflow a run starts under and queues the run.
type runQueue interface {
	workflowFinder
	Start(ctx context.Context, n store.NewRun) (uuid.UUID, error)
}

// Start queues a run under the latest stored version of its workflow and
// returns its id. The principal in ctx must be allowed to run the workflow;
// work that starts runs on its own, such as a trigger, passes the workload
// principal. A start the policy chain can't decide queues nothing, and the
// error wraps governance.ErrChainUnavailable so the caller tries again.
func (e *Engine) Start(ctx context.Context, req StartRequest) (uuid.UUID, error) {
	if err := e.mayStart(ctx, req.WorkflowID); err != nil {
		return uuid.Nil, err
	}
	n, err := newRun(ctx, e.queue, req)
	if err != nil {
		return uuid.Nil, err
	}
	return e.queue.Start(ctx, n)
}

// mayStart refuses a start by a caller who may not run the workflow, or whose
// right can't be checked.
func (e *Engine) mayStart(ctx context.Context, workflow uuid.UUID) error {
	p, ok := governance.PrincipalFromContext(ctx)
	if !ok {
		return fmt.Errorf("%w: no principal starts the run", governance.ErrDenied)
	}
	deps, err := e.steps()
	if err != nil {
		return fmt.Errorf("%w: %w", governance.ErrChainUnavailable, err)
	}
	return governance.Require(ctx, deps.Access, p, governance.ActionRun, governance.Resource{
		Kind: governance.KindWorkflow, ID: resourceID(workflow), Org: p.Org,
	})
}

// resourceID is a workflow's id as an access resource. A test run of a
// document that isn't a workflow yet has none, and is checked against
// workflows in general.
func resourceID(workflow uuid.UUID) string {
	if workflow == uuid.Nil {
		return ""
	}
	return workflow.String()
}

// workflowFinder reads stored workflow versions.
type workflowFinder interface {
	Workflow(ctx context.Context, orgID string, id uuid.UUID, version int) (store.Workflow, error)
}

// newRun checks that the latest version of the workflow can start with the
// request's input, and returns the run to queue.
func newRun(ctx context.Context, finder workflowFinder, req StartRequest) (store.NewRun, error) {
	w, err := finder.Workflow(ctx, req.OrgID, req.WorkflowID, 0)
	if errors.Is(err, store.ErrNoWorkflow) || (err == nil && w.Deleted) {
		return store.NewRun{}, fmt.Errorf("no workflow %s: %w", req.WorkflowID, ErrNoWorkflow)
	}
	if err != nil {
		return store.NewRun{}, err
	}
	if w.Disabled {
		return store.NewRun{}, fmt.Errorf("workflow %q: %w", w.Name, ErrDisabled)
	}
	doc, err := ParseDocument(ctx, w.Body)
	if err != nil {
		return store.NewRun{}, fmt.Errorf("workflow %q version %d: %w", w.Name, w.Version, err)
	}
	if err := doc.unsupported(); err != nil {
		return store.NewRun{}, refusal{err}
	}
	input := req.Input
	if len(input) == 0 {
		input = jsontext.Value("null")
	}
	if err := doc.checkInputs(decodeInputs(input)); err != nil {
		return store.NewRun{}, refusal{fmt.Errorf("workflow %q: %w", w.Name, err)}
	}
	holds, err := checkRepository(doc, input)
	if err != nil {
		return store.NewRun{}, refusal{fmt.Errorf("workflow %q: %w", w.Name, err)}
	}
	return store.NewRun{
		OrgID: req.OrgID, WorkflowID: w.ID, Version: w.Version, StartKey: req.Key, Input: input,
		DeadlineAt: req.DeadlineAt, Repository: holds,
	}, nil
}

// CheckTrigger refuses a trigger for a workflow it couldn't start: one that
// doesn't exist, or one that requires an input a trigger doesn't supply. A
// trigger without input mappings supplies only the event that fired it.
func (e *Engine) CheckTrigger(ctx context.Context, orgID string, id uuid.UUID) error {
	return e.CheckTriggerWithInputs(ctx, orgID, id)
}

// CheckTriggerWithInputs refuses a trigger for a workflow it couldn't start
// given the input names supplied by the trigger's input mapping (in addition to
// "event", which a trigger always supplies).
func (e *Engine) CheckTriggerWithInputs(ctx context.Context, orgID string, id uuid.UUID, supplied ...string) error {
	w, err := e.wf.Workflow(ctx, orgID, id, 0)
	refuse := func(format string, args ...any) error {
		return &InvalidError{Problems: []Problem{{Path: "workflow_id", Message: fmt.Sprintf(format, args...)}}}
	}
	if errors.Is(err, store.ErrNoWorkflow) || (err == nil && w.Deleted) {
		return refuse("no published workflow %s", id)
	}
	if err != nil {
		return err
	}
	workflow := w.Name
	doc, err := ParseDocument(ctx, w.Body)
	if err != nil {
		return refuse("workflow %q is not valid: %v", workflow, err)
	}
	if err := doc.unsupported(); err != nil {
		return refuse("workflow %q can't start: %v", workflow, err)
	}
	allSupplied := append([]string{"event"}, supplied...)
	if missing := doc.requires(allSupplied...); len(missing) > 0 {
		return refuse("workflow %q requires %s", workflow, strings.Join(missing, ", "))
	}
	return nil
}

// WorkflowInputs returns the declared inputs of a published workflow.
func (e *Engine) WorkflowInputs(ctx context.Context, orgID string, id uuid.UUID) (map[string]InputSpec, error) {
	w, err := e.wf.Workflow(ctx, orgID, id, 0)
	if errors.Is(err, store.ErrNoWorkflow) || (err == nil && w.Deleted) {
		return nil, ErrNoWorkflow
	}
	if err != nil {
		return nil, err
	}
	doc, err := ParseDocument(ctx, w.Body)
	if err != nil {
		return nil, err
	}
	return doc.Inputs, nil
}

// Signal delivers a payload to a run waiting on key, now or later.
func (e *Engine) Signal(ctx context.Context, id uuid.UUID, key string, payload jsontext.Value) error {
	return e.db.Signal(ctx, id, key, payload)
}

// SignalTask delivers a connector's task.finished payload to the run whose
// action idempotency key launched the task. Keys that do not belong to a run
// in orgID are ignored.
func (e *Engine) SignalTask(ctx context.Context, orgID, connector, key string, payload jsontext.Value) error {
	runID, ok := taskRunID(key)
	if !ok || connector == "" {
		return nil
	}
	return e.db.SignalForOrg(ctx, orgID, runID, taskWaitKey(connector, key), payload)
}

// taskRunID extracts the run UUID prefix from a run-issued idempotency key
// ("<run-uuid>:<rest>").
func taskRunID(key string) (uuid.UUID, bool) {
	head, rest, ok := strings.Cut(key, ":")
	if !ok || rest == "" {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(head)
	if err != nil {
		return uuid.Nil, false
	}
	return id, true
}

// taskWaitKey is the signal key a pending connector action waits on. Naming
// the connector ensures only events from that connector can resume the step.
func taskWaitKey(connector, key string) string {
	return "task:" + connector + ":" + key
}

// ErrEnded is returned by Cancel for a run that has already ended.
var ErrEnded = errors.New("run has already ended")

// Cancel asks a run to stop, along with every run it started through
// workflow.call. A run that has already ended is refused.
func (e *Engine) Cancel(ctx context.Context, orgID string, id uuid.UUID) error {
	// The trail names who stopped the run, which is the caller asking for it.
	by := ""
	if p, ok := governance.PrincipalFromContext(ctx); ok {
		by = string(p.IdentityID)
	}
	err := e.cancel.Cancel(ctx, orgID, id, by)
	if errors.Is(err, store.ErrEnded) {
		return fmt.Errorf("%w: %w", ErrEnded, err)
	}
	return err
}

// ErrNotRetryable is returned by Retry for a run that is not parked, or that
// never reached the step to retry from.
var ErrNotRetryable = errors.New("run can't be retried from there")

// Retry queues a parked run to run again from a top-level step, named by its id
// or, without one, its type and position as the trail shows it. An empty from
// is the step that parked the run. The steps before it keep their results.
func (e *Engine) Retry(ctx context.Context, orgID string, id uuid.UUID, from string) error {
	err := e.db.Retry(ctx, orgID, id, from)
	if errors.Is(err, store.ErrNotEnded) || errors.Is(err, store.ErrNoStep) {
		return fmt.Errorf("%w: %w", ErrNotRetryable, err)
	}
	return err
}

// Work runs the engine's workers until ctx ends. The pool is the ceiling of
// workers and the gate decides how many of them claim a run.
func (e *Engine) Work(ctx context.Context) {
	var wg sync.WaitGroup
	for range MaxRunConcurrency {
		wg.Go(func() { e.workerLoop(ctx) })
	}
	wg.Go(func() { e.watchConcurrency(ctx) })
	wg.Go(func() { e.sweepDue(ctx) })
	wg.Wait()
}

func (e *Engine) workerLoop(ctx context.Context) {
	for ctx.Err() == nil {
		if !e.gate.take(ctx) {
			return
		}
		claimed, err := e.claimAndExecute(ctx)
		e.gate.release()
		if ctx.Err() == nil {
			e.noteClaim(err)
		}
		if err != nil {
			e.log.ErrorContext(ctx, "run worker", "error", err)
		}
		if claimed && err == nil {
			continue
		}
		// Nothing to claim, so park until the store announces work or the sweep
		// finds a due run. Waking here rather than on a timer is what keeps an
		// idle pool off the database.
		select {
		case <-ctx.Done():
			return
		case <-e.wake.wait():
		}
	}
}

func (e *Engine) claimAndExecute(ctx context.Context) (bool, error) {
	token := uuid.New()
	run, ok, err := e.work.Claim(ctx, e.opts.Owner, token, e.opts.LeaseTTL)
	e.reportClaim(run, ok)
	if err != nil || !ok {
		return false, err
	}
	if run.Workflow == "" && run.WorkflowID != uuid.Nil && e.wf != nil && e.wf.art != nil {
		if name, nerr := e.WorkflowName(ctx, run.OrgID, run.WorkflowID); nerr == nil {
			run.Workflow = name
		}
	}
	if err := e.mayExecute(ctx, run); err != nil {
		return e.refuseClaim(ctx, run, token, err)
	}
	if q := e.opts.Metrics; q != nil {
		q.RunStarted()
		defer q.RunFinished()
	}
	e.execute(ctx, run, token)
	return true, nil
}

// mayExecute rechecks, each time a worker claims a run, that the workload
// principal may still run its workflow. A new run, a retry and a resume after
// a crash or a wake-up all pass through here.
func (e *Engine) mayExecute(ctx context.Context, run store.Run) error {
	deps, err := e.steps()
	if err != nil {
		return fmt.Errorf("%w: %w", governance.ErrChainUnavailable, err)
	}
	return governance.RequireWorkload(ctx, deps.Access, governance.ActionRun, governance.Resource{
		Kind: governance.KindWorkflow, ID: resourceID(run.WorkflowID),
	})
}

// refuseClaim handles a claimed run that may not execute. A policy chain that
// can't decide leaves the run unfinished, so its lease lapses and a worker
// claims it again. A refusal ends the run as failed, and its trail says why.
func (e *Engine) refuseClaim(ctx context.Context, run store.Run, token uuid.UUID, cause error) (bool, error) {
	if !errors.Is(cause, governance.ErrDenied) {
		return false, fmt.Errorf("run %s waits for access policies: %w", run.ID, cause)
	}
	ended := store.Ended{State: store.StateFailed, Error: cause.Error()}
	if err := e.work.Finish(ctx, run.ID, token, ended); err != nil {
		return false, fmt.Errorf("finish refused run %s: %w", run.ID, err)
	}
	e.log.WarnContext(ctx, "run refused", "run", run.ID, "workflow", run.Workflow, "error", cause)
	return true, nil
}

// execute runs one claimed run to its next suspension or end. The run's
// context ends if the lease can't be renewed, so a stale worker stops.
func (e *Engine) execute(ctx context.Context, run store.Run, token uuid.UUID) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go e.keepLease(runCtx, cancel, run.ID, token)

	log := e.log.With("run", run.ID, "workflow", run.Workflow, "attempt", run.Attempts)
	runCtx, span := startRunSpan(runCtx, run)
	result, ending, err := e.invoke(runCtx, run, token)
	switch {
	case errors.Is(err, errSuspended):
		endSpan(span, "suspended", nil)
		log.InfoContext(ctx, "run suspended")
		return
	case errors.Is(err, store.ErrLeaseLost), errors.Is(err, context.Canceled):
		endSpan(span, "interrupted", err)
		log.WarnContext(ctx, "run stopped: lease lost or shutting down")
		return
	}
	ended := store.Ended{State: store.StateSucceeded, Result: result}
	switch {
	case errors.Is(err, ErrCancelled):
		ended.State, ended.Error = store.StateCancelled, err.Error()
	case err != nil:
		ended.State, ended.Error = store.StateFailed, err.Error()
	case ending != nil:
		ended.State, ended.Detail, ended.Outputs = ending.State, ending.Detail, ending.Outputs
	}
	// A park is an error on the span, so the trace shows the run did not
	// finish cleanly even though no call failed.
	spanErr := err
	if spanErr == nil && ending != nil && ending.State == store.StateParked {
		spanErr = errors.New(ending.Detail)
	}
	endSpan(span, ended.State, spanErr)
	if ferr := e.work.Finish(ctx, run.ID, token, ended); ferr != nil {
		log.WarnContext(ctx, "finish run", "error", ferr)
		return
	}
	log.InfoContext(ctx, "run finished", "state", ended.State)
}

// invoke runs the workflow, turning a panic in workflow or step code into a
// failure of this run rather than of the process.
func (e *Engine) invoke(ctx context.Context, run store.Run, token uuid.UUID) (result jsontext.Value, ending *Ending, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	wf, err := e.load(ctx, run)
	if err != nil {
		return nil, nil, err
	}
	steps, err := e.work.Steps(ctx, run.ID)
	if err != nil {
		return nil, nil, err
	}
	// Whatever the workflow changes through other modules is the run's doing.
	ctx = audit.WithAgent(ctx, run.ID.String())
	rc := newContext(ctx, e.work, run, token, steps)
	result, err = wf(rc, run.Input)
	return result, rc.ending, err
}

// loadDocument reads the document a run executes: the version it started
// under, or for a dry run the document it carries.
func (e *Engine) loadDocument(ctx context.Context, run store.Run) (Workflow, error) {
	deps, err := e.steps()
	if err != nil {
		return nil, err
	}
	var body string
	if run.Dry {
		o, err := readOverlay(run.Overlay)
		if err != nil {
			return nil, err
		}
		body = o.Document
	} else {
		w, err := e.wf.Workflow(ctx, run.OrgID, run.WorkflowID, run.Version)
		if err != nil {
			return nil, fmt.Errorf("workflow %q version %d: %w", run.Workflow, run.Version, err)
		}
		body = w.Body
	}
	doc, err := ParseDocument(ctx, body)
	if err != nil {
		return nil, err
	}
	return deps.Compile(doc), nil //nolint:contextcheck // a workflow takes its context from the run handle, as a handler takes it from the request
}

func (e *Engine) keepLease(ctx context.Context, lost context.CancelFunc, id, token uuid.UUID) {
	tick := time.NewTicker(e.opts.LeaseTTL / 3)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			held, err := e.work.RenewLease(ctx, id, token, e.opts.LeaseTTL)
			if err != nil || !held {
				e.log.WarnContext(ctx, "lease not renewed", "run", id, "error", err)
				lost()
				return
			}
		}
	}
}
