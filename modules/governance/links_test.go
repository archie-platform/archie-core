package governance

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/archie-platform/archie-core/modules/governance/internal/store"
)

type fakeLinkableChannels []string

func (f fakeLinkableChannels) LinkableChannels(context.Context) ([]string, error) { return f, nil }

func (fakeLinkableChannels) LinkURL(context.Context, string, string) (string, error) {
	return "", nil
}

// TestLinkedChannelsResolvesOnlyActiveUsers guards per-person channel link
// resolution: active user accounts return their linked subjects for the
// requested (or linkable) connectors, while empty, unknown, suspended, and
// non-user identities return no links.
func TestLinkedChannelsResolvesOnlyActiveUsers(t *testing.T) {
	identities := map[IdentityID]Identity{
		"alice":     {ID: "alice", Kind: KindUser, Lifecycle: LifecycleActive},
		"suspended": {ID: "suspended", Kind: KindUser, Lifecycle: LifecycleSuspended},
		"bot":       {ID: "bot", Kind: KindBot, Lifecycle: LifecycleActive},
	}
	subjects := map[string]map[string][]store.SubjectRow{
		"alice": {
			"telegram": {{Issuer: "telegram", Subject: "tg-1001", Name: "@alice"}},
			"slack":    {{Issuer: "slack", Subject: "U-alice", Name: "alice"}},
		},
		"suspended": {
			"telegram": {{Issuer: "telegram", Subject: "tg-9999"}},
		},
		"bot": {
			"telegram": {{Issuer: "telegram", Subject: "tg-bot"}},
		},
	}
	get := func(_ context.Context, id IdentityID) (Identity, error) {
		v, ok := identities[id]
		if !ok {
			return Identity{}, ErrIdentityNotFound
		}
		return v, nil
	}
	list := func(_ context.Context, id, issuer string) ([]store.SubjectRow, error) {
		return subjects[id][issuer], nil
	}
	tests := []struct {
		name       string
		accountID  string
		connectors []string
		want       []string
	}{
		{name: "active user filtered to explicit connectors", accountID: "alice", connectors: []string{"telegram"}, want: []string{"telegram:tg-1001"}},
		{name: "active user across default linkable channels", accountID: "alice", want: []string{"telegram:tg-1001", "slack:U-alice"}},
		{name: "empty account returns no links", accountID: "", connectors: []string{"telegram"}},
		{name: "unknown account returns no links", accountID: "nobody", connectors: []string{"telegram"}},
		{name: "suspended user returns no links", accountID: "suspended", connectors: []string{"telegram"}},
		{name: "bot identity returns no links", accountID: "bot", connectors: []string{"telegram"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			links, err := linkedChannels(t.Context(), get, fakeLinkableChannels{"telegram", "slack"}, list, tt.accountID, tt.connectors)
			if err != nil {
				t.Fatalf("linkedChannels: %v", err)
			}
			var got []string
			for _, l := range links {
				got = append(got, l.Connector+":"+l.Subject)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("links = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestLinkCodeLinksOnlyOnceToItsIssuer guards linking a channel account: a
// code works once, before it expires, for the connector it was issued for and
// for an active account, and a channel account that another account already
// holds is never moved to the issuer.
func TestLinkCodeLinksOnlyOnceToItsIssuer(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	fresh := linkCode{account: "alice", issuer: "telegram", expiresAt: now.Add(time.Minute), active: true}
	tests := []struct {
		name     string
		code     linkCode
		issuer   string
		linkedTo string
		want     error
	}{
		{name: "a fresh code links", code: fresh, issuer: "telegram"},
		{name: "a channel account already linked to the issuer links again", code: fresh, issuer: "telegram", linkedTo: "alice"},
		{name: "a used code is refused", code: func() linkCode { c := fresh; c.used = true; return c }(), issuer: "telegram", want: ErrLinkCode},
		{name: "an expired code is refused", code: func() linkCode { c := fresh; c.expiresAt = now; return c }(), issuer: "telegram", want: ErrLinkCode},
		{name: "a code for another connector is refused", code: fresh, issuer: "slack", want: ErrLinkCode},
		{name: "a suspended account's code is refused", code: func() linkCode { c := fresh; c.active = false; return c }(), issuer: "telegram", want: ErrLinkCode},
		{name: "a channel account held by another account is refused", code: fresh, issuer: "telegram", linkedTo: "bob", want: ErrLinkTaken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.code.redeem(tt.issuer, tt.linkedTo, now); !errors.Is(err, tt.want) {
				t.Fatalf("redeem = %v, want %v", err, tt.want)
			}
		})
	}
}
