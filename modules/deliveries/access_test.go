package deliveries

import (
	"context"
	json "encoding/json/v2"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/deliveries/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

// sequencedAccess answers each Authorize with the next decision, the last one
// repeating, and records what was asked.
type sequencedAccess struct {
	decisions []governance.Decision
	asked     []string
}

func (s *sequencedAccess) Authorize(_ context.Context, p governance.Principal, a governance.Action, r governance.Resource, _ governance.AccessContext) governance.Decision {
	s.asked = append(s.asked, string(p.IdentityID)+" "+string(a)+" "+string(r.Kind)+" "+r.ID)
	d := s.decisions[0]
	if len(s.decisions) > 1 {
		s.decisions = s.decisions[1:]
	}
	return d
}

// ledger records each attempt's outcome by kind.
type ledger struct{ outcomes []string }

func (l *ledger) Sent(context.Context, int64, int, string, time.Duration) error {
	l.outcomes = append(l.outcomes, "sent")
	return nil
}

func (l *ledger) Failed(_ context.Context, _ int64, _ int, reason string, _ time.Duration) error {
	l.outcomes = append(l.outcomes, "failed: "+reason)
	return nil
}

func (l *ledger) GaveUp(_ context.Context, _ int64, _ int, reason string, _ time.Duration) error {
	l.outcomes = append(l.outcomes, "gave up: "+reason)
	return nil
}

// channelLookups counts the sends a worker tried: it has no connector running,
// so a send that was attempted fails and a send that was refused never looks.
type channelLookups struct{ looked int }

func (c *channelLookups) Delivering(context.Context, string) []*connectors.Connector { return nil }

func (c *channelLookups) Get(context.Context, string) (*connectors.Connector, bool) {
	c.looked++
	return nil, false
}

// TestDeliveryIsAuthorizedOnEveryAttempt guards that a queued message is sent
// only while the workload principal may still deliver on its channel. Each
// attempt, including a retry after a backoff or a restart, asks again: a
// revoked grant marks the message failed, and a chain that can't decide leaves
// it queued for its next attempt instead of dropping it.
func TestDeliveryIsAuthorizedOnEveryAttempt(t *testing.T) {
	allowed, revoked, unavailable := governance.Allowed(), governance.DeniedAt(governance.LevelOrg, []string{"org-workload"}), governance.Unavailable()
	tests := []struct {
		name         string
		decisions    []governance.Decision
		unwired      bool
		attempts     int
		wantSends    int
		wantOutcomes []string
	}{
		{name: "an allowed attempt is sent", decisions: []governance.Decision{allowed}, attempts: 1, wantSends: 1, wantOutcomes: []string{"failed: connector \"slack\" isn't running"}},
		{name: "a revoked grant fails the message", decisions: []governance.Decision{revoked}, attempts: 1, wantOutcomes: []string{"gave up: " + connectors.ErrRejected.Error() + ": " + governance.ErrDenied.Error() + ": deliver delivery slack"}},
		{name: "a retry after revocation is refused", decisions: []governance.Decision{allowed, revoked}, attempts: 2, wantSends: 1, wantOutcomes: []string{"failed: connector \"slack\" isn't running", "gave up: " + connectors.ErrRejected.Error() + ": " + governance.ErrDenied.Error() + ": deliver delivery slack"}},
		{name: "an undecidable chain leaves the message queued", decisions: []governance.Decision{unavailable}, attempts: 3},
		{name: "no policy wired leaves the message queued", unwired: true, attempts: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			access, out, channels := &sequencedAccess{decisions: tt.decisions}, &ledger{}, &channelLookups{}
			m := &Module{outcomes: out, channels: channels, log: slog.New(slog.DiscardHandler)}
			if !tt.unwired {
				m.UseAccess(access)
			}
			for range tt.attempts {
				m.deliver(t.Context(), store.Message{Seq: 1, ID: uuid.New(), Channel: "slack", Attempts: 1})
			}
			if channels.looked != tt.wantSends {
				t.Fatalf("sends tried = %d, want %d", channels.looked, tt.wantSends)
			}
			if !slices.Equal(out.outcomes, tt.wantOutcomes) {
				t.Fatalf("outcomes = %q, want %q", out.outcomes, tt.wantOutcomes)
			}
			for _, call := range access.asked {
				if !strings.HasPrefix(call, "workload deliver delivery ") {
					t.Fatalf("asked %q, want the workload principal to deliver", call)
				}
			}
		})
	}
}

func TestOpenChangeRequestFailsWithoutConnectorAndFormatsPayloads(t *testing.T) {
	m := &Module{channels: &channelLookups{}, log: slog.New(slog.DiscardHandler)}
	if err := m.OpenChangeRequest(t.Context(), ChangeRequest{
		RunID:            uuid.New(),
		RequestID:        uuid.New(),
		Key:              "step:1",
		ShortDescription: "Restart prod app",
		Description:      "Verdict summary",
	}); err == nil || !strings.Contains(err.Error(), "no running connector") {
		t.Fatalf("OpenChangeRequest without connector = %v, want missing connector error", err)
	}

	kind, raw, err := deliveryPayload(store.Message{
		Kind:  KindChangeRequest,
		Title: "Short summary",
		Body:  "Full action details",
	})
	if err != nil || kind != connectors.DeliveryChangeRequest {
		t.Fatalf("deliveryPayload(change_request) = (%q, %v)", kind, err)
	}
	var cr map[string]string
	if err := json.Unmarshal(raw, &cr); err != nil || cr["short_description"] != "Short summary" || cr["description"] != "Full action details" {
		t.Fatalf("unexpected change_request payload: %s (%v)", raw, err)
	}

	kind, raw, err = deliveryPayload(store.Message{
		Kind:  KindChangeRequestWithdraw,
		Title: "approval timed out",
		Body:  "step:1:change_request",
	})
	if err != nil || kind != connectors.DeliveryChangeRequestWithdraw {
		t.Fatalf("deliveryPayload(change_request_withdraw) = (%q, %v)", kind, err)
	}
	var wd map[string]string
	if err := json.Unmarshal(raw, &wd); err != nil || wd["key"] != "step:1:change_request" || wd["reason"] != "approval timed out" {
		t.Fatalf("unexpected change_request_withdraw payload: %s (%v)", raw, err)
	}
}
