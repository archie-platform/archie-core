-- +goose Up
INSERT INTO governance.orgs (id, name) VALUES ('org-sys', 'System')
ON CONFLICT (id) DO NOTHING;

INSERT INTO governance.workspaces (id, org_id, name) VALUES ('default', 'org-sys', 'Default')
ON CONFLICT (org_id, id) DO NOTHING;

-- +goose Down
-- The built-in rows may own user data. Keep them on downgrade.
SELECT 1;
