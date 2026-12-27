package events

import (
	"log/slog"
	"testing"

	"filippo.io/age"

	"github.com/archie-platform/archie-core/internal/platform/seal"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
)

// TestSavedSourceSecretIsSetOnlyForHMAC guards the NOT NULL hmac_secret_sealed
// column: a nil secret is written as NULL and fails the save, so token and none
// sources must carry an empty, non-nil secret and only HMAC a sealed one.
func TestSavedSourceSecretIsSetOnlyForHMAC(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := seal.New(id.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := &Module{orgID: "org", sealer: sealer}

	tests := []struct {
		name       string
		verify     string
		wantSecret bool
	}{
		{"none", store.None, false},
		{"token", store.Token, false},
		{"hmac", store.HMAC, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set := SourceSettings{ //nolint:gosec // fixture secret to be sealed
				Connector: "c", Verification: tt.verify, HMACHeader: "X-Signature",
				HMACSecret: "not-a-real-secret",
			}
			src, _, err := m.sourceToSave(t.Context(), set, store.Source{ID: hookID}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if src.HMACSecretSealed == nil {
				t.Fatal("secret is nil, which the store writes as NULL")
			}
			if got := len(src.HMACSecretSealed) > 0; got != tt.wantSecret {
				t.Fatalf("secret set = %v, want %v", got, tt.wantSecret)
			}
		})
	}
}

// TestANewSourceTakesTheWebhookItsConnectorDeclares guards the settings an
// operator would otherwise copy out of a package by hand: GitHub's signature
// header and prefix come from its declaration, so a new source verifies the
// deliveries its sender actually posts. A stored source keeps the scheme it
// has, so an edit cannot switch it.
func TestANewSourceTakesTheWebhookItsConnectorDeclares(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := seal.New(id.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := &Module{
		orgID: "org", sealer: sealer, log: slog.New(slog.DiscardHandler),
		connectors: declaredEvents{caps: map[string]connectors.Capabilities{
			"github": {
				Webhook: &connectors.Webhook{
					Scheme: connectors.WebhookHMAC, Header: "X-Hub-Signature-256", Prefix: "sha256=",
				},
				KeyFields: []string{"owner", "repo", "number"},
			},
		}},
	}

	src, issued, err := m.sourceToSave(t.Context(), SourceSettings{Connector: "github"}, store.Source{ID: hookID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if src.Verification != store.HMAC {
		t.Fatalf("verification = %q, want the declared scheme", src.Verification)
	}
	if src.HMACHeader != "X-Hub-Signature-256" || src.HMACPrefix != "sha256=" {
		t.Errorf("signature = %q %q, want the declared header and prefix", src.HMACHeader, src.HMACPrefix)
	}
	if got := string(src.KeyFields); got != `["owner","repo","number"]` {
		t.Errorf("key_fields = %s, want the declared key fields", got)
	}
	if issued.secret == "" || len(src.HMACSecretSealed) == 0 {
		t.Error("no signing secret was generated and sealed")
	}

	stored := store.Source{ID: hookID, Verification: store.Token, TokenSHA256: "hash"}
	src, issued, err = m.sourceToSave(t.Context(), SourceSettings{Connector: "github"}, stored, &stored)
	if err != nil {
		t.Fatal(err)
	}
	if src.Verification != store.Token || issued.token != "" {
		t.Errorf("verification = %q, want the stored token scheme", src.Verification)
	}
}
