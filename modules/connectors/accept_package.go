package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/connectors/internal/catalogue"
	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

// AcceptPackage validates a scripted package and stores it as a version. The
// manifest is read and checked, the script is compiled, and the script must
// define every handler the manifest needs, so a package that is invalid is
// refused here with the reason and never half accepted. The digest covers the
// manifest and the script together: a version is immutable.
func (m *Module) AcceptPackage(ctx context.Context, manifest, source []byte, by string) (store.Package, store.Version, error) {
	mf, canonical, digest, err := m.validateScript(ctx, manifest, source)
	if err != nil {
		return store.Package{}, store.Version{}, err
	}
	accepted, err := json.Marshal(catalogue.Grants{Egress: mf.Grants.Hosts, Credentials: mf.Grants.Secrets, Dial: mf.Grants.Dial}.Normalised())
	if err != nil {
		return store.Package{}, store.Version{}, fmt.Errorf("grants: %w", err)
	}
	return m.store.RegisterPackage(ctx,
		store.Package{Name: mf.Name, Contract: contractOf(mf), DisplayName: mf.DisplayName, Description: mf.Description},
		store.Version{
			Version: mf.Version, SHA256: digest, Manifest: canonical, Script: source,
			Accepted: accepted, AcceptedByID: by,
		},
		by)
}

func (m *Module) validateScript(ctx context.Context, manifest, source []byte) (*pkghost.Manifest, []byte, string, error) {
	mf, err := pkghost.ParseManifest(manifest)
	if err != nil {
		return nil, nil, "", err
	}
	rt, err := m.scripts.Load(ctx, mf.Name, string(source))
	if err != nil {
		return nil, nil, "", fmt.Errorf("%w: %w", pkghost.ErrInvalid, err)
	}
	if _, err := pkghost.New(mf, rt); err != nil {
		return nil, nil, "", err
	}
	canonical, err := json.Marshal(mf)
	if err != nil {
		return nil, nil, "", fmt.Errorf("manifest: %w", err)
	}
	sum := sha256.New()
	sum.Write(canonical)
	sum.Write([]byte{0})
	sum.Write(source)
	return mf, canonical, hex.EncodeToString(sum.Sum(nil)), nil
}

type acceptPackageInput struct {
	Body struct {
		Manifest jsontext.Value `json:"manifest" doc:"The package manifest"`
		Script   string         `json:"script" doc:"The package script, TypeScript or JavaScript"`
	}
}

func (m *Module) acceptPackage(ctx context.Context, in *acceptPackageInput) (*httpapi.Reply[packageState], error) {
	p, _, err := m.AcceptPackage(ctx, in.Body.Manifest, []byte(in.Body.Script), governance.CallerID(ctx))
	switch {
	case errors.Is(err, pkghost.ErrInvalid), errors.Is(err, store.ErrVersionExists):
		return nil, huma.NewError(http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		return nil, m.packageError(ctx, err)
	}
	return httpapi.OK(packageState{Name: p.Name, State: "running"}), nil
}

// contractOf is the kind of package a manifest declares: a guard when it
// answers judge, a secret engine when it declares the read operation a
// reference resolves through, a connector otherwise.
func contractOf(m *pkghost.Manifest) string {
	switch {
	case m.Capabilities.Judge:
		return store.ContractGuard
	case m.SecretEngine():
		return store.ContractSecretEngine
	}
	return store.ContractConnector
}
