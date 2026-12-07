-- +goose Up
-- An event keeps the label of the source it arrived from, so a list can still
-- say where it came from after the source is deleted: the source reference is
-- cleared on delete, and a schedule tick has no source to begin with.
ALTER TABLE events.events ADD COLUMN source_label text NOT NULL DEFAULT '';

UPDATE events.events e
SET source_label = s.label
FROM events.sources s
WHERE s.id = e.source_id;

-- +goose Down
ALTER TABLE events.events DROP COLUMN source_label;
