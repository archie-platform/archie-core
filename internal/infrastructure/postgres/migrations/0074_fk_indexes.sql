-- +goose Up
-- Postgres does not index the referencing side of a foreign key, so a parent
-- delete or key update scans the child table for each referencing row. These
-- indexes back the six child lookups that had no matching index.
CREATE INDEX idx_identity_aliases_identity_id ON identity_aliases (identity_id);
CREATE INDEX idx_identity_subjects_identity_id ON identity_subjects (identity_id);
CREATE INDEX idx_memberships_org_id ON memberships (org_id);
CREATE INDEX idx_org_agents_org_id ON org_agents (org_id);
CREATE INDEX idx_installed_package_requirements_org_id_required_name ON installed_package_requirements (org_id, required_name);
CREATE INDEX idx_tasks_handoff_from_task_id ON tasks (handoff_from_task_id);

-- +goose Down

DROP INDEX idx_tasks_handoff_from_task_id;
DROP INDEX idx_installed_package_requirements_org_id_required_name;
DROP INDEX idx_org_agents_org_id;
DROP INDEX idx_memberships_org_id;
DROP INDEX idx_identity_subjects_identity_id;
DROP INDEX idx_identity_aliases_identity_id;
