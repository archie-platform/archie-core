-- +goose Up
-- How many runs one engine executes at once. The engine gates claims on this
-- value, so an operator changes it without a restart. The check refuses a value
-- outside the engine's range as well as the handler does.
ALTER TABLE governance.settings
    ADD COLUMN run_concurrency integer NOT NULL DEFAULT 4 CHECK (run_concurrency BETWEEN 1 AND 64);

-- +goose Down
ALTER TABLE governance.settings
    DROP COLUMN IF EXISTS run_concurrency;
