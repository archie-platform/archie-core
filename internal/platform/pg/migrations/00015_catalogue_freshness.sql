-- +goose Up
ALTER TABLE connectors.catalogue_source
    ADD COLUMN generation bigint NOT NULL DEFAULT 0,
    ADD COLUMN default_newest_issued_at timestamptz;

ALTER TABLE connectors.package_versions ADD COLUMN catalogue_digest text NOT NULL DEFAULT '';
UPDATE connectors.packages SET update_policy = 'manual' WHERE contract = 'guard';

-- +goose Down
ALTER TABLE connectors.package_versions DROP COLUMN catalogue_digest;
ALTER TABLE connectors.catalogue_source DROP COLUMN default_newest_issued_at, DROP COLUMN generation;
