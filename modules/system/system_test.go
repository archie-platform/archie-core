package system

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// TestBootstrapServesNoCredentialOrHost guards the bootstrap view's boundary: an
// operator's session may read which token is in force and whether credentials can
// be sealed, but never a fragment of a token hash or an internal host. Both were
// served once, and the dashboard printed them.
func TestBootstrapServesNoCredentialOrHost(t *testing.T) {
	const seedHash = "9f2b41c8de5a6b7c8d9e0f1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e"
	m := New(Bootstrap{Sealing: true}, seedHash, slog.New(slog.DiscardHandler))
	reply, err := m.getBootstrap(context.Background(), &struct{}{})
	if err != nil {
		t.Fatalf("getBootstrap: %v", err)
	}
	raw, err := json.Marshal(reply.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	for _, leaked := range []string{seedHash[:8], "hash_prefix", "database_host", "\"listen\"", "schemas"} {
		if strings.Contains(body, leaked) {
			t.Errorf("the bootstrap view carries %q: %s", leaked, body)
		}
	}
	for _, kept := range []string{"admin_token_set", "admin_token_source", "sealing_identity_set"} {
		if !strings.Contains(body, kept) {
			t.Errorf("the bootstrap view lost %q, which an operator acts on: %s", kept, body)
		}
	}
}
