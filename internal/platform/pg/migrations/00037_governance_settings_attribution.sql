-- +goose Up
-- Who last changed each settings record, beside the updated_at the tables
-- already keep. authentication_settings gains updated_at with them.
ALTER TABLE governance.instructions
    ADD COLUMN updated_by text NOT NULL DEFAULT '';
ALTER TABLE governance.model_policy
    ADD COLUMN updated_by text NOT NULL DEFAULT '';
ALTER TABLE governance.authentication_settings
    ADD COLUMN updated_by text NOT NULL DEFAULT '',
    ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now();

-- +goose Down
ALTER TABLE governance.authentication_settings
    DROP COLUMN IF EXISTS updated_at,
    DROP COLUMN IF EXISTS updated_by;
ALTER TABLE governance.model_policy
    DROP COLUMN IF EXISTS updated_by;
ALTER TABLE governance.instructions
    DROP COLUMN IF EXISTS updated_by;
