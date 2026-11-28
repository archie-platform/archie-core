-- The seeded agent identity is created by its own resumable upgrade phase.

-- +goose Up

ALTER TABLE org_upgrades DROP CONSTRAINT org_upgrades_phase_check;
ALTER TABLE org_upgrades ADD CONSTRAINT org_upgrades_phase_check
	CHECK (phase IN ('state_store', 'edastore', 'operator', 'agent'));

-- +goose Down

DELETE FROM org_upgrades WHERE phase = 'agent';
ALTER TABLE org_upgrades DROP CONSTRAINT org_upgrades_phase_check;
ALTER TABLE org_upgrades ADD CONSTRAINT org_upgrades_phase_check
	CHECK (phase IN ('state_store', 'edastore', 'operator'));
