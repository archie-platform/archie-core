package nats

import (
	"context"
	"fmt"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/archie-platform/archie-core/internal/eventbus"
	"github.com/archie-platform/archie-core/internal/natsrpc"
)

// Fetch returns the next message, or eventbus.ErrNoMessage when the poll
// times out.
func (c *Client) Fetch(ctx context.Context) (eventbus.Message, error) {
	if _, err := c.connection(); err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}

	batch, err := c.consumer.Fetch(1, jetstream.FetchMaxWait(c.cfg.PollTimeout))
	if err != nil {
		return nil, fmt.Errorf("fetch from %s: %w", c.cfg.ConsumerName, err)
	}

	for msg := range batch.Messages() {
		if msg == nil {
			continue
		}
		// Honour cancellation: return the message unacked so JetStream
		// redelivers it rather than losing it to a shutting-down daemon.
		if err := ctx.Err(); err != nil {
			c.settle(ctx, "nak", msg.Nak)
			return nil, fmt.Errorf("fetch from %s: %w", c.cfg.ConsumerName, err)
		}
		return message{msg: msg}, nil
	}

	if err := batch.Error(); err != nil {
		return nil, fmt.Errorf("fetch batch from %s: %w", c.cfg.ConsumerName, err)
	}
	return nil, eventbus.ErrNoMessage
}

// settle runs one ack or nak. A failure leaves the message for JetStream to
// redeliver, so it is logged rather than returned.
func (c *Client) settle(ctx context.Context, how string, fn func() error) {
	if err := fn(); err != nil {
		c.log.WarnContext(ctx, "settle message", "how", how, "err", err)
	}
}

// Subscribe delivers messages matching filterSubject to handle until ctx is
// done. It exists so callers do not need the SDK's consume machinery; handle
// receives the same boundary type as Fetch.
func (c *Client) Subscribe(ctx context.Context, filterSubject string, handle func(eventbus.Message) error) error {
	if _, err := c.connection(); err != nil {
		return fmt.Errorf("subscribe %s: %w", filterSubject, err)
	}

	consumer, err := c.stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		FilterSubject: filterSubject,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       c.cfg.AckWait,
		MaxDeliver:    c.cfg.MaxDeliver,
	})
	if err != nil {
		return fmt.Errorf("subscribe %s: %w", filterSubject, err)
	}

	consumeCtx, err := consumer.Consume(func(msg jetstream.Msg) {
		_, span := natsrpc.StartConsumer(ctx, msg.Subject(), msg.Headers())
		defer span.End()
		if err := handle(message{msg: msg}); err != nil {
			span.RecordError(err)
			c.log.ErrorContext(ctx, "message handler failed",
				"subject", msg.Subject(), "error", err)
			c.settle(ctx, "nak", msg.Nak)
			return
		}
		if err := msg.Ack(); err != nil {
			c.log.ErrorContext(ctx, "ack failed", "subject", msg.Subject(), "error", err)
		}
	})
	if err != nil {
		return fmt.Errorf("consume %s: %w", filterSubject, err)
	}
	defer consumeCtx.Stop()

	<-ctx.Done()
	return nil
}
