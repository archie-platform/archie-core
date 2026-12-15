package connectors

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/danielgtaylor/huma/v2"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

// listExtensions returns every installation the caller can see, whatever its
// contract and scope: the extensions page shows one list rather than one per
// kind.
func (m *Module) listExtensions(ctx context.Context, _ *struct{}) (*httpapi.Reply[[]ExtensionView], error) {
	return m.listViews(ctx, func(store.Installed) bool { return true })
}

// removePackage removes an accepted package without naming its contract
// first. The contract is read from the package's instance installation, or
// from the package itself when its last installation was already removed; an
// accepted package left behind has to stay removable.
func (m *Module) removePackage(ctx context.Context, in *packageNameInput) (*httpapi.Reply[packageState], error) {
	m.pkgMu.Lock()
	defer m.pkgMu.Unlock()
	installed, err := m.store.List(ctx)
	if err != nil {
		m.log.ErrorContext(ctx, "list installations", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't read the installations")
	}
	i := slices.IndexFunc(installed, func(a store.Installed) bool { return a.Scope == store.ScopeInstance && a.Name == in.Name })
	name, contract := in.Name, ""
	if i >= 0 {
		name, contract = installed[i].PackageName, installed[i].Contract
	} else {
		pkgs, err := m.store.Packages(ctx)
		if err != nil {
			m.log.ErrorContext(ctx, "list accepted packages", "error", err)
			return nil, huma.NewError(http.StatusInternalServerError, "couldn't read the accepted packages")
		}
		j := slices.IndexFunc(pkgs, func(p store.Package) bool { return p.Name == in.Name })
		if j < 0 {
			return nil, huma.NewError(http.StatusNotFound, fmt.Sprintf("no accepted package named %s", in.Name))
		}
		name, contract = pkgs[j].Name, pkgs[j].Contract
	}
	reply, err := m.removeAs(ctx, &nameInput{Name: name}, contract)
	if err != nil {
		return nil, err
	}
	if err := m.fetcher.Forget(name); err != nil {
		m.log.WarnContext(ctx, "keep extension artifacts", "package", name, "error", err)
	}
	return reply, nil
}

func (m *Module) registerExtensions(api huma.API) {
	tags := []string{"Extensions"}
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindConnector), huma.Operation{
		OperationID: "list-extensions", Method: http.MethodGet, Path: "/api/extensions",
		Summary: "List every installation the caller can see, whatever its contract and scope", Tags: tags,
	}, m.listExtensions)
}
