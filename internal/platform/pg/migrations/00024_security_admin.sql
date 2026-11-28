-- +goose Up
-- The security_admin capability is granted per identity and organisation, which
-- is what lets an owner or admin edit policies, roles and memberships. It is
-- kept beside the memberships rather than in them: a member holds one role, and
-- the capability adds to that role instead of replacing it.
CREATE TABLE governance.security_admin_grants (
    identity_id text NOT NULL REFERENCES governance.identities (id) ON DELETE CASCADE,
    org_id      text NOT NULL REFERENCES governance.orgs (id) ON DELETE CASCADE,
    granted_by  text NOT NULL,
    granted_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (identity_id, org_id)
);

-- One row per signed-in session in which the holder asserted their passkey. The
-- session is the account session's token hash, so ending the session ends the
-- activation.
CREATE TABLE governance.security_admin_activations (
    session_hash text PRIMARY KEY,
    identity_id  text NOT NULL REFERENCES governance.identities (id) ON DELETE CASCADE,
    activated_at timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL
);
CREATE INDEX idx_governance_security_admin_activations_expiry ON governance.security_admin_activations (expires_at);

-- An instance that existed before this capability has an owner with no grant,
-- and nobody could give them one. Each organisation's owners inherit it here.
INSERT INTO governance.security_admin_grants (identity_id, org_id, granted_by)
SELECT m.identity_id, m.org_id, m.identity_id
FROM governance.memberships m
WHERE m.workspace_id IS NULL AND m.role = 'owner'
ON CONFLICT (identity_id, org_id) DO NOTHING;

-- +goose Down
DROP TABLE governance.security_admin_activations;
DROP TABLE governance.security_admin_grants;
