package archiemessaging

import (
	"context"
	"time"

	"github.com/archie-platform/archie-core/internal/channels"
	"github.com/archie-platform/archie-core/internal/config"
	"github.com/archie-platform/archie-core/internal/infrastructure/controlplanerpc"
)

// chatSettingsSource reads the stored channel-settings resource and layers it
// over the file document. *controlplanerpc.Client satisfies it.
type chatSettingsSource interface {
	RuntimeChatConfig(ctx context.Context, base config.ChatConfig) (config.ChatConfig, int64, error)
}

// reconcileLoop re-reads stored channel settings every restamp interval
// until ctx ends.
func (s *Service) reconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(s.reconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.reconcileOnce(ctx); err != nil {
				s.log.WarnContext(ctx, "channel settings reconcile failed", "err", err)
			}
		}
	}
}

// reconcileOnce applies changed channel settings and records the outcome in
// apply status. Enabling, disabling and rebuilding channels is the extension
// sync loop's job; this path carries chat-level settings (show_tool_calls) to
// the running channels that accept them.
func (s *Service) reconcileOnce(ctx context.Context) error {
	base, err := Resolve(s.currentConfig().Options, s.log)
	if err != nil {
		return err
	}
	layered, version, err := s.settingsSource.RuntimeChatConfig(ctx, config.ChatConfig{ShowToolCalls: base.ShowToolCalls})
	if err != nil {
		return err
	}
	if version == 0 || version <= s.appliedVersion.Load() {
		return nil
	}
	next := base
	next.ShowToolCalls = layered.ShowToolCalls
	if next.ShowToolCalls != base.ShowToolCalls {
		s.applyShowToolCalls(next.ShowToolCalls)
	}
	s.setConfig(next)
	s.appliedVersion.Store(version)
	s.report(ctx, version, nil)
	return nil
}

// applyShowToolCalls updates the running channels that render tool calls in
// place. The setting is read per reply, so it needs no restart.
func (s *Service) applyShowToolCalls(show bool) {
	for _, c := range s.instances() {
		if g, ok := c.current().(channels.ShowToolCallsSetter); ok {
			g.SetShowToolCalls(show)
		}
	}
}

func (s *Service) report(ctx context.Context, version int64, applyErr error) {
	if s.reporter == nil {
		return
	}
	s.reporter.Report(ctx, controlplanerpc.ChannelSettingsKind, version, applyErr)
}
