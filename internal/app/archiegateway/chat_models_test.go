package archiegateway

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/internal/domain/messaging"
	"github.com/archie-platform/archie-core/internal/domain/org"
	"github.com/archie-platform/archie-core/internal/gateway"
	"github.com/archie-platform/archie-core/internal/infrastructure/modelcatalog"
)

type modelSelectionSessions struct{ gateway.SessionStore }

func (modelSelectionSessions) List(context.Context) ([]gateway.SessionContext, error) {
	return nil, nil
}

func TestChatModelSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		org       org.OrgID
		selection string
		want      string
		denied    bool
	}{
		{"catalog model", org.DefaultOrgID, "openai/new", "openai/new", false},
		{"configured alias", org.DefaultOrgID, "fast", "openai/small", false},
		{"unknown model", org.DefaultOrgID, "openai/unknown", "openai/old", true},
		{"org model", "tenant", "anthropic/sonnet", "anthropic/sonnet", false},
		{"org alias", "tenant", "tenant-chat", "anthropic/sonnet", false},
		{"other org model", "tenant", "openai/new", "anthropic/sonnet", true},
		{"other org alias", "tenant", "fast", "anthropic/sonnet", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := newChatModelManager(map[string]string{"default": "openai/old", "fast": "openai/small"})
			manager.SetModelCatalog(modelcatalog.Snapshot{Providers: []modelcatalog.Provider{
				{ID: "openai", Models: []modelcatalog.Model{{ID: "old"}, {ID: "small"}, {ID: "new"}}},
				{ID: "anthropic", Models: []modelcatalog.Model{{ID: "sonnet"}}},
			}})
			manager.orgAliases = func(context.Context) (map[string]string, error) {
				return map[string]string{"default": "anthropic/sonnet", "tenant-chat": "anthropic/sonnet"}, nil
			}
			ctx := org.WithOrg(t.Context(), tc.org)
			router := gateway.NewRouter(nil, nil, "telegram")
			router.Models = manager
			reply, err := router.Route(ctx, gateway.Inbound{Message: messaging.Message{Text: "/model " + tc.selection}})
			if err != nil {
				t.Fatal(err)
			}
			if denied := strings.HasPrefix(reply, "Cannot switch"); denied != tc.denied {
				t.Fatalf("reply = %q, denied = %v", reply, tc.denied)
			}
			got, err := manager.ModelFor(ctx)
			if err != nil || got != tc.want {
				t.Fatalf("runtime model = %q, %v; want %q", got, err, tc.want)
			}
			adapter := &gateway.LocalChatAdapter{Router: router, Sessions: modelSelectionSessions{}, Models: manager}
			snapshot, err := adapter.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			provider, _, _ := strings.Cut(tc.want, "/")
			if snapshot.ActiveModel != tc.want || snapshot.ActiveProvider != provider || !slices.Contains(snapshot.ModelsByProvider[provider], tc.want) || !slices.Contains(snapshot.Providers, provider) {
				t.Fatalf("selector lost model/provider: %+v", snapshot)
			}
			if tc.org != org.DefaultOrgID && slices.Contains(snapshot.Models, "openai/new") {
				t.Fatal("selector exposed another org's model")
			}
			profile, err := router.Route(ctx, gateway.Inbound{Message: messaging.Message{Text: "/profile"}})
			if err != nil || !strings.Contains(profile, tc.want) {
				t.Fatalf("profile without task identity = %q, %v", profile, err)
			}
		})
	}
}

func TestChatModelOrgIsolation(t *testing.T) {
	for _, selection := range []string{"fast", "tenant/fast"} {
		t.Run(selection, func(t *testing.T) {
			m := newChatModelManager(map[string]string{"default": "openai/main"})
			tenantAliases := map[string]string{"default": "tenant/main", "fast": "tenant/fast"}
			m.orgAliases = func(ctx context.Context) (map[string]string, error) {
				if org.OrgFromContext(ctx) == "tenant" {
					return tenantAliases, nil
				}
				return map[string]string{"default": "other/main"}, nil
			}
			tenant := org.WithOrg(t.Context(), "tenant")
			if err := m.SetActiveModel(tenant, selection); err != nil {
				t.Fatal(err)
			}
			check := func(systemModel string) {
				t.Helper()
				for id, want := range map[org.OrgID]string{org.DefaultOrgID: systemModel, "tenant": "tenant/fast", "other": "other/main"} {
					got, err := m.ModelFor(org.WithOrg(t.Context(), id))
					if err != nil || got != want {
						t.Errorf("org %s model = %q, %v; want %q", id, got, err, want)
					}
				}
			}
			check("openai/main")
			m.SetConfigured(map[string]string{"default": "openai/updated"})
			m.SetModelCatalog(modelcatalog.Snapshot{})
			check("openai/updated")
			delete(tenantAliases, "fast")
			if _, err := m.ModelFor(tenant); err == nil {
				t.Fatal("revoked tenant choice still executes")
			}
			adapter := &gateway.LocalChatAdapter{Router: gateway.NewRouter(nil, nil, "telegram"), Sessions: modelSelectionSessions{}, Models: m}
			snapshot, err := adapter.Snapshot(tenant)
			if err != nil || snapshot.ActiveModel != "" || !slices.Contains(snapshot.ModelsByProvider["tenant"], "tenant/main") {
				t.Fatalf("picker cannot recover: %+v, %v", snapshot, err)
			}
		})
	}
}
