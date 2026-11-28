package archiemessaging

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/archie-platform/archie-core/internal/channels"
	"github.com/archie-platform/archie-core/internal/domain/messaging"
)

// fakeChannel is a channel whose runs a test scripts: it counts starts and
// either fails immediately or blocks until its run context ends.
type fakeChannel struct {
	mu     sync.Mutex
	starts int
	runErr error
}

func (f *fakeChannel) Name() string { return "fake" }

func (f *fakeChannel) Start(ctx context.Context, _ messaging.ChatContract, lifecycle channels.Lifecycle) error {
	f.mu.Lock()
	f.starts++
	f.mu.Unlock()
	if lifecycle.Starting != nil {
		lifecycle.Starting()
	}
	if f.runErr != nil {
		return f.runErr
	}
	<-ctx.Done()
	return nil
}

func (f *fakeChannel) Stop(context.Context) error { return nil }

func (f *fakeChannel) ConfigSchema() json.RawMessage { return nil }

func (f *fakeChannel) ValidateConfig(map[string]any) error { return nil }

func (f *fakeChannel) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts
}

// startService composes and starts a service over one scripted channel, with a
// retry policy the test drives without waiting out real backoff.
func startService(t *testing.T, ch *fakeChannel, retry channelRetryPolicy) *Service {
	t.Helper()
	inst := &channelInstance{
		name:    "fake",
		channel: ch,
	}
	srv, err := compose(context.Background(), deps{Log: slog.Default(), ExtensionChannels: []*channelInstance{inst}})
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	srv.retry = retry
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("service did not stop after cancel")
		}
	})
	return srv
}

func waitStarts(t *testing.T, ch *fakeChannel, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ch.count() >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("channel started %d times, want at least %d", ch.count(), want)
}

// TestChannelSupervisorRetriesAndRestarts pins that a channel that fails on its
// own is retried with bounded backoff and, once the budget is spent, parked so
// an explicit restart brings it back rather than being refused.
func TestChannelSupervisorRetriesAndRestarts(t *testing.T) {
	ch := &fakeChannel{runErr: errors.New("transport down")}
	srv := startService(t, ch, channelRetryPolicy{attempts: 3, backoff: time.Millisecond, maxBackoff: time.Millisecond})

	// The supervisor retries the failed run instead of abandoning the channel.
	waitStarts(t, ch, 3)

	if err := restart(srv, "fake", ch); err != nil {
		t.Fatalf("restart after the retry budget was spent: %v", err)
	}
	waitStarts(t, ch, 4)
}

// TestChannelSupervisorRestartReplacesRunningChannel pins the in-flight path: a
// restart of a channel whose run is live cancels the run and starts the
// replacement, with no backoff.
func TestChannelSupervisorRestartReplacesRunningChannel(t *testing.T) {
	ch := &fakeChannel{} // blocks until its run context ends
	srv := startService(t, ch, channelRetryPolicy{attempts: 3, backoff: time.Hour, maxBackoff: time.Hour})

	waitStarts(t, ch, 1)
	if err := restart(srv, "fake", ch); err != nil {
		t.Fatalf("restart running channel: %v", err)
	}
	waitStarts(t, ch, 2)
}

// TestChannelRestartRefusedWithoutSupervisor pins that a channel with no
// supervisor -- never started, or already shut down -- is refused rather than
// signalling a goroutine that is gone.
func TestChannelRestartRefusedWithoutSupervisor(t *testing.T) {
	ch := &fakeChannel{}
	inst := &channelInstance{
		name:    "fake",
		channel: ch,
	}
	srv, err := compose(context.Background(), deps{Log: slog.Default(), ExtensionChannels: []*channelInstance{inst}})
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	if err := restart(srv, "fake", ch); err == nil {
		t.Fatal("restart before the service started should be refused")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Start(ctx)
	}()
	waitStarts(t, ch, 1)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("service did not stop")
	}
	if err := restart(srv, "fake", ch); err == nil {
		t.Fatal("restart after shutdown should be refused")
	}
}

// restart swaps ch in as the channel id runs, the way a settings change does.
func restart(srv *Service, id string, ch channels.Channel) error {
	return srv.setChannelState(instanceByID(srv, id), ch)
}

func instanceByID(srv *Service, id string) *channelInstance {
	for _, c := range srv.instances() {
		if c.name == id {
			return c
		}
	}
	return nil
}
