// Package system serves the bootstrap values the binary reads before the
// database is reachable, the admin token rotation, and instance health.
package system

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"

	"github.com/danielgtaylor/huma/v2"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/internal/platform/httpjson"
	"github.com/archie-platform/archie-core/modules/governance"
)

// Bootstrap is what the binary loaded from config.toml, reduced to the facts an
// operator can act on from a session: whether the bootstrap admin token is in
// force and where the live hash comes from, and whether credentials can be
// sealed. The bind address, the database host and any part of the token hash are
// the process's own business and are not served.
type Bootstrap struct {
	AdminSet bool `json:"admin_token_set" doc:"Whether a bootstrap admin token is in force"`
	// AdminSource says where the live admin token hash comes from. A rotation
	// stored in the control plane is authoritative, so the hash in config.toml
	// applies only until the first rotation.
	AdminSource string `json:"admin_token_source" enum:"config,control_plane" doc:"config until an operator rotates the admin token, then control_plane"`
	Sealing     bool   `json:"sealing_identity_set" doc:"Whether credentials can be sealed, which needs an age identity"`
}

const (
	adminTokenFromConfig       = "config"
	adminTokenFromControlPlane = "control_plane"
)

// AdminTokens is the control plane's stored admin token rotation.
type AdminTokens interface {
	// AdminTokenHash is the rotated token's hash, empty while the config file's
	// hash is the one in force.
	AdminTokenHash(ctx context.Context) (string, error)
	// RotateAdminToken generates a token, stores its hash and returns the token
	// once.
	RotateAdminToken(ctx context.Context) (string, error)
}

// Module serves the bootstrap view, instance health, and the admin token
// rotation.
type Module struct {
	mu sync.RWMutex
	// seedAdminHash is the admin token hash the config file held at startup.
	seedAdminHash string
	bootstrap     Bootstrap
	sources       Sources
	tokens        AdminTokens
	log           *slog.Logger
}

// New returns the system module. seedAdminHash is the config file's admin token
// hash, which applies only until an operator rotates the token.
func New(b Bootstrap, seedAdminHash string, log *slog.Logger) *Module {
	return &Module{bootstrap: b, seedAdminHash: seedAdminHash, log: log}
}

// UseAdminTokens sets where the admin token is read from and rotated.
func (m *Module) UseAdminTokens(t AdminTokens) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens = t
}

// Register adds the system API.
func (m *Module) Register(api huma.API) {
	tags := []string{"System"}
	httpapi.Register(api, httpapi.AdminAuthorized(governance.ActionRead, governance.KindInstance), huma.Operation{
		OperationID: "get-bootstrap", Method: http.MethodGet, Path: "/api/system/bootstrap",
		Summary: "Get whether the bootstrap admin token is in force, where its hash comes from, and whether credentials can be sealed", Tags: tags,
	}, m.getBootstrap)
	httpapi.Register(api, httpapi.AdminAuthorized(governance.ActionUpdate, governance.KindInstance), huma.Operation{
		OperationID: "rotate-admin-token", Method: http.MethodPost, Path: "/api/system/admin-token",
		Summary: "Rotate the admin token, which is returned once; the old token stops working", Tags: tags,
	}, m.rotateAdminToken)
	m.registerHealth(api)
}

// getBootstrap serves the admin token state the config file and the control
// plane leave in force. A rotation stored in the control plane wins over the
// hash in config.toml.
func (m *Module) getBootstrap(ctx context.Context, _ *struct{}) (*httpapi.Reply[Bootstrap], error) {
	m.mu.RLock()
	b, tokens := m.bootstrap, m.tokens
	m.mu.RUnlock()
	hash := m.seedAdminHash
	b.AdminSource = adminTokenFromConfig
	if tokens != nil {
		rotated, err := tokens.AdminTokenHash(ctx)
		if err != nil {
			m.log.ErrorContext(ctx, "read the admin token hash", "error", err)
			return nil, huma.NewError(http.StatusInternalServerError, "couldn't read the admin token")
		}
		if rotated != "" {
			hash, b.AdminSource = rotated, adminTokenFromControlPlane
		}
	}
	b.AdminSet = hash != ""
	return httpapi.OK(b), nil
}

// adminTokenRotated is the new admin token, returned once and never again.
type adminTokenRotated struct {
	Token      string `json:"token" doc:"The new admin token. It is returned once; only its hash is stored"`
	HashPrefix string `json:"hash_prefix" doc:"The first eight hex digits of its hash, as the bootstrap view shows it"`
}

// rotateAdminToken replaces the admin token. From the moment the stored hash
// changes the token in config.toml stops working, which is the point of
// rotating: only the token returned here authenticates.
func (m *Module) rotateAdminToken(ctx context.Context, _ *struct{}) (*httpapi.Reply[adminTokenRotated], error) {
	m.mu.RLock()
	tokens := m.tokens
	m.mu.RUnlock()
	if tokens == nil {
		return nil, huma.NewError(http.StatusServiceUnavailable, "the admin token can't be rotated without the control plane")
	}
	token, err := tokens.RotateAdminToken(ctx)
	switch {
	case errors.Is(err, governance.ErrNoAuthenticationSettings):
		return nil, huma.NewError(http.StatusConflict, "finish setting up the instance before rotating the admin token")
	case errors.Is(err, governance.ErrCredentialRejected):
		return nil, huma.NewError(http.StatusForbidden, "only an instance administrator can rotate the admin token")
	case err != nil:
		m.log.ErrorContext(ctx, "rotate the admin token", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't rotate the admin token")
	}
	return httpapi.OK(adminTokenRotated{Token: token, HashPrefix: prefixOf(httpjson.TokenHash(token))}), nil
}

// prefixOf is the part of a token hash the rotation answer shows, so an operator
// can tell which token is in force. It is only ever the prefix of the token that
// answer just handed out, never of one already in force.
func prefixOf(hash string) string {
	if len(hash) < 8 {
		return hash
	}
	return hash[:8]
}
