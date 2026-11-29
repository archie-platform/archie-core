-- +goose Up
-- The hash of the admin token an operator rotated in the control plane. While
-- it is set it is authoritative, and the hash in config.toml stops working, so
-- a leaked token is revoked by rotating rather than by restarting the binary.
ALTER TABLE governance.authentication_settings
    ADD COLUMN admin_token_sha256 text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE governance.authentication_settings
    DROP COLUMN IF EXISTS admin_token_sha256;
