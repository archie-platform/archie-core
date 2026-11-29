-- +goose Up
-- What an event is about, without its declared event type, so an event that
-- withdraws the subject (an issue that closed) finds the runs it started.
ALTER TABLE events.events ADD COLUMN subject_key text NOT NULL DEFAULT '';

CREATE INDEX events_subject ON events.events (org_id, source_id, subject_key)
    WHERE subject_key <> '';

-- +goose Down
ALTER TABLE events.events DROP COLUMN IF EXISTS subject_key;
