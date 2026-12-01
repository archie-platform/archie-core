-- +goose Up
-- A connector runs as a package inside the archie process, so no installation
-- starts a binary: nothing gave it process arguments or a host environment.
-- Both columns held a value that no reader used.
ALTER TABLE connectors.installations
    DROP COLUMN env,
    DROP COLUMN args;

-- +goose Down
ALTER TABLE connectors.installations
    ADD COLUMN env jsonb NOT NULL DEFAULT '[]',
    ADD COLUMN args jsonb NOT NULL DEFAULT '[]';
