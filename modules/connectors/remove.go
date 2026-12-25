package connectors

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

func (m *Module) remove(contract string) func(context.Context, *nameInput) (*httpapi.Reply[packageState], error) {
	return func(ctx context.Context, in *nameInput) (*httpapi.Reply[packageState], error) {
		m.pkgMu.Lock()
		defer m.pkgMu.Unlock()
		return m.removeAs(ctx, in, contract)
	}
}

func (m *Module) removeByID(contract string) func(context.Context, *idOrNameInput) (*httpapi.Reply[packageState], error) {
	return func(ctx context.Context, in *idOrNameInput) (*httpapi.Reply[packageState], error) {
		m.pkgMu.Lock()
		defer m.pkgMu.Unlock()
		return m.removeAs(ctx, &nameInput{Name: in.ID}, contract)
	}
}

// removeAs retires an accepted package: the package and its instance
// installations are deleted, and their processes stopped. A name that isn't an
// accepted package of this route's contract is a 404, which keeps a repeated
// removal harmless. A package an organisation or a person still has an
// installation of is refused, and so is a secret engine a stored credential
// still resolves through, since those credentials would stop resolving.
func (m *Module) removeAs(ctx context.Context, in *nameInput, contract string) (*httpapi.Reply[packageState], error) {
	name := in.Name
	pkgName, forgotten, err := m.removalFrom(ctx, name, contract)
	if err != nil {
		return nil, err
	}
	found, err := m.store.DeletePackage(ctx, pkgName)
	switch {
	case errors.Is(err, store.ErrInstalled):
		return nil, huma.NewError(http.StatusConflict, fmt.Sprintf("%s is still installed by an organisation or a person", name))
	case err != nil:
		m.log.ErrorContext(ctx, "remove accepted package", "package", name, "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't remove "+name)
	case !found:
		return nil, huma.NewError(http.StatusNotFound, fmt.Sprintf("no accepted %s named %s", contract, name))
	}
	for _, id := range forgotten {
		m.forget(id.String())
	}
	if _, err := m.refresh(ctx); err != nil {
		m.log.ErrorContext(ctx, "read installations", "error", err)
	}
	// There is no audit trail module yet, so the removal is a structured log
	// line.
	m.log.InfoContext(ctx, "accepted package removed", "audit", true, "action", "package.remove", "contract", contract, "package", pkgName)
	m.emitAudit(ctx, "package.remove", "package", pkgName, map[string]any{"contract": contract})
	return httpapi.OK(packageState{Name: pkgName, State: "removed"}), nil
}

// removalFrom resolves what a removal by id or name takes away: the package's
// own name and the installations whose processes must stop. A UUID matches an
// installation id or accepted package id of this route's contract; a name
// matches an instance installation or accepted package of this contract.
func (m *Module) removalFrom(ctx context.Context, ref, contract string) (string, []uuid.UUID, error) {
	installed, err := m.store.List(ctx)
	if err != nil {
		m.log.ErrorContext(ctx, "list installations", "error", err)
		return "", nil, huma.NewError(http.StatusInternalServerError, "couldn't read the installations")
	}
	if id, err := uuid.Parse(ref); err == nil {
		return m.removalFromID(ctx, installed, id, contract)
	}
	i := slices.IndexFunc(installed, func(a store.Installed) bool {
		return a.Scope == store.ScopeInstance && a.Name == ref && a.Contract == contract
	})
	if i < 0 {
		if err := m.checkAcceptedPackage(ctx, ref, contract); err != nil {
			return "", nil, err
		}
		// A package installed under another name still has processes to stop.
		var forgotten []uuid.UUID
		for _, a := range installed {
			if a.PackageName == ref {
				forgotten = append(forgotten, a.ID)
			}
		}
		return ref, forgotten, nil
	}
	if err := m.checkEngineUnused(ctx, installed[i]); err != nil {
		return "", nil, err
	}
	var forgotten []uuid.UUID
	for _, a := range installed {
		if a.PackageID == installed[i].PackageID {
			forgotten = append(forgotten, a.ID)
		}
	}
	return installed[i].PackageName, forgotten, nil
}

func (m *Module) removalFromID(ctx context.Context, installed []store.Installed, id uuid.UUID, contract string) (string, []uuid.UUID, error) {
	if i := slices.IndexFunc(installed, func(a store.Installed) bool {
		return a.ID == id && a.Contract == contract
	}); i >= 0 {
		inst := installed[i]
		if inst.Scope != store.ScopeInstance {
			return "", nil, huma.NewError(http.StatusConflict, fmt.Sprintf("%s is still installed by an organisation or a person", inst.Name))
		}
		if err := m.checkEngineUnused(ctx, inst); err != nil {
			return "", nil, err
		}
		var forgotten []uuid.UUID
		for _, a := range installed {
			if a.PackageID == inst.PackageID {
				forgotten = append(forgotten, a.ID)
			}
		}
		return inst.PackageName, forgotten, nil
	}
	pkgs, err := m.store.Packages(ctx)
	if err != nil {
		m.log.ErrorContext(ctx, "list accepted packages", "error", err)
		return "", nil, huma.NewError(http.StatusInternalServerError, "couldn't read the accepted packages")
	}
	j := slices.IndexFunc(pkgs, func(p store.Package) bool { return p.ID == id && p.Contract == contract })
	if j < 0 {
		return "", nil, huma.NewError(http.StatusNotFound, fmt.Sprintf("no accepted %s with id %s", contract, id))
	}
	pkg := pkgs[j]
	if err := m.checkAcceptedEngineUnused(ctx, pkg.Name, contract); err != nil {
		return "", nil, err
	}
	var forgotten []uuid.UUID
	for _, a := range installed {
		if a.PackageID == pkg.ID {
			forgotten = append(forgotten, a.ID)
		}
	}
	return pkg.Name, forgotten, nil
}

// checkAcceptedPackage refuses a name that is not an accepted package of the
// route's contract, and a secret engine among them that a credential resolves
// through.
func (m *Module) checkAcceptedPackage(ctx context.Context, name, contract string) error {
	accepted, err := m.packageAccepted(ctx, name, contract)
	if err != nil {
		return err
	}
	if !accepted {
		return huma.NewError(http.StatusNotFound, fmt.Sprintf("no accepted %s named %s", contract, name))
	}
	return m.checkAcceptedEngineUnused(ctx, name, contract)
}

// packageAccepted reports whether an accepted package of that name serves the
// route's contract. It is how a name with no installation of its own is read:
// the contract decides which route may remove it.
func (m *Module) packageAccepted(ctx context.Context, name, contract string) (bool, error) {
	pkgs, err := m.store.Packages(ctx)
	if err != nil {
		m.log.ErrorContext(ctx, "list accepted packages", "error", err)
		return false, huma.NewError(http.StatusInternalServerError, "couldn't read the accepted packages")
	}
	return slices.ContainsFunc(pkgs, func(p store.Package) bool { return p.Name == name && p.Contract == contract }), nil
}

// checkAcceptedEngineUnused refuses the removal of an accepted secret engine
// that a stored credential still resolves through. A package with no
// installation of its own describes no scope, so every credential that names it
// counts rather than the ones an installation reaches.
func (m *Module) checkAcceptedEngineUnused(ctx context.Context, name, contract string) error {
	if contract != store.ContractSecretEngine {
		return nil
	}
	if _, compiled := m.engine(name); compiled {
		return nil
	}
	users, err := m.credentialsUsing(ctx, name, nil)
	if err != nil {
		m.log.ErrorContext(ctx, "check secret engine use", "engine", name, "error", err)
		return huma.NewError(http.StatusInternalServerError, "couldn't check the credentials that use "+name)
	}
	if len(users) > 0 {
		return huma.NewError(http.StatusConflict,
			fmt.Sprintf("secret engine %s is still used by credentials: %s", name, strings.Join(users, ", ")))
	}
	return nil
}

// checkEngineUnused refuses the removal of a secret engine that a stored
// credential still resolves through.
func (m *Module) checkEngineUnused(ctx context.Context, a store.Installed) error {
	if a.Contract != store.ContractSecretEngine {
		return nil
	}
	// A compiled engine holds the credentials' references, not the installation
	// of the same name, so removing that installation breaks nothing.
	if _, compiled := m.engine(a.Name); compiled {
		return nil
	}
	users, err := m.engineUsers(ctx, a)
	if err != nil {
		m.log.ErrorContext(ctx, "check secret engine use", "engine", a.Name, "error", err)
		return huma.NewError(http.StatusInternalServerError, "couldn't check the credentials that use "+a.Name)
	}
	if len(users) > 0 {
		return huma.NewError(http.StatusConflict,
			fmt.Sprintf("secret engine %s is still used by credentials: %s", a.Name, strings.Join(users, ", ")))
	}
	return nil
}

// engineUsers names, in order, the credentials with a field resolved through
// the secret engine installation a: those its owner's scope can reach.
func (m *Module) engineUsers(ctx context.Context, a store.Installed) ([]string, error) {
	return m.credentialsUsing(ctx, a.Name, func(c store.Credential) bool { return uses(c.Owner(), a.Owner()) })
}

// credentialsUsing names, in order, the credentials matching keep that have a
// field resolved through engine. A nil keep matches every credential.
func (m *Module) credentialsUsing(ctx context.Context, engine string, keep func(store.Credential) bool) ([]string, error) {
	creds, err := m.store.Credentials(ctx)
	if err != nil {
		return nil, err
	}
	var users []string
	for _, c := range creds {
		if keep != nil && !keep(c) {
			continue
		}
		fields, err := m.openCredential(c)
		if err != nil {
			return nil, err
		}
		for _, f := range fields {
			if f.Engine == engine {
				users = append(users, c.Name)
				break
			}
		}
	}
	return users, nil
}

type installationInput struct {
	ID uuid.UUID `path:"id"`
}

// removeInstallation deletes one installation the caller manages and stops it.
// The package stays accepted.
func (m *Module) removeInstallation(ctx context.Context, in *installationInput) (*httpapi.Reply[packageState], error) {
	m.pkgMu.Lock()
	defer m.pkgMu.Unlock()
	a, _, err := m.installationFor(ctx, in.ID, true)
	if err != nil {
		return nil, err
	}
	if err := m.checkEngineUnused(ctx, a); err != nil {
		return nil, err
	}
	found, err := m.store.DeleteInstallation(ctx, a.ID)
	if err != nil {
		m.log.ErrorContext(ctx, "remove installation", "installation", a.Name, "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't remove "+a.Name)
	}
	if !found {
		return nil, huma.NewError(http.StatusNotFound, "no such installation")
	}
	m.forget(a.ID.String())
	if _, err := m.refresh(ctx); err != nil {
		m.log.ErrorContext(ctx, "read installations", "error", err)
	}
	m.log.InfoContext(ctx, "installation removed", "audit", true, "action", "installation.remove",
		"installation", a.ID.String(), "scope", a.Scope, "package", a.PackageName)
	m.emitAudit(ctx, "installation.remove", "installation", a.ID.String(), map[string]any{"scope": a.Scope, "package": a.PackageName})
	return httpapi.OK(packageState{Name: a.Name, State: "removed"}), nil
}

// installationFor reads one installation the caller can see. With manage set,
// it must be one the caller may change; an installation the caller may not see
// is a 404, so another organisation's installations are not confirmed to exist.
func (m *Module) installationFor(ctx context.Context, id uuid.UUID, manage bool) (store.Installed, authority, error) {
	auth, err := authorityOf(ctx)
	if err != nil {
		return store.Installed{}, authority{}, err
	}
	installed, err := m.store.List(ctx)
	if err != nil {
		m.log.ErrorContext(ctx, "list installations", "error", err)
		return store.Installed{}, authority{}, huma.NewError(http.StatusInternalServerError, "couldn't read the installations")
	}
	i := slices.IndexFunc(installed, func(a store.Installed) bool { return a.ID == id })
	if i < 0 || !auth.sees(installed[i].Owner()) {
		return store.Installed{}, authority{}, huma.NewError(http.StatusNotFound, "no such installation")
	}
	if manage && !auth.manages(installed[i].Owner()) {
		return store.Installed{}, authority{}, huma.NewError(http.StatusForbidden, "you may not change this installation")
	}
	return installed[i], auth, nil
}
