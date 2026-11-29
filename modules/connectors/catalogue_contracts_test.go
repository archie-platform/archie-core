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
// serves both and installing one registers it. A secret engine is refused
// because core runs the age engine in process, and an MCP server because it is
// configuration rather than a package, each with its own reason.
func TestCatalogueInstallsEveryPackageContract(t *testing.T) {
	tests := []struct {
		contract string
		refused  string
	}{
		{contract: store.ContractConnector},
		{contract: store.ContractGuard},
		{contract: store.ContractSecretEngine, refused: "secret engine"},
		{contract: store.ContractMCP, refused: "doesn't install"},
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
			case tt.refused != "" && err == nil:
				t.Fatalf("registered %s, want it refused", tt.contract)
			case tt.refused != "" && !strings.Contains(err.Error(), tt.refused):
				t.Fatalf("error = %v, want it to say %q", err, tt.refused)
			case tt.refused == "" && err != nil:
				t.Fatalf("register %s: %v", tt.contract, err)
			}
		})
	}
}
