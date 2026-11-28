package archiemessaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/archie-platform/archie-core/internal/channels"
	"github.com/archie-platform/archie-core/internal/channels/status"
	"github.com/archie-platform/archie-core/internal/domain/applystatus"
	"github.com/archie-platform/archie-core/internal/domain/messaging"
	"github.com/archie-platform/archie-core/internal/domain/storecontract"
	"github.com/archie-platform/archie-core/internal/infrastructure/messagingrpc"
	"github.com/archie-platform/archie-core/internal/secret"
)

type deps struct {
	// ChannelStatus is where the service publishes channel lifecycle for the
	// dashboard. Optional: nil leaves the report in-process only.
	ChannelStatus storecontract.ChannelStatusStore
	Config        ResolvedConfig
	// ExtensionChannels are channels served by installed channel extensions.
	ExtensionChannels []*channelInstance
	// ExtensionFactory builds further extension channels on demand, for orgs
	// that run their own bot. Nil when no extension source is available.
	ExtensionFactory *channelFactory
	Log              *slog.Logger
	Chat             messaging.ChatContract
	// Secrets resolves channel credential references, including those naming an
	// extension engine.
	Secrets *secret.Registry
	// SettingsSource enables live channel-settings reconciliation. Nil disables
	// it.
	SettingsSource chatSettingsSource
	// ApplyReporter records what this process applied. Nil reports nothing.
	ApplyReporter *applystatus.Reporter
	// AppliedVersion is the channel-settings version already running when the
	// service starts, so the first reconcile tick does not re-apply it.
	AppliedVersion int64
	// OrgChannels enables a channel per org. Nil runs the instance's alone.
	OrgChannels *orgChannelDeps
	// ReconcileInterval overrides applystatus.RestampInterval, so a test can
	// drive the loop without waiting 30 seconds.
	ReconcileInterval time.Duration
}

// channelInstance is one composed channel and what is needed to restart it.
// mu guards every field below.
type channelInstance struct {
	name string
	// kind is the channel name a delivery or chat addresses, and owner the org
	// whose channel it is. The instance's built-in and extension channels belong
	// to the system org.
	kind  string
	owner string
	// chat, when set, is the contract this channel speaks to the Gateway
	// through; an org's channel acts as its agent. Nil uses the service's.
	chat messaging.ChatContract
	// plan is what an org's channel was built from.
	plan *orgChannelPlan
	// extension is what an instance-level channel extension was built from.
	extension *extensionPlan
	// needs names the required settings an enabled channel lacks; such a
	// channel is reported stopped with it rather than started to fail.
	needs string

	mu             sync.Mutex
	channel        channels.Channel
	cancel         context.CancelFunc
	supervised     bool
	restartPending bool
	// notify wakes a supervisor that is between runs, so an explicit restart
	// starts the replacement instead of waiting out a backoff or a park.
	notify chan struct{}
}

// current returns the channel instance currently serving, under the lock.
func (c *channelInstance) current() channels.Channel {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.channel
}

// Service manages the lifecycle of the extracted Messaging Service and its
// channel adapters.
type Service struct {
	// status owns channel lifecycle facts, one entry per composed channel. It is
	// the single writer channels report through (see lifecycleFor), and the
	// producer a dashboard surface reads.
	status *status.Manager
	// statusWriter publishes that report where the dashboard reads it. Nil means
	// this composition has no store to publish to, which is the honest state for a
	// test or a process run without one.
	statusWriter storecontract.ChannelStatusStore
	// publish coalesces a burst of transitions into one write: a reader only ever
	// wants the latest state of every channel.
	publish chan struct{}
	cfg     ResolvedConfig
	secrets *secret.Registry
	log     *slog.Logger
	chat    messaging.ChatContract
	// extensions builds extension channels on demand, for orgs that run their
	// own bot. Nil when no extension source is available.
	extensions *channelFactory
	// chMu guards channels, which grows as orgs gain channels.
	chMu     sync.RWMutex
	channels []*channelInstance
	// orgs enables a channel per org. Nil runs the instance's alone.
	orgs *orgChannelDeps
	// runningSignal carries a channel's name each time it reports Running, so
	// startup can announce readiness only once every channel has bound.
	runningSignal chan string
	// settingsSource re-reads the stored channel settings. Nil disables the
	// reconcile loop.
	settingsSource chatSettingsSource
	// reporter records the applied channel-settings version. Nil reports
	// nothing.
	reporter *applystatus.Reporter
	// appliedVersion is the channel-settings version the running channels were
	// built from, so a reconcile tick does not re-apply its own work.
	appliedVersion atomic.Int64
	// reconcileInterval is how often the stored settings are re-read.
	reconcileInterval time.Duration
	// retry bounds how a supervisor retries a channel that fails on its own
	// before parking it for an explicit restart.
	retry channelRetryPolicy

	mu      sync.Mutex
	running bool
	stop    func()
	// wg tracks the per-channel supervisors, so a shutdown waits for every
	// channel to stop before Start returns. A restart can start a replacement
	// supervisor, which is why it lives here rather than in Start's frame.
	wg sync.WaitGroup
}

// compose builds the Service. ctx is the service lifetime. An invalid
// configured channel fails composition.
func compose(ctx context.Context, d deps) (*Service, error) {
	srv := &Service{
		cfg:               d.Config,
		secrets:           d.Secrets,
		log:               d.Log,
		chat:              d.Chat,
		extensions:        d.ExtensionFactory,
		settingsSource:    d.SettingsSource,
		reporter:          d.ApplyReporter,
		orgs:              d.OrgChannels,
		reconcileInterval: d.ReconcileInterval,
	}
	srv.appliedVersion.Store(d.AppliedVersion)
	if srv.reconcileInterval <= 0 {
		srv.reconcileInterval = applystatus.RestampInterval
	}
	srv.retry = defaultChannelRetry()

	instances, err := composeChannels(ctx, d)
	if err != nil {
		return nil, err
	}
	srv.channels = instances
	srv.runningSignal = make(chan string, len(instances))
	srv.status = status.NewManager(channelDescriptors(srv.channels))
	srv.statusWriter = d.ChannelStatus
	srv.publish = make(chan struct{}, 1)
	return srv, nil
}

// composeChannels builds the configured channel set: the installed channel
// extensions that extension settings enable. Each instance carries the factory a restart uses to
// build a replacement from a new resolved configuration.
func composeChannels(ctx context.Context, d deps) ([]*channelInstance, error) {
	instances := make([]*channelInstance, 0, len(d.ExtensionChannels))
	for _, instance := range d.ExtensionChannels {
		if slices.ContainsFunc(instances, func(have *channelInstance) bool { return have.name == instance.name }) {
			d.Log.WarnContext(ctx, "channel extension skipped: another channel has the same name", "channel", instance.name)
			continue
		}
		instances = append(instances, instance)
	}
	for _, instance := range instances {
		instance.notify = make(chan struct{}, 1)
		// The instance's own channels are the system org's.
		if instance.kind == "" {
			instance.kind = instance.name
		}
		if instance.owner == "" {
			instance.owner = storecontract.DefaultOrgID
		}
	}
	return instances, nil
}

// Start launches the configured messaging channels.
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return fmt.Errorf("messaging service is already running")
	}
	s.running = true
	ctx, cancel := context.WithCancel(ctx)
	s.stop = cancel
	s.mu.Unlock()

	s.log.InfoContext(ctx, "messaging service started", "gateway_target", s.cfg.Options.Gateway.Target, "channels", len(s.instances()))

	if s.statusWriter != nil {
		go s.publishLoop(ctx)
		// Report the composed set before any channel reports itself, so a dashboard
		// opened during startup shows configured channels rather than none.
		s.signalPublish()
	}
	if s.settingsSource != nil {
		go s.reconcileLoop(ctx)
	}

	for _, ch := range s.instances() {
		c := ch
		c.mu.Lock()
		c.supervised = true
		c.mu.Unlock()
		s.wg.Add(1)
		go s.runChannel(ctx, c)
	}

	s.announceReady(ctx, s.awaitedChannels())
	if s.extensions != nil {
		go s.extensionChannelLoop(ctx)
	}
	if s.orgs != nil {
		go s.orgChannelLoop(ctx)
	}

	<-ctx.Done()

	s.wg.Wait()

	if s.statusWriter != nil {
		// The final report carries the stopped states each supervisor recorded.
		// Its own context, because ctx is already cancelled.
		finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.Options.ShutdownTimeout)
		defer cancel()
		if err := s.publishStatus(finalCtx); err != nil {
			s.log.WarnContext(ctx, "publishing final channel status failed", "err", err)
		}
	}
	return nil
}

// Stop stops the messaging service and its channels.
func (s *Service) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return
	}
	s.running = false
	if s.stop != nil {
		s.stop()
	}
	s.log.Info("messaging service stopped")
}

// Deliver sends text to chatID through org's running channel of that name. A
// channel is its owner's alone: another org's channel is reported as absent.
func (s *Service) Deliver(ctx context.Context, owner, channel, chatID, text string) error {
	if owner == "" {
		owner = storecontract.DefaultOrgID
	}
	for _, instance := range s.instances() {
		if instance.kind != channel || instance.owner != owner {
			continue
		}
		sender, ok := instance.current().(channels.Sender)
		if !ok {
			return fmt.Errorf("%w: channel %q cannot send", messagingrpc.ErrUnavailable, channel)
		}
		err := sender.Send(ctx, chatID, text)
		if errors.Is(err, channels.ErrNotRunning) {
			return fmt.Errorf("%w: channel %q is not running", messagingrpc.ErrUnavailable, channel)
		}
		return err
	}
	return fmt.Errorf("%w: %q", messagingrpc.ErrNoChannel, channel)
}
