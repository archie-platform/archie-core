package governance

import (
	"context"
	"errors"
	"fmt"

	"github.com/danielgtaylor/huma/v2"

	"github.com/archie-platform/archie-core/modules/governance/internal/store"
)

var _ SecurityAdminStore = (*Module)(nil)

// security returns the capability's checks over the module's store and its
// passkey confirmation.
func (m *Module) security() *securityAdmin {
	if m == nil {
		return newSecurityAdmin(nil, nil, nil, nil)
	}
	return newSecurityAdmin(m, m, m.recordAudit, m.log)
}

// RequireSecurityAdmin refuses the caller unless it holds security_admin and
// has activated it for the session the request came through. Routes outside
// this module that edit policies call it before they change anything.
func (m *Module) RequireSecurityAdmin(ctx context.Context) error {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return huma.Error401Unauthorized("Sign in to change this.")
	}
	return m.security().require(ctx, p)
}

// HoldsSecurityAdmin reports whether identity holds the capability in org.
func (m *Module) HoldsSecurityAdmin(ctx context.Context, org OrgID, identity IdentityID) (bool, error) {
	if m.store == nil {
		return false, nil
	}
	return m.store.HoldsSecurityAdmin(ctx, string(org), string(identity))
}

// GrantSecurityAdmin records that identity holds the capability in org.
func (m *Module) GrantSecurityAdmin(ctx context.Context, org OrgID, identity, grantedBy IdentityID) error {
	if m.store == nil {
		return errNoSecurityAdminStore
	}
	return m.store.GrantSecurityAdmin(ctx, string(org), string(identity), string(grantedBy))
}

// RevokeSecurityAdmin removes identity's capability in org and ends the
// activations it holds. It refuses the organisation's last holder.
func (m *Module) RevokeSecurityAdmin(ctx context.Context, org OrgID, identity IdentityID) error {
	if m.store == nil {
		return errNoSecurityAdminStore
	}
	err := m.store.RevokeSecurityAdmin(ctx, string(org), string(identity))
	if errors.Is(err, store.ErrLastSecurityAdmin) {
		return fmt.Errorf("%w: %s", ErrLastSecurityAdmin, identity)
	}
	return err
}

// SecurityAdminActivation returns the activation recorded for a session.
func (m *Module) SecurityAdminActivation(ctx context.Context, session string) (SecurityAdminActivation, bool, error) {
	if m.store == nil {
		return SecurityAdminActivation{}, false, nil
	}
	row, found, err := m.store.SecurityAdminActivation(ctx, session)
	if err != nil || !found {
		return SecurityAdminActivation{}, found, err
	}
	return activationOf(row), true, nil
}

// PutSecurityAdminActivation records a session's activation.
func (m *Module) PutSecurityAdminActivation(ctx context.Context, a SecurityAdminActivation) error {
	if m.store == nil {
		return errNoSecurityAdminStore
	}
	return m.store.PutSecurityAdminActivation(ctx, activationRow(a))
}

// DeleteSecurityAdminActivation ends the activation a session holds.
func (m *Module) DeleteSecurityAdminActivation(ctx context.Context, session string) error {
	if m.store == nil {
		return errNoSecurityAdminStore
	}
	return m.store.DeleteSecurityAdminActivation(ctx, session)
}

func activationOf(row store.SecurityAdminActivationRow) SecurityAdminActivation {
	return SecurityAdminActivation{
		Session: row.SessionHash, IdentityID: IdentityID(row.IdentityID),
		ActivatedAt: row.ActivatedAt, ExpiresAt: row.ExpiresAt,
	}
}

func activationRow(a SecurityAdminActivation) store.SecurityAdminActivationRow {
	return store.SecurityAdminActivationRow{
		SessionHash: a.Session, IdentityID: string(a.IdentityID),
		ActivatedAt: a.ActivatedAt, ExpiresAt: a.ExpiresAt,
	}
}
