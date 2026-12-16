package connectors

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors/internal/catalogue"
	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors/packages/vault"
)

// TestCatalogueRegistersScript guards the catalogue trust boundary: the
// fetched package must match the signed manifest and compile before storage.
func TestCatalogueRegistersScript(t *testing.T) {
	for _, tc := range []struct {
		name, manifest, source string
		wantError              bool
	}{
		{name: "valid", manifest: scriptedManifest, source: scriptedSource},
		{name: "different manifest", manifest: `{"name":"other","version":"1.0.0"}`, source: scriptedSource, wantError: true},
		{name: "invalid script", manifest: scriptedManifest, source: "invalid !!!", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bundle, err := json.Marshal(struct {
				Manifest json.RawMessage `json:"manifest"`
				Script   string          `json:"script"`
			}{json.RawMessage(tc.manifest), tc.source})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "bundle"), bundle, 0o600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(bundle)
			raw, err := json.Marshal(map[string]any{
				"version": "1.0.0", "artifact": "bundle", "digest": hex.EncodeToString(sum[:]),
				"manifest": json.RawMessage(scriptedManifest),
				"grants":   map[string]any{"credentials": []string{"token"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var v catalogue.Version
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatal(err)
			}
			m := &Module{store: &fakeRegistry{}, log: slog.New(slog.DiscardHandler), scripts: script.New(script.DefaultLimits), fetcher: catalogue.NewFetcher(t.TempDir())}
			_, stored, err := m.register(t.Context(), catalogueSnapshot{location: filepath.Join(dir, "catalogue.json")}, catalogue.Entry{Name: "demo", Contract: store.ContractConnector}, v)
			if tc.wantError {
				if err == nil {
					t.Fatal("accepted a mismatched or invalid script")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(stored.Manifest) == 0 || string(stored.Script) != scriptedSource {
				t.Fatalf("script not stored: manifest length %d, script length %d", len(stored.Manifest), len(stored.Script))
			}
		})
	}
}

// TestDefaultEgressUsesConcreteDeclaredHosts guards the marketplace install
// path: an operator who names no host gets the hosts the version declares,
// and a package granting only "*" has to be asked for one, since a wildcard is
// never an installation's grant.
func TestDefaultEgressUsesConcreteDeclaredHosts(t *testing.T) {
	tests := []struct {
		name    string
		granted []string
		want    []string
		wantErr bool
	}{
		{name: "concrete hosts become the default", granted: []string{"api.example.test", "*"}, want: []string{"api.example.test"}},
		{name: "a wildcard alone needs the operator", granted: []string{"*"}, wantErr: true},
		{name: "no granted host grants no network", granted: nil, want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := defaultEgress(catalogue.Grants{Egress: tt.granted})
			if tt.wantErr {
				if err == nil {
					t.Fatalf("defaultEgress(%v) = %v, want an error naming the hosts", tt.granted, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("defaultEgress(%v) error = %v", tt.granted, err)
			}
			if len(got) != len(tt.want) || (len(got) > 0 && got[0] != tt.want[0]) {
				t.Fatalf("defaultEgress(%v) = %v, want %v", tt.granted, got, tt.want)
			}
		})
	}
}

// TestCatalogueRegistersSecretEngine ensures the scripted secret engine can
// be installed without allowing the legacy executable contract.
func TestCatalogueRegistersSecretEngine(t *testing.T) {
	bundle, err := json.Marshal(struct {
		Manifest json.RawMessage `json:"manifest"`
		Script   string          `json:"script"`
	}{vault.Manifest(), string(vault.Script())})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bundle"), bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bundle)
	v := catalogue.Version{Version: "0.1.0", Artifact: "bundle", Digest: hex.EncodeToString(sum[:]), Manifest: vault.Manifest()}
	m := &Module{store: &fakeRegistry{}, log: slog.New(slog.DiscardHandler), scripts: script.New(script.DefaultLimits), fetcher: catalogue.NewFetcher(t.TempDir())}
	_, stored, err := m.register(t.Context(), catalogueSnapshot{location: filepath.Join(dir, "catalogue.json")}, catalogue.Entry{Name: "vault", Contract: store.ContractSecretEngine}, v)
	if err != nil {
		t.Fatal(err)
	}
	if string(stored.Script) != string(vault.Script()) {
		t.Fatal("vault script wasn't stored")
	}
}

// TestScriptVersionHasSourceIndependentIdentity guards re-registration from an
// offline mirror of the same signed script package.
func TestScriptVersionHasSourceIndependentIdentity(t *testing.T) {
	bundle, err := json.Marshal(struct {
		Manifest json.RawMessage `json:"manifest"`
		Script   string          `json:"script"`
	}{json.RawMessage(scriptedManifest), scriptedSource})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "bundle")
	if err := os.WriteFile(path, bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	m := &Module{scripts: script.New(script.DefaultLimits)}
	v := catalogue.Version{Version: "1.0.0", Manifest: json.RawMessage(scriptedManifest)}
	stored := store.Version{Path: path, CatalogueDigest: "oci-manifest-digest"}
	if err := m.registerScript(t.Context(), catalogue.Entry{Name: "demo", Contract: store.ContractConnector}, &v, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.CatalogueDigest != "" {
		t.Fatal("script identity depends on the catalogue transport")
	}
}

// TestCatalogueDialChangesNeedApproval prevents automatic updates from
// granting a script new network targets without an operator accepting them.
func TestCatalogueDialChangesNeedApproval(t *testing.T) {
	oldManifest := scriptedManifest
	newManifest := strings.Replace(scriptedManifest, `"grants": {`, `"grants": {"dial":[{"host":"example.test","port":1234}],`, 1)
	bundle, err := json.Marshal(struct {
		Manifest json.RawMessage `json:"manifest"`
		Script   string          `json:"script"`
	}{json.RawMessage(newManifest), scriptedSource})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bundle"), bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bundle)
	id := uuid.New()
	old := store.Version{ID: id, Version: "0.9.0", Manifest: []byte(oldManifest), Accepted: []byte(`{"credentials":["token"]}`)}
	pv := packageVersions{pkg: store.Package{Name: "demo", Contract: store.ContractConnector, DefaultVersion: uuid.NullUUID{UUID: id, Valid: true}}, versions: []store.Version{old}}
	entry, err := (catalogue.Entry{Name: "demo", Contract: store.ContractConnector, Versions: []catalogue.Version{{
		Version: "1.0.0", Artifact: "bundle", Digest: hex.EncodeToString(sum[:]), Manifest: json.RawMessage(newManifest),
	}}}).Normalised()
	if err != nil {
		t.Fatal(err)
	}
	m := &Module{store: &fakeRegistry{}, log: slog.New(slog.DiscardHandler), scripts: script.New(script.DefaultLimits), fetcher: catalogue.NewFetcher(t.TempDir())}
	ver, err := m.offer(t.Context(), catalogue.Document{Extensions: []catalogue.Entry{entry}}, catalogueSnapshot{location: filepath.Join(dir, "catalogue.json")}, pv, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if len(ver.Accepted) > 0 {
		t.Fatal("automatically accepted a new dial target")
	}
}

// TestCatalogueMigrationNeedsApproval prevents an automatic binary-to-script
// update from changing an installation before its settings are reviewed.
func TestCatalogueMigrationNeedsApproval(t *testing.T) {
	bundle, err := json.Marshal(struct {
		Manifest json.RawMessage `json:"manifest"`
		Script   string          `json:"script"`
	}{json.RawMessage(scriptedManifest), scriptedSource})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bundle"), bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bundle)
	entry, err := (catalogue.Entry{Name: "demo", Contract: store.ContractConnector, Versions: []catalogue.Version{{
		Version: "1.0.0", Artifact: "bundle", Digest: hex.EncodeToString(sum[:]), Manifest: json.RawMessage(scriptedManifest),
	}}}).Normalised()
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	old := store.Version{ID: id, Version: "0.9.0", Accepted: []byte(`{"credentials":["token"]}`)}
	pv := packageVersions{pkg: store.Package{Name: "demo", Contract: store.ContractConnector, DefaultVersion: uuid.NullUUID{UUID: id, Valid: true}}, versions: []store.Version{old}}
	m := &Module{store: &fakeRegistry{}, log: slog.New(slog.DiscardHandler), scripts: script.New(script.DefaultLimits), fetcher: catalogue.NewFetcher(t.TempDir())}
	ver, err := m.offer(t.Context(), catalogue.Document{Extensions: []catalogue.Entry{entry}}, catalogueSnapshot{location: filepath.Join(dir, "catalogue.json")}, pv, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if len(ver.Accepted) > 0 {
		t.Fatal("automatically accepted a binary-to-script migration")
	}
}

// TestScriptInstallationRespectsAcceptedGrants guards the catalogue boundary:
// concrete hosts and credential slots must be covered by the accepted script.
func TestScriptInstallationRespectsAcceptedGrants(t *testing.T) {
	a := store.Installed{Managed: true, Manifest: []byte(scriptedManifest), Accepted: []byte(`{"egress":["*"],"credentials":["api.token"],"dial":[{"host":"allowed.test","port":22,"protocol":"ssh"}]}`)}
	for _, tc := range []struct {
		name    string
		req     InstallationRequest
		wantErr bool
	}{
		{name: "declared credential slot and selected host", req: InstallationRequest{Egress: []string{"api.github.com"}, Credentials: map[string]string{"api": "github"}}},
		{name: "undeclared credential slot", req: InstallationRequest{Egress: []string{"api.github.com"}, Credentials: map[string]string{"other": "github"}}, wantErr: true},
		{name: "accepted dial target", req: InstallationRequest{Dial: []pkghost.DialTarget{{Host: "allowed.test", Port: 22, Protocol: "ssh", HostKey: "SHA256:test"}}}},
		{name: "unaccepted dial target", req: InstallationRequest{Dial: []pkghost.DialTarget{{Host: "other.test", Port: 22, Protocol: "ssh", HostKey: "SHA256:test"}}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkAccepted(a, tc.req)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %t", err, tc.wantErr)
			}
			if len(tc.req.Dial) > 0 {
				a.Dial, err = json.Marshal(tc.req.Dial)
				if err != nil {
					t.Fatal(err)
				}
				if err = checkVersionGrants(a); (err != nil) != tc.wantErr {
					t.Fatalf("promotion error = %v, want error %t", err, tc.wantErr)
				}
			}
		})
	}
}

// TestInstallationEgressRefusesWildcard guards the accepted-host boundary: a
// manifest may grant "*", but an installation names the concrete hosts its
// script fetches from, since a wildcard host never starts.
func TestInstallationEgressRefusesWildcard(t *testing.T) {
	for _, tc := range []struct {
		name    string
		hosts   []string
		wantErr bool
	}{
		{name: "concrete hosts", hosts: []string{"api.github.com", "hooks.example.test"}},
		{name: "empty", hosts: nil},
		{name: "wildcard", hosts: []string{"*"}, wantErr: true},
		{name: "domain wildcard", hosts: []string{"*.example.test"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkEgress(tc.hosts); (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %t", err, tc.wantErr)
			}
		})
	}
}

// TestDefaultCatalogueSourceKeepsItsGeneration guards source reset: the
// built-in catalogue replaced the stored source with generation zero, so the
// freshness update matched no row and every read was refused as stale.
func TestDefaultCatalogueSourceKeepsItsGeneration(t *testing.T) {
	m := &Module{}
	got := m.effectiveSource(store.Source{Generation: 4})
	if got.Generation != 4 {
		t.Fatalf("generation = %d, want the stored generation", got.Generation)
	}
	if got.Location == "" || got.PublicKey == "" {
		t.Fatalf("default source = %+v, want the built-in location and key", got)
	}
}
