-- The signature result and address of the captured event that started a
-- binding task, so the run-time access check evaluates the facts the
-- dispatch check did.

-- +goose Up
ALTER TABLE tasks
	ADD COLUMN binding_signature text NOT NULL DEFAULT '',
	ADD COLUMN binding_addr text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE tasks DROP COLUMN binding_signature, DROP COLUMN binding_addr;
