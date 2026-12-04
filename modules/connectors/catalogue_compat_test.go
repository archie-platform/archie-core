package connectors

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	json "encoding/json/v2"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors/internal/catalogue"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// TestPackageVersionSettingsRetainNestedSchema guards catalogue and package
// version responses against dropping recursive host-row fields.
func TestPackageVersionSettingsRetainNestedSchema(t *testing.T) {
	item := catalogue.SettingItem{Type: SettingObject, Fields: []catalogue.Setting{{Key: "address", Label: "Address", Required: true}}}
	catalogueSchema := catalogueSettings([]catalogue.Setting{{Key: "hosts", Label: "Hosts", Type: SettingList, Items: &item}})
	if len(catalogueSchema) != 1 || catalogueSchema[0].Items == nil || len(catalogueSchema[0].Items.Fields) != 1 || catalogueSchema[0].Items.Fields[0].Key != "address" {
		t.Fatalf("catalogue settings = %+v", catalogueSchema)
	}

	raw, err := json.Marshal(catalogueSchema)
	if err != nil {
		t.Fatal(err)
	}
	view := versionView(store.Version{Settings: raw}, store.Package{}, nil)
	if len(view.Settings) != 1 || view.Settings[0].Items == nil || len(view.Settings[0].Items.Fields) != 1 || view.Settings[0].Items.Fields[0].Key != "address" {
		t.Fatalf("package version settings = %+v", view.Settings)
	}
}

// fakeSources serves a fixed catalogue source.
type fakeSources struct{ src store.Source }

func (f fakeSources) CatalogueSource(context.Context) (store.Source, error)  { return f.src, nil }
func (f fakeSources) PutCatalogueSource(context.Context, store.Source) error { return nil }
func (f fakeSources) AdvanceCatalogue(context.Context, int64, time.Time) (bool, error) {
	return true, nil
}

const compatDigest = "0000000000000000000000000000000000000000000000000000000000000000"

// compatModule returns a module whose signed catalogue offers chat 1.0.0 and
// chat 2.0.0 (which needs archie 1.64.0), and whose store holds both as
// registered rows. The default version, 1.0.0, was declared with two egress
// hosts but accepted with one.
func compatModule(t *testing.T, release string) (*Module, *fakeRegistry) {
	t.Helper()
	declared := catalogue.Grants{Egress: []string{"host-a", "host-b"}}
	doc := catalogue.Document{
		IssuedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Extensions: []catalogue.Entry{{
			Name: "chat", Contract: store.ContractConnector,
			Versions: []catalogue.Version{
				{Version: "1.0.0", Artifact: "chat-1", Digest: compatDigest, Grants: declared},
				{
					Version: "2.0.0", Artifact: "chat-2", Digest: compatDigest, Grants: declared, MinArchie: "1.64.0",
					Settings: []catalogue.Setting{{Key: "token", Required: true}},
				},
			},
		}},
	}
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	location := filepath.Join(dir, "catalogue.json")
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, body))
	for path, content := range map[string][]byte{location: body, location + ".sig": []byte(sig)} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	declaredRaw, err := json.Marshal(declared)
	if err != nil {
		t.Fatal(err)
	}
	acceptedRaw, err := json.Marshal(catalogue.Grants{Egress: []string{"host-a"}})
	if err != nil {
		t.Fatal(err)
	}
	pkgID, v1, v2 := uuid.New(), uuid.New(), uuid.New()
	reg := &fakeRegistry{
		pkgs: []store.Package{{ID: pkgID, Name: "chat", Contract: store.ContractConnector, Managed: true, DefaultVersion: uuid.NullUUID{UUID: v1, Valid: true}}},
		versions: []store.Version{
			{ID: v1, PackageID: pkgID, Version: "1.0.0", Declared: declaredRaw, Accepted: acceptedRaw, Settings: []byte(`[{"key":"host","label":"Host"}]`)},
			{ID: v2, PackageID: pkgID, Version: "2.0.0", Declared: declaredRaw, Accepted: acceptedRaw},
		},
	}
	m := &Module{
		store: reg, log: slog.New(slog.DiscardHandler), archieRelease: release,
		sources: fakeSources{store.Source{Location: location, PublicKey: base64.StdEncoding.EncodeToString(pub)}},
		fetcher: catalogue.NewFetcher(dir),
	}
	return m, reg
}

// TestIncompatibleVersionIsRefused guards against accepting a version that
// needs a newer archie than the one running. A development build
// has no release to compare, so it accepts everything.
func TestIncompatibleVersionIsRefused(t *testing.T) {
	tests := []struct {
		name       string
		release    string
		wantStatus int
	}{
		{name: "older release is refused", release: "1.63.9", wantStatus: http.StatusConflict},
		{name: "exact release is accepted", release: "1.64.0", wantStatus: http.StatusOK},
		{name: "newer release is accepted", release: "1.70.1", wantStatus: http.StatusOK},
		{name: "dev build is accepted", release: "dev", wantStatus: http.StatusOK},
		{name: "git revision is accepted", release: "ece72adeb", wantStatus: http.StatusOK},
		{name: "dirty release is a development build", release: "1.0.0-dirty", wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := compatModule(t, tt.release)
			_, err := m.acceptVersion(t.Context(), &acceptVersionInput{Name: "chat", Version: "2.0.0"})
			status, body := statusOf(err)
			if status != tt.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", status, tt.wantStatus, body)
			}
			if tt.wantStatus == http.StatusConflict && (!strings.Contains(body, "1.64.0") || !strings.Contains(body, tt.release)) {
				t.Errorf("body %q names neither the required nor the running release", body)
			}
		})
	}
}

// TestRollbackWorksWithoutCatalogue guards the emergency path: running an
// already accepted version must not depend on the catalogue being reachable.
func TestRollbackWorksWithoutCatalogue(t *testing.T) {
	m, _ := compatModule(t, "1.0.0")
	m.sources = fakeSources{store.Source{Location: filepath.Join(t.TempDir(), "missing.json"), PublicKey: "unused"}}
	in := &defaultVersionInput{Name: "chat"}
	in.Body.Version = "2.0.0"
	if _, err := m.setDefaultVersion(t.Context(), in); err != nil {
		t.Fatalf("set default with the catalogue unreachable: %v", err)
	}
}

// TestAddedGrantsCompareAgainstAcceptedGrants guards against reporting an
// update as adding nothing because the default version declared the same
// grants, when the operator accepted fewer than it declared.
func TestAddedGrantsCompareAgainstAcceptedGrants(t *testing.T) {
	m, _ := compatModule(t, "dev")
	reply, err := m.listCatalogue(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var v2 CatalogueVersion
	for _, v := range reply.Body[0].Versions {
		if v.Version == "2.0.0" {
			v2 = v
		}
	}
	if want := []string{"host-b"}; !slices.Equal(v2.AddedGrants.Egress, want) {
		t.Errorf("added egress = %v, want %v", v2.AddedGrants.Egress, want)
	}
	if want := []AddedSetting{{Key: "token", Required: true}}; !slices.Equal(v2.AddedSettings, want) {
		t.Errorf("added settings = %v, want %v", v2.AddedSettings, want)
	}
}
