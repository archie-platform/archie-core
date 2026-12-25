package connectors

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/seal"
	"github.com/archie-platform/archie-core/modules/connectors/internal/catalogue"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// fakeRegistry is an in-memory registry.
type fakeRegistry struct {
	installed map[string]store.Installed
	creds     []store.Credential
	pkgs      []store.Package
	versions  []store.Version
}

func (f *fakeRegistry) List(context.Context) ([]store.Installed, error) {
	var out []store.Installed
	for _, a := range f.installed {
		out = append(out, a)
	}
	return out, nil
}

func (f *fakeRegistry) Overrides(context.Context) ([]store.Override, error) { return nil, nil }

func (f *fakeRegistry) Packages(context.Context) ([]store.Package, error) { return f.pkgs, nil }

func (f *fakeRegistry) Versions(context.Context) ([]store.Version, error) { return f.versions, nil }

func (f *fakeRegistry) RegisterVersion(_ context.Context, p store.Package, v store.Version, _ string, _ int64, _ time.Time) (store.Package, store.Version, error) {
	return p, v, nil
}

func (f *fakeRegistry) RegisterPackage(_ context.Context, p store.Package, v store.Version, _ string) (store.Package, store.Version, error) {
	return p, v, nil
}

func (f *fakeRegistry) AcceptVersion(context.Context, uuid.UUID, []byte, string) error { return nil }

func (f *fakeRegistry) SetDefaultVersion(context.Context, uuid.UUID, uuid.UUID) error { return nil }

func (f *fakeRegistry) SetUpdatePolicy(context.Context, uuid.UUID, string) error { return nil }

func (f *fakeRegistry) DeleteVersion(context.Context, uuid.UUID) error { return nil }

func (f *fakeRegistry) DeletePackage(_ context.Context, name string) (bool, error) {
	found := false
	for i, p := range f.pkgs {
		if p.Name == name {
			f.pkgs = slices.Delete(f.pkgs, i, i+1)
			found = true
			break
		}
	}
	for k, a := range f.installed {
		if a.PackageName == name {
			delete(f.installed, k)
			found = true
		}
	}
	return found, nil
}

func (f *fakeRegistry) DeleteInstallation(context.Context, uuid.UUID) (bool, error) {
	return false, nil
}

func (f *fakeRegistry) Credentials(context.Context) ([]store.Credential, error) {
	return f.creds, nil
}

func (f *fakeRegistry) PutCredential(_ context.Context, c store.Credential) (uuid.UUID, error) {
	if c.ID != uuid.Nil {
		return c.ID, nil
	}
	return uuid.New(), nil
}

func (f *fakeRegistry) DeleteCredential(context.Context, store.Owner, string) (bool, error) {
	return true, nil
}

func (f *fakeRegistry) SetCapabilities(context.Context, uuid.UUID, jsontext.Value) error {
	return nil
}

func (f *fakeRegistry) SetOverride(context.Context, store.Override, bool, string) error { return nil }

func (f *fakeRegistry) SaveInstalled(_ context.Context, in store.Installed, _ string, _ jsontext.Value) (store.Installed, error) {
	return in, nil
}

func (f *fakeRegistry) SaveInstallation(_ context.Context, in store.Installed, _ jsontext.Value) (store.Installed, error) {
	return in, nil
}

// TestRemovingAPackage guards the credential boundary of removal: a secret
// engine that a stored credential still resolves through is refused and named,
// so no credential is left unresolvable; anything else is removed once, and a
// second removal, or one on the wrong route, is a 404.
func TestRemovingAPackage(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := seal.New(id.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	m := &Module{sealer: sealer, log: log, failed: map[string]string{}, running: map[string]*Connector{}, guards: map[string]*Guard{}, servers: map[string]*Server{}, stops: map[string]context.CancelFunc{}}
	credential := func(name string, fields map[string]Field) store.Credential {
		plain, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := sealer.Seal(credentialLabel(store.Owner{Scope: store.ScopeInstance}, name, "bearer"), plain)
		if err != nil {
			t.Fatal(err)
		}
		return store.Credential{Scope: store.ScopeInstance, Name: name, Kind: "bearer", Sealed: sealed}
	}
	ids := map[string]uuid.UUID{
		"vault":        uuid.New(),
		"idle-engine":  uuid.New(),
		"chat":         uuid.New(),
		"gone":         uuid.New(),
		"hours":        uuid.New(),
		"org-guard":    uuid.New(),
		"orphan-guard": uuid.New(),
	}
	hoursPkgID := uuid.New()
	orgGuardPkgID := uuid.New()
	tests := []struct {
		name       string
		contract   string
		target     string
		instKey    string
		pkgName    string
		wantStatus int
		wantBody   string
		wantKept   bool
		// wantPackageKept is about the accepted package a name with no
		// installation of its own names.
		wantPackageKept bool
	}{
		{name: "engine in use is refused and names its credentials", contract: store.ContractSecretEngine, target: "vault", wantStatus: 409, wantBody: "api-token, other-token", wantKept: true},
		{name: "engine nobody uses is removed", contract: store.ContractSecretEngine, target: "idle-engine", wantStatus: 200},
		{name: "connector is removed", contract: store.ContractConnector, target: "chat", wantStatus: 200},
		{name: "missing package is a 404", contract: store.ContractConnector, target: "gone", wantStatus: 404},
		{name: "accepted package with no installation is removed", contract: store.ContractConnector, target: "orphan", wantStatus: 200},
		{name: "accepted engine with no installation is refused while a credential names it", contract: store.ContractSecretEngine, target: "orphan-engine", wantStatus: 409, wantBody: "orphan-token", wantPackageKept: true},
		{name: "wrong route on an accepted package with no installation is a 404", contract: store.ContractMCP, target: "orphan", wantStatus: 404, wantPackageKept: true},
		{name: "wrong route is a 404 and keeps the package", contract: store.ContractMCP, target: "chat", wantStatus: 404, wantKept: true},
		{name: "guard removed by installation id", contract: store.ContractGuard, target: ids["hours"].String(), instKey: "hours", wantStatus: 200},
		{name: "guard removed by deprecated name alias", contract: store.ContractGuard, target: "business-hours", instKey: "hours", wantStatus: 200},
		{name: "guard removed by package id when no installation exists", contract: store.ContractGuard, target: ids["orphan-guard"].String(), pkgName: "orphan-guard", wantStatus: 200},
		{name: "guard id on wrong contract route is a 404", contract: store.ContractConnector, target: ids["hours"].String(), instKey: "hours", wantStatus: 404, wantKept: true},
		{name: "org-scoped guard id is refused with 409", contract: store.ContractGuard, target: ids["org-guard"].String(), instKey: "org-guard", wantStatus: 409, wantKept: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instKey := tt.instKey
			if instKey == "" {
				instKey = tt.target
			}
			pkgName := tt.pkgName
			if pkgName == "" {
				pkgName = tt.target
			}
			reg := &fakeRegistry{
				installed: map[string]store.Installed{
					"vault":       {ID: ids["vault"], Scope: store.ScopeInstance, Name: "vault", PackageName: "vault", Contract: store.ContractSecretEngine},
					"idle-engine": {ID: ids["idle-engine"], Scope: store.ScopeInstance, Name: "idle-engine", PackageName: "idle-engine", Contract: store.ContractSecretEngine},
					"chat":        {ID: ids["chat"], Scope: store.ScopeInstance, Name: "chat", PackageName: "chat", Contract: store.ContractConnector},
					"hours":       {ID: ids["hours"], PackageID: hoursPkgID, Scope: store.ScopeInstance, Name: "business-hours", PackageName: "hours", Contract: store.ContractGuard},
					"org-guard":   {ID: ids["org-guard"], PackageID: orgGuardPkgID, Scope: store.ScopeOrg, OrgID: "org-1", Name: "org-guard", PackageName: "org-guard", Contract: store.ContractGuard},
				},
				pkgs: []store.Package{
					{Name: "orphan", Contract: store.ContractConnector},
					{Name: "orphan-engine", Contract: store.ContractSecretEngine},
					{ID: ids["orphan-guard"], Name: "orphan-guard", Contract: store.ContractGuard},
				},
				creds: []store.Credential{
					credential("api-token", map[string]Field{"token": {Engine: "vault", Key: "k"}}),
					credential("literal", map[string]Field{"token": {Value: "x"}}),
					credential("other-token", map[string]Field{"token": {Engine: "vault", Key: "k2"}}),
					credential("orphan-token", map[string]Field{"token": {Engine: "orphan-engine", Key: "k"}}),
				},
			}
			m.store = reg
			m.failed[ids[instKey].String()] = "boom"
			_, err := m.removeAs(t.Context(), &nameInput{Name: tt.target}, tt.contract)
			status, body := statusOf(err)
			if status != tt.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", status, tt.wantStatus, body)
			}
			if !strings.Contains(body, tt.wantBody) {
				t.Errorf("body %q lacks %q", body, tt.wantBody)
			}
			if _, kept := reg.installed[instKey]; kept != tt.wantKept {
				t.Errorf("package kept = %v, want %v", kept, tt.wantKept)
			}
			// A name with no installation of its own never had a readiness entry
			// to clear, so there is nothing to forget.
			if id := ids[instKey]; id != uuid.Nil {
				if _, stillFailed := m.failed[id.String()]; tt.wantStatus == http.StatusOK && stillFailed {
					t.Error("readiness still reports the removed package")
				}
			}
			keptPackage := slices.ContainsFunc(reg.pkgs, func(p store.Package) bool { return p.Name == pkgName })
			if keptPackage != tt.wantPackageKept {
				t.Errorf("package kept = %v, want %v", keptPackage, tt.wantPackageKept)
			}
		})
	}
}

// statusOf is the status and message an operation's error answers with.
func statusOf(err error) (int, string) {
	if err == nil {
		return http.StatusOK, ""
	}
	if se, ok := errors.AsType[huma.StatusError](err); ok {
		return se.GetStatus(), se.Error()
	}
	return http.StatusInternalServerError, err.Error()
}

// TestRemovePackageWithoutAnInstallation guards the package route after its
// last installation was removed: the accepted package stayed behind and the
// route answered 404 because it looked for an installation named after it.
func TestRemovePackageWithoutAnInstallation(t *testing.T) {
	reg := &fakeRegistry{pkgs: []store.Package{{Name: "prometheus", Contract: store.ContractConnector}}}
	m := &Module{store: reg, log: slog.New(slog.DiscardHandler), fetcher: catalogue.NewFetcher(t.TempDir())}
	if _, err := m.removePackage(t.Context(), &packageNameInput{Name: "prometheus"}); err != nil {
		t.Fatalf("removePackage: %v", err)
	}
	if len(reg.pkgs) != 0 {
		t.Fatalf("packages left = %+v", reg.pkgs)
	}
}
