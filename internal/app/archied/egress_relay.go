package archied

import (
	"context"
	"strings"
	"time"

	"github.com/archie-platform/archie-core/internal/config"
	"github.com/archie-platform/archie-core/internal/daemon"
	"github.com/archie-platform/archie-core/internal/infrastructure/egress"
)

// startEgressRelay removes the sandbox networks and relay a previous daemon
// left, then starts the relay: the only peer on every task container's
// sandbox network, forwarding to NATS, the State Store and the model proxy.
// Boot carries on when it cannot start; each task then parks on the failed
// sandbox attach rather than starting with no way out.
func (b *boot) startEgressRelay(ctx context.Context) {
	if b.containerPool == nil || b.sandboxes == nil {
		return
	}
	log := b.log
	if err := b.sandboxes.Sweep(ctx); err != nil {
		log.WarnContext(ctx, "egress relay: stale sandbox networks remain", "err", err)
	}
	stateStore := ""
	if target := strings.TrimSpace(b.cfg.Services.Get(config.ServiceNameState).Target); target != "" {
		addr, err := daemon.RelayStateStoreTarget(target, b.containerPool.HostGateway())
		if err != nil {
			log.ErrorContext(ctx, "egress relay: task containers cannot reach the state store", "err", err)
		}
		stateStore = addr
	}
	cmd, err := egress.RelayCommand(b.egressProxyAddr, egress.Endpoints{NATS: b.natsURL, StateStore: stateStore})
	if err != nil {
		log.ErrorContext(ctx, "egress relay not started: task containers cannot run", "err", err)
		return
	}
	spec := egress.RelaySpec{
		Image:      b.cfg.Containers.Image,
		Entrypoint: []string{"archie-agent"},
		Cmd:        cmd,
		Network:    b.containerPool.NetworkName(),
	}
	if err := b.sandboxes.Start(ctx, spec); err != nil {
		log.ErrorContext(ctx, "egress relay not started: task containers cannot run", "err", err)
		return
	}
	b.addCleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := b.sandboxes.Close(closeCtx); err != nil {
			log.WarnContext(ctx, "egress relay remove failed", "err", err)
		}
	})
	log.InfoContext(ctx, "egress relay started", "network", spec.Network, "proxy", b.egressProxyAddr != "", "state_store", stateStore != "")
}
