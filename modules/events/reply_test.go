package events

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/approvals"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

// hungChannel is a channel that never answers: each send waits until its
// context ends.
type hungChannel struct {
	noEcho
	sent chan string
}

func (h hungChannel) Send(ctx context.Context, _, chatID, text, _ string) error {
	h.sent <- chatID + " " + text
	<-ctx.Done()
	return ctx.Err()
}

type unlinkedAnswers struct{ *fakeChangeAnswers }

func (unlinkedAnswers) Settle(context.Context, uuid.UUID, governance.Subject, string, bool) (bool, error) {
	return false, approvals.ErrUnlinked
}

type linkPage struct{}

func (linkPage) CompleteLink(context.Context, string, string, string, string) (governance.Identity, error) {
	return governance.Identity{}, nil
}

func (linkPage) LinkingURL(context.Context) (string, error) {
	return "https://archie.example/link", nil
}

// TestDispatchRepliesAfterCommit guards the dispatch transaction against a
// channel that stops answering: the reply to an unlinked account's answer must
// wait until the dispatch has committed, and must give up at its deadline. It
// used to be sent inside the transaction with no deadline, so one hung channel
// stopped dispatch for every event.
func TestDispatchRepliesAfterCommit(t *testing.T) {
	channel := hungChannel{sent: make(chan string, 1)}
	m := &Module{
		reader:     oneSource{connector: "telegram"},
		answers:    unlinkedAnswers{&fakeChangeAnswers{}},
		links:      linkPage{},
		deliveries: channel,
		log:        slog.New(slog.DiscardHandler),
	}
	e := store.Event{
		ID: uuid.New(), OrgID: "default", SourceID: hookSource, DeclaredEventType: answerType,
		Fields: []byte(`{"request_id":"` + uuid.NewString() + `","approved":true,"by":"telegram:1001","chat_id":"55"}`),
	}

	dispatched := make(chan error, 1)
	go func() {
		_, err := m.dispatch(t.Context(), nil, e)
		dispatched <- err
	}()
	select {
	case err := <-dispatched:
		if err != nil {
			t.Fatalf("dispatch: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("dispatch waited on the channel while its transaction was open")
	}
	if len(m.afterCommit) != 1 {
		t.Fatalf("after-commit work = %d, want the reply", len(m.afterCommit))
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	replied := make(chan struct{})
	go func() {
		m.afterCommit[0](ctx)
		close(replied)
	}()
	select {
	case <-replied:
	case <-time.After(time.Second):
		t.Fatal("the reply outlived its deadline")
	}
	if got := <-channel.sent; !strings.HasPrefix(got, "55 ") || !strings.Contains(got, "https://archie.example/link") {
		t.Fatalf("reply = %q, want the linking page sent to chat 55", got)
	}
}
