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
