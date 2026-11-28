-- What a parked task is missing, so the dashboard can route to the fix.

-- +goose Up
ALTER TABLE tasks ADD COLUMN park_blocker text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE tasks DROP COLUMN park_blocker;
