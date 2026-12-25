package connectors

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

type dialRegistry struct {
	fakeRegistry
	saved store.Installed
}

func (r *dialRegistry) SaveInstallation(_ context.Context, in store.Installed, _ jsontext.Value) (store.Installed, error) {
	r.saved = in
	return in, nil
}

// TestInstallationUpdateKeepsDialGrants guards existing clients that omit dial
// when updating an installation, while allowing an explicit empty list.
func TestInstallationUpdateKeepsDialGrants(t *testing.T) {
	for _, tc := range []struct {
		name string
		dial []pkghost.DialTarget
		want int
	}{
		{name: "omitted", want: 1},
		{name: "cleared", dial: []pkghost.DialTarget{}, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, pkgID, verID := uuid.New(), uuid.New(), uuid.New()
			reg := &dialRegistry{}
			reg.installed = map[string]store.Installed{"host": {
				ID: id, PackageID: pkgID, Scope: store.ScopeInstance, Name: "host", PackageName: "host",
				Contract: store.ContractConnector, Dial: []byte(`[{"host":"example.test","port":22,"protocol":"ssh","host_key":"SHA256:test"}]`),
			}}
			reg.pkgs = []store.Package{{ID: pkgID, Name: "host", Contract: store.ContractConnector, DefaultVersion: uuid.NullUUID{UUID: verID, Valid: true}}}
			reg.versions = []store.Version{{ID: verID, PackageID: pkgID, Version: "1.0.0"}}
			m := &Module{store: reg, log: slog.New(slog.DiscardHandler)}
			ctx := governance.WithPrincipal(t.Context(), governance.Principal{
				IdentityID: "admin", Kind: governance.KindUser,
				Org: governance.DefaultOrgID, Memberships: []governance.Membership{{OrgID: governance.DefaultOrgID, Role: governance.RoleOwner}},
			})
			if _, err := m.updateInstallation(ctx, &updateInstallationInput{ID: id, Body: InstallationRequest{Dial: tc.dial}}); err != nil {
				t.Fatal(err)
			}
			var got []pkghost.DialTarget
			if err := json.Unmarshal(reg.saved.Dial, &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.want {
				t.Fatalf("saved %d dial targets, want %d", len(got), tc.want)
			}
		})
	}
}

// TestInstallationRenameKeepsID guards renaming an installation through
// updateInstallation: the new name is saved under the same installation ID,
// omitting the name keeps the current one, and colliding with another
// installation in the same scope is refused with 409.
func TestInstallationRenameKeepsID(t *testing.T) {
	id, otherID, pkgID, verID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tests := []struct {
		name       string
		newName    string
		wantStatus int
		wantName   string
	}{
		{name: "rename keeps the installation id", newName: "business-hours", wantStatus: 200, wantName: "business-hours"},
		{name: "omitted name keeps the current name", newName: "", wantStatus: 200, wantName: "hours"},
		{name: "colliding name in the same scope is refused", newName: "taken", wantStatus: 409},
		{name: "invalid name is rejected", newName: "Bad Name", wantStatus: 400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &dialRegistry{}
			reg.installed = map[string]store.Installed{
				"hours": {
					ID: id, PackageID: pkgID, Scope: store.ScopeInstance, Name: "hours", PackageName: "hours",
					Contract: store.ContractGuard,
				},
				"taken": {
					ID: otherID, PackageID: pkgID, Scope: store.ScopeInstance, Name: "taken", PackageName: "other",
					Contract: store.ContractGuard,
				},
			}
			reg.pkgs = []store.Package{{ID: pkgID, Name: "hours", Contract: store.ContractGuard, DefaultVersion: uuid.NullUUID{UUID: verID, Valid: true}}}
			reg.versions = []store.Version{{ID: verID, PackageID: pkgID, Version: "1.0.0"}}
			m := &Module{
				store: reg, log: slog.New(slog.DiscardHandler),
				running: map[string]*Connector{}, guards: map[string]*Guard{}, failed: map[string]string{},
				servers: map[string]*Server{}, stops: map[string]context.CancelFunc{},
			}
			ctx := governance.WithPrincipal(t.Context(), governance.Principal{
				IdentityID: "admin", Kind: governance.KindUser,
				Org: governance.DefaultOrgID, Memberships: []governance.Membership{{OrgID: governance.DefaultOrgID, Role: governance.RoleOwner}},
			})
			reply, err := m.updateInstallation(ctx, &updateInstallationInput{ID: id, Body: InstallationRequest{Name: tt.newName}})
			status, body := statusOf(err)
			if status != tt.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", status, tt.wantStatus, body)
			}
			if tt.wantStatus != 200 {
				return
			}
			if reg.saved.ID != id || reply.Body.ID != id {
				t.Fatalf("id changed: saved=%s reply=%s want=%s", reg.saved.ID, reply.Body.ID, id)
			}
			if reg.saved.Name != tt.wantName || reply.Body.Name != tt.wantName {
				t.Fatalf("name = saved:%q reply:%q, want %q", reg.saved.Name, reply.Body.Name, tt.wantName)
			}
		})
	}
}
