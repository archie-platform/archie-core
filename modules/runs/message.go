package runs

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Messenger delivers text to one chat on a messaging channel.
type Messenger interface {
	Send(ctx context.Context, channel, chatID, text, key string) error
}

// messageSettings send an authored message.
type messageSettings struct {
	ID      string `json:"id,omitzero"`
	Channel string `json:"channel" jsonschema:"the messaging channel to send through"`
	ChatID  string `json:"chat_id" jsonschema:"the channel's identifier for the chat"`
	Text    string `json:"text" jsonschema:"the message to send"`
}

func (s messageSettings) valid() error {
	if strings.TrimSpace(s.Channel) == "" || strings.TrimSpace(s.ChatID) == "" || strings.TrimSpace(s.Text) == "" {
		return errors.New("channel, chat_id and text are required")
	}
	return nil
}

// runMessage sends the message. A dry run records it without sending.
func runMessage(d Deps, rc *Context, _ *progress, _ string, s messageSettings) (StepResult, error) {
	if err := s.valid(); err != nil {
		return StepResult{}, err
	}
	res := StepResult{Summary: s.Text, Target: &Target{Kind: s.Channel, ID: s.ChatID}}
	if rc.Dry() {
		_, err := rc.Step("send-skipped", func(context.Context, string) (string, error) {
			return fmt.Sprintf("send to %s chat %s: %s", s.Channel, s.ChatID, s.Text), nil
		})
		return res, err
	}
	_, err := rc.Step("send", func(ctx context.Context, key string) (bool, error) {
		return true, d.Messenger.Send(ctx, s.Channel, s.ChatID, s.Text, key)
	})
	return res, err
}
