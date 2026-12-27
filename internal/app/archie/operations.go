package archie

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/archie-platform/archie-core/internal/platform/health"
	"github.com/archie-platform/archie-core/internal/platform/notify"
	"github.com/archie-platform/archie-core/modules/approvals"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/chat"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/deliveries"
	"github.com/archie-platform/archie-core/modules/events"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/memory"
	"github.com/archie-platform/archie-core/modules/proposals"
	"github.com/archie-platform/archie-core/modules/runs"
)

// catalogueUpdateInterval is how often an extension that follows the catalogue
// checks it for a new version.
const catalogueUpdateInterval = time.Hour

// operations is everything the gate holds back: the connectors, the access
// chain administrative writes are checked against, the workflow that ships with
// the binary, and the loops that do work. Run wires it at boot and Start brings
// it up, once, after owner setup has committed.
type operations struct {
	log      *slog.Logger
	checks   *health.Registry
	settings *governance.Module
	conns    *connectors.Module
	engine   *runs.Engine
	hear     *events.Module
	tell     *deliveries.Module
	talk     *chat.Module
	judge    *judgement.Module
	allow    *approvals.Module
	remember *memory.Module
	proposed *proposals.Module
	auditLog *audit.Module
	// endpoints serves the tool endpoints sandboxed agents call, at endpointURL.
	endpoints   *runs.ToolEndpoints
	endpointURL string
	// disableCatalogueUpdates skips periodic catalogue polling in air-gapped stages.
	disableCatalogueUpdates bool
	// notifyURL is the runtime database URL, for the listener that wakes this
	// process when another one commits work.
	notifyURL string
	// completeRecord finishes the record of a committed deletion whose entry could
	// not be written.
	completeRecord func(context.Context) (int, error)

	// retrying names the starters whose install failed and is logged, so one
	// attempt per workflow fills the log rather than one per retry.
	retrying map[string]bool
	// retryStarters keeps the retry loop to one, however often Start is called.
	retryStarters sync.Once
	// starterWake tells the starter retry loop a connector changed, so a starter
	// whose connector just arrived installs now rather than at the next tick.
	starterWake chan struct{}

	workers sync.WaitGroup
}

// Start brings up every part of the binary that does work, in the order the
// other parts depend on: the role policies and access chain, the workflows that
// ship with the binary, the connectors, then the loops. A shipped workflow whose
// connector isn't installed yet is retried in the background instead of failing
// Start.
//
// Calling it again after it returns an error is safe. Every step that can fail
// runs before a connector launches, and connectors.Module.Start fails only for
// the read of accepted connectors, before launching any. An error therefore
// means nothing is running.
func (o *operations) Start(ctx context.Context) error {
	access, err := startAccess(ctx, o.log, o.settings)
	if err != nil {
		return err
	}
	// Every entry point uses the same chain, and every decision, allowed or
	// refused, is stored.
	checked := governance.Recording(access, o.settings, o.log.With("module", "governance"))
	o.conns.UsePlatformTool(runs.NewPlatformTool(orgID, o.engine, o.remember, o.proposed))
	// A workflow takes its context from the run handle, as a handler takes it
	// from the request.
	o.engine.Use(runs.Deps{
		Settings: o.settings, Toolbox: o.conns, Judge: o.judge, Approver: o.allow,
		Decider: runs.NewModelDecider(o.settings), Proposals: o.proposed, Notifier: o.tell, Messenger: o.tell, Memory: o.remember, Capabilities: o.conns,
		Access:    checked,
		Sandboxes: o.conns, Endpoints: o.endpoints, EndpointURL: o.endpointURL,
	})
	o.installStarters(ctx)
	// A connector's new declarations are re-checked against the saved
	// workflows that reference it, so an update that would break them is
	// refused instead of failing a run later.
	o.conns.Use(func(ctx context.Context, connector string, caps connectors.Capabilities) error {
		if err := o.engine.RecheckConnector(ctx, orgID, connector, caps); err != nil {
			return err
		}
		// A starter that names this connector can install now.
		o.wakeStarters()
		return nil
	})
	if err := o.conns.Start(ctx); err != nil {
		return fmt.Errorf("read accepted connectors: %w", err)
	}
	if err := o.conns.SweepSandboxes(ctx); err != nil {
		o.log.WarnContext(ctx, "sweep orphaned sandboxes at startup", "error", err)
	}

	// Nothing below can fail, so a retry cannot launch a connector or a loop twice.
	o.checks.Register("connectors", o.conns.Ready)
	// An extension that follows the catalogue checks it for a new version. With
	// no catalogue source set (or auto-updates disabled) it does nothing.
	if o.disableCatalogueUpdates {
		o.log.InfoContext(ctx, "extension catalogue auto-updates disabled")
	} else {
		o.workers.Go(func() { o.conns.WatchUpdates(ctx, catalogueUpdateInterval) })
	}
	// Administrative writes, and every API request, are checked against the same
	// live policy chain as chat and background work. The webhook intake applies
	// each source's delivery policy from it.
	o.settings.UseAuthorizer(checked)
	o.allow.UseAuthorizer(checked)
	o.proposed.UseAuthorizer(checked)
	o.tell.UseAccess(checked)
	o.hear.UseDeliveryPolicy(governance.RecordingDelivery(access, o.settings, o.log.With("module", "governance")))
	o.hear.UseTrustedProxies(o.settings.TrustedProxies)
	o.talk.Use(chat.Deps{
		People: o.settings, Access: checked, Settings: o.settings, Toolbox: o.conns, Judge: o.judge,
		Approver: o.allow, Memory: o.remember, Runs: o.engine, Events: o.hear, Notifier: o.tell,
	})
	for _, loop := range []func(context.Context){o.engine.Work, o.hear.Work, o.tell.Work, o.proposed.Work, o.talk.Work, o.retryDeletionRecord, o.sweepAuditRetention} {
		o.workers.Go(func() { loop(ctx) })
	}
	o.workers.Go(func() { o.wakeFromOtherInstances(ctx) })
	return nil
}

// wakeFromOtherInstances listens for the notifications other processes send when
// they commit work, and wakes the loop that owns the queue. A single instance
// gains nothing from it: its own producers already wake its own workers. It
// matters once a second instance serves the same database, where the work would
// otherwise wait for the fallback sweep.
func (o *operations) wakeFromOtherInstances(ctx context.Context) {
	if o.notifyURL == "" {
		return
	}
	wakes := map[string]notify.Waker{
		notify.Runs:   o.engine.Wake,
		notify.Events: o.hear.Wake,
		// One loop dispatches events and fires schedules, so both channels wake it.
		notify.Schedules:  o.hear.Wake,
		notify.Deliveries: o.tell.Wake,
		notify.Chat:       o.talk.Wake,
	}
	// Every queue wakes once on each connection, so work committed while this
	// process was not listening is claimed at once rather than at the fallback.
	wakeAll := func() {
		for _, wake := range wakes {
			wake()
		}
	}
	notify.New(o.notifyURL, o.log.With("component", "notify"), wakes, wakeAll).Listen(ctx)
}

// auditSweepInterval is how often the retention sweep runs.
const auditSweepInterval = time.Hour

// sweepAuditRetention prunes this organisation's prunable audit categories
// past their retention window. A tick another instance is already sweeping is
// skipped, not waited out.
func (o *operations) sweepAuditRetention(ctx context.Context) {
	ticker := time.NewTicker(auditSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			removed, err := o.auditLog.Sweep(ctx, time.Now(), audit.DefaultPolicy())
			switch {
			case errors.Is(err, audit.ErrPruneBusy):
			case err != nil:
				o.log.ErrorContext(ctx, "audit retention sweep", "error", err)
			case removed > 0:
				o.log.InfoContext(ctx, "audit retention sweep", "removed", removed)
			}
		}
	}
}

// retryDeletionRecord keeps trying to complete the record of a deletion that
// committed while its entry could not be written, so the instance heals without a
// restart. It does nothing while the record is complete.
func (o *operations) retryDeletionRecord(ctx context.Context) {
	ticker := time.NewTicker(deletionRecordRetry)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !o.remember.RecordPending() || o.completeRecord == nil {
				continue
			}
			// The mark is taken before the reconcile: a failure recorded while it
			// runs must still leave the instance unhealthy.
			mark := o.remember.FailureMark()
			added, err := o.completeRecord(ctx)
			if err != nil {
				o.log.ErrorContext(ctx, "complete the record of deletions", "error", err)
				continue
			}
			o.remember.MarkRecordComplete(mark)
			o.log.WarnContext(ctx, "completed the record of deletions", "entries", added)
		}
	}
}

// Wait blocks until every loop Start began has returned.
func (o *operations) Wait() {
	o.workers.Wait()
}

// starterWorkflow is one workflow that ships with the binary, under the name
// the engine installs it as.
type starterWorkflow struct {
	name     string
	document func() string
}

// starters are the workflows that ship with the binary. They belong to the
// organisation, so they wait until setup has created one. Call targets appear
// before their callers (implement before feasibility, and all three coding
// workflows before triage) so each installs in a single pass once its
// connectors are available.
func starters() []starterWorkflow {
	return []starterWorkflow{
		{name: "investigate", document: runs.InvestigateDocument},
		{name: runs.ImplementWorkflow, document: runs.ImplementDocument},
		{name: runs.TDDWorkflow, document: runs.TDDDocument},
		{name: runs.FeasibilityWorkflow, document: runs.FeasibilityDocument},
		{name: runs.TriageWorkflow, document: runs.TriageDocument},
		{name: runs.ProposalWorkflow, document: runs.ProposalDocument},
		{name: runs.CuratorWorkflow, document: runs.CuratorDocument},
	}
}

// starterRetryEvery is how soon an uninstalled starter is tried again after a
// failed attempt, doubling up to starterRetryMax so a workflow that stays
// refused costs one sweep an hour rather than one a minute. The triage
// workflow names the GitHub connector, and a document naming a connector the
// instance doesn't hold is refused, so an install that adds the connector
// afterwards wakes the loop and gets the workflow without a restart.
const (
	starterRetryEvery = time.Minute
	starterRetryMax   = time.Hour
)

// installStarters puts the workflows that ship with the binary in place, and
// keeps trying the ones whose connector isn't accepted yet.
func (o *operations) installStarters(ctx context.Context) {
	if o.installShippedStarters(ctx) == 0 {
		return
	}
	o.retryStarters.Do(func() {
		o.workers.Go(o.retryStartersLoop(ctx))
	})
}

// retryStartersLoop returns the loop that installs the starters still missing,
// and returns once every one of them is in place.
func (o *operations) retryStartersLoop(ctx context.Context) func() {
	return func() {
		delay := starterRetryEvery
		for {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-o.starterWake:
				timer.Stop()
			case <-timer.C:
			}
			if o.installShippedStarters(ctx) == 0 {
				return
			}
			delay = min(delay*2, starterRetryMax)
		}
	}
}

// wakeStarters makes the retry loop try the uninstalled starters now, after a
// connector's declarations changed.
func (o *operations) wakeStarters() {
	select {
	case o.starterWake <- struct{}{}:
	default:
	}
}

// installShippedStarters installs every starter it can, and reports how many it
// couldn't install yet. A failure is logged once per workflow rather than on
// every attempt, so a connector that hasn't been installed doesn't fill the log.
func (o *operations) installShippedStarters(ctx context.Context) int {
	if o.retrying == nil {
		o.retrying = map[string]bool{}
	}
	pending := 0
	for _, s := range starters() {
		if _, err := o.engine.InstallShipped(ctx, orgID, s.name, s.document(), string(governance.SystemID)); err != nil {
			if !o.retrying[s.name] {
				o.retrying[s.name] = true
				o.log.WarnContext(ctx, "install a workflow that ships with the binary", "workflow", s.name, "error", err)
			}
			pending++
			continue
		}
		delete(o.retrying, s.name)
	}
	return pending
}

// startAccess seeds the operating org's shipped role policies and returns the
// access policy chain, kept current as policies change.
func startAccess(ctx context.Context, log *slog.Logger, settings *governance.Module) (*governance.Live, error) {
	if err := settings.EnsureShippedPolicies(ctx, governance.DefaultOrgID); err != nil {
		return nil, fmt.Errorf("seed the role policies: %w", err)
	}
	return governance.StartLive(ctx, settings.ListPolicies, settings.PoliciesVersion, log.With("module", "governance")), nil
}
