-- +goose Up
-- Who last changed the organisation's settings: an identity id, empty until
-- someone saves them.
ALTER TABLE governance.settings
    ADD COLUMN updated_by text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE governance.settings
    DROP COLUMN IF EXISTS updated_by;
