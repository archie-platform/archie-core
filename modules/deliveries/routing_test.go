package deliveries

import (
	"context"
	json "encoding/json/v2"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/deliveries/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

type memoryInserter struct {
	rows []store.Message
	seen map[string]int64
}

func (m *memoryInserter) Insert(_ context.Context, msg store.Message) (int64, bool, error) {
	if m.seen == nil {
		m.seen = map[string]int64{}
	}
	dedupe := msg.OrgID + "\x00" + msg.Channel + "\x00" + msg.Recipient + "\x00" + msg.Key
	if seq, ok := m.seen[dedupe]; ok {
		return seq, false, nil
	}
	seq := int64(len(m.rows) + 1)
	msg.Seq = seq
	m.seen[dedupe] = seq
	m.rows = append(m.rows, msg)
	return seq, true, nil
}

type deliveredCall struct {
	channel      string
	deliveryType string
	key          string
	payload      map[string]string
}

type fakeChannelSender struct {
	active map[string][]string
	sent   []deliveredCall
}

func (f *fakeChannelSender) DeliveringNames(_ context.Context, delivery string) []string {
	return f.active[delivery]
}

func (f *fakeChannelSender) DeliverTo(_ context.Context, channel, deliveryType string, raw []byte, key string) (string, error) {
	var body map[string]string
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", err
	}
	f.sent = append(f.sent, deliveredCall{channel: channel, deliveryType: deliveryType, key: key, payload: body})
	return channel + ":ext-1", nil
}

type fakeLinks map[string][]governance.ChannelLink

func (f fakeLinks) LinkedChannels(_ context.Context, accountID string, active ...string) ([]governance.ChannelLink, error) {
	var out []governance.ChannelLink
	for _, link := range f[accountID] {
		if len(active) == 0 || slices.Contains(active, link.Connector) {
			out = append(out, link)
		}
	}
	return out, nil
}

// TestAddressedMessagesRouteOnlyToLinkedChannels guards per-person routing in
// deliveries: addressed notifications, approval prompts, and answers route only
// to the addressee's linked channel identities (never broadcasting to other
// channels or when unlinked), while unaddressed messages continue to broadcast
// to every active message connector.
func TestAddressedMessagesRouteOnlyToLinkedChannels(t *testing.T) {
	links := fakeLinks{
		"alice": {
			{Connector: "telegram", Subject: "1001"},
		},
		"bob": {
			{Connector: "telegram", Subject: "2001"},
			{Connector: "slack", Subject: "U2001"},
		},
		"multi": {
			{Connector: "telegram", Subject: "3001"},
			{Connector: "telegram", Subject: "3002"},
			{Connector: "telegram", Subject: "3001"}, // duplicate ignored
		},
		"inactive-only": {
			{Connector: "matrix", Subject: "@u:example"},
		},
	}

	reqID := uuid.New()
	tests := []struct {
		name      string
		links     ChannelLinks
		send      func(*Module) error
		wantExt   []string // "channel:recipient"
		wantKeys  []string
		wantReqID bool
	}{
		{
			name:  "broadcast notification reaches every active channel with no recipient",
			links: links,
			send: func(m *Module) error {
				return m.Notify(t.Context(), Notification{Key: "n:1", Title: "Alert", Body: "Broadcast"})
			},
			wantExt:  []string{"telegram:", "slack:", "email:"},
			wantKeys: []string{"n:1", "n:1", "n:1"},
		},
		{
			name:  "addressed approval prompt reaches only the approver's linked channel",
			links: links,
			send: func(m *Module) error {
				return m.Ask(t.Context(), ApprovalRequest{
					RequestID: reqID, Key: "a:1", RecipientID: "alice",
					Title: "Approval needed", Body: "Restart web-1", ExpiresAt: time.Now().Add(time.Hour),
				})
			},
			wantExt:   []string{"telegram:1001"},
			wantKeys:  []string{"a:1:1001"},
			wantReqID: true,
		},
		{
			name:  "addressed notification reaches all of the addressee's linked channels",
			links: links,
			send: func(m *Module) error {
				return m.Notify(t.Context(), Notification{Key: "n:2", RecipientID: "bob", Title: "Escalated", Body: "Your turn"})
			},
			wantExt:  []string{"telegram:2001", "slack:U2001"},
			wantKeys: []string{"n:2:2001", "n:2:U2001"},
		},
		{
			name:  "multiple linked identities on one connector get distinct rows and idempotency keys",
			links: links,
			send: func(m *Module) error {
				return m.Notify(t.Context(), Notification{Key: "n:3", RecipientID: "multi", Title: "Expiry", Body: "Timed out"})
			},
			wantExt:  []string{"telegram:3001", "telegram:3002"},
			wantKeys: []string{"n:3:3001", "n:3:3002"},
		},
		{
			name:  "addressee with no linked external channel does not broadcast",
			links: links,
			send: func(m *Module) error {
				return m.Notify(t.Context(), Notification{Key: "n:4", RecipientID: "unlinked", Title: "Expiry", Body: "Timed out"})
			},
		},
		{
			name:  "addressee linked only to inactive channel does not broadcast",
			links: links,
			send: func(m *Module) error {
				return m.Notify(t.Context(), Notification{Key: "n:5", RecipientID: "inactive-only", Title: "Expiry", Body: "Timed out"})
			},
		},
		{
			name:  "addressed message without links lookup wired does not broadcast",
			links: nil,
			send: func(m *Module) error {
				return m.Ask(t.Context(), ApprovalRequest{RequestID: reqID, Key: "a:2", RecipientID: "alice", Title: "Approval"})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ins := &memoryInserter{}
			out := &ledger{}
			sender := &fakeChannelSender{
				active: map[string][]string{
					connectors.DeliveryMessage: {"telegram", "slack", "email"},
				},
			}
			m := &Module{
				orgID: "default", inserts: ins, outcomes: out, sender: sender,
				log: slog.New(slog.DiscardHandler),
			}
			m.UseAccess(&sequencedAccess{decisions: []governance.Decision{governance.Allowed()}})
			m.UseLinks(tt.links)

			if err := tt.send(m); err != nil {
				t.Fatalf("send: %v", err)
			}
			// Composer row is always written first.
			if len(ins.rows) == 0 || ins.rows[0].Channel != channelComposer {
				t.Fatalf("rows = %+v, want composer row first", ins.rows)
			}
			// Deliver every queued external row.
			for _, row := range ins.rows[1:] {
				row.Attempts = 1
				m.deliver(t.Context(), row)
			}
			var gotExt, gotKeys []string
			for _, call := range sender.sent {
				if call.deliveryType != connectors.DeliveryMessage {
					t.Fatalf("deliveryType = %q, want %q", call.deliveryType, connectors.DeliveryMessage)
				}
				gotExt = append(gotExt, call.channel+":"+call.payload["recipient"])
				gotKeys = append(gotKeys, call.key)
				if tt.wantReqID && call.payload["approval_request_id"] != reqID.String() {
					t.Fatalf("approval_request_id = %q, want %q", call.payload["approval_request_id"], reqID)
				}
			}
			if !slices.Equal(gotExt, tt.wantExt) {
				t.Fatalf("external deliveries = %q, want %q", gotExt, tt.wantExt)
			}
			if !slices.Equal(gotKeys, tt.wantKeys) {
				t.Fatalf("delivery keys = %q, want %q", gotKeys, tt.wantKeys)
			}
		})
	}
}
