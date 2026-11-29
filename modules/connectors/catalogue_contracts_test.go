package connectors

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors/internal/catalogue"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// TestCatalogueInstallsEveryPackageContract guards the contract gate on a
// catalogue install: a connector and a guard are packages, so a catalogue
// serves both and installing one registers it. Only an entry that is
// configuration rather than a package is refused, naming its contract.
func TestCatalogueInstallsEveryPackageContract(t *testing.T) {
	tests := []struct {
		contract string
		refused  bool
	}{
		{contract: store.ContractSecretEngine},
		{contract: store.ContractConnector},
		{contract: store.ContractGuard},
		{contract: store.ContractMCP, refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.contract, func(t *testing.T) {
			dir := t.TempDir()
			artifact := tt.contract + "-1.0.0"
			body := []byte("package artefact")
			if err := os.WriteFile(filepath.Join(dir, artifact), body, 0o600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(body)
			m := &Module{
				store: &fakeRegistry{}, log: slog.New(slog.DiscardHandler), archieRelease: "dev",
				fetcher: catalogue.NewFetcher(t.TempDir()),
			}
			source := catalogueSnapshot{location: filepath.Join(dir, "catalogue.json")}
			entry := catalogue.Entry{Name: tt.contract + "-pkg", Contract: tt.contract}
			version := catalogue.Version{Version: "1.0.0", Artifact: artifact, Digest: hex.EncodeToString(sum[:])}
			_, _, err := m.register(t.Context(), source, entry, version)
			switch {
			case tt.refused && err == nil:
				t.Fatal("registered an entry a catalogue doesn't install")
			case tt.refused && !strings.Contains(err.Error(), "doesn't install"):
				t.Fatalf("error = %v, want it to name the contract", err)
			case !tt.refused && err != nil:
				t.Fatalf("register %s: %v", tt.contract, err)
			}
		})
	}
}
