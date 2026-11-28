package daemon

import (
	"context"
	"testing"
)

// The systemd watchdog beats only while StalestLoop is fresh, so a cycle that
// doesn't stamp it gets archied killed shortly after every start.
func TestCycleMarksPass(t *testing.T) {
	d := wired(&Daemon{Store: &retryStore{}})
	d.Cycle(context.Background())
	if loop, at := d.StalestLoop(); loop != "cycle" || at.IsZero() {
		t.Fatalf("StalestLoop() = %q, %v; want a cycle pass", loop, at)
	}
}
