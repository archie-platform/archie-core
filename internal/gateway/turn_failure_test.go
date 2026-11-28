package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/samcharles93/ai-sdk/chat"

	"github.com/archie-platform/archie-core/internal/domain/messaging"
)

// A failed turn shows the reader what to do, never the provider's response
// body or the error's wrapping.
func TestStreamedTurnFailureHidesCause(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  string
	}{
		{name: "spending cap", cause: chat.ErrRateLimited, want: "rate limit or spending cap"},
		{name: "bad key", cause: chat.ErrAuthFailed, want: "credentials"},
		{name: "unknown", cause: errors.New("dial tcp 10.0.0.1:5432: refused"), want: "Archie couldn't reply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Errorf(`llm chat stream: gemini: status 429: {"message":"https://ai.studio/spend"}: %w`, tc.cause)
			router := &Router{LLMStream: func(context.Context, Inbound, TurnStream) (string, error) { return "", raw }}
			adapter := &LocalChatAdapter{Router: router}
			events := make(chan ChatEvent, 32)
			go adapter.runStreamedTurn(context.Background(), Inbound{Message: messaging.Message{Text: "hi"}}, "s1", events)
			for event := range events {
				if event.Kind != "error" {
					continue
				}
				for _, leak := range []string{"gemini", "429", "ai.studio", "10.0.0.1", "llm chat stream"} {
					if strings.Contains(event.Text, leak) {
						t.Fatalf("error text %q exposes %q", event.Text, leak)
					}
				}
				if !strings.Contains(event.Text, tc.want) {
					t.Fatalf("error text %q, want it to mention %q", event.Text, tc.want)
				}
				return
			}
			t.Fatal("no error event")
		})
	}
}
