-- +goose Up
ALTER TABLE governance.settings
    ADD COLUMN sandbox_agents_per_run integer NOT NULL DEFAULT 4;

-- +goose Down
ALTER TABLE governance.settings
    DROP COLUMN IF EXISTS sandbox_agents_per_run;
