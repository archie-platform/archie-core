package workflow

import (
	"context"
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/internal/events"
)

// TestRecordDeliveriesRecordsEveryWrite pins that a test run reaches neither
// the forge nor a push: the embedded nil Forger and Trees panic if any call
// falls through, and each one is recorded on the step that asked for it as
// "would ...".
func TestRecordDeliveriesRecordsEveryWrite(t *testing.T) {
	bus := events.NewBus()
	sub := bus.Subscribe(16)
	defer sub.Close()
	tc := &TaskContext{Task: &Task{Source: SourceTest, Owner: "o", Repo: "r"}, Bus: bus, Stage: "open-pr"}
	RecordDeliveries(tc)

	ctx := context.Background()
	writes := map[string]func() error{
		"close":   func() error { return tc.Forge.CloseIssue(ctx, "o", "r", 1, "") },
		"pr":      func() error { _, err := tc.Forge.CreatePR(ctx, "o", "r", "t", "h", "b", ""); return err },
		"link":    func() error { return tc.Forge.LinkBranch(ctx, "o", "r", 1, "br") },
		"review":  func() error { return tc.Forge.CreateReviewComments(ctx, "o", "r", 1, "", Review{}) },
		"comment": func() error { _, err := tc.Forge.Comment(ctx, "o", "r", 1, "hi"); return err },
		"reply":   func() error { return tc.Forge.ReplyToReview(ctx, "o", "r", 1, 2, "hi") },
		"push":    func() error { return tc.Trees.Push(ctx, "dir", "br") },
	}
	for name, write := range writes {
		if err := write(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		select {
		case event := <-sub.C:
			if event.Kind != events.KindDeliveryRecorded || event.Stage != "open-pr" || !strings.HasPrefix(event.Detail, "would ") {
				t.Fatalf("%s recorded %+v", name, event)
			}
		default:
			t.Fatalf("%s was not recorded", name)
		}
	}
}
