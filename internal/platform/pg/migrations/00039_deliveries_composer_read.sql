-- +goose Up
-- Per-person read cursor for composer messages. Any composer message with
-- seq <= read_seq is considered read for that person in the organisation.
CREATE TABLE deliveries.composer_reads (
    org_id     text NOT NULL,
    person_id  text NOT NULL,
    read_seq   bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, person_id)
);

-- +goose Down
DROP TABLE IF EXISTS deliveries.composer_reads;
