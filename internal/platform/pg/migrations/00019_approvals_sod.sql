-- +goose Up
ALTER TABLE approvals.requests
    ADD COLUMN initiator_id text NOT NULL DEFAULT '',
    ADD COLUMN require_sod boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE approvals.requests
    DROP COLUMN require_sod,
    DROP COLUMN initiator_id;
