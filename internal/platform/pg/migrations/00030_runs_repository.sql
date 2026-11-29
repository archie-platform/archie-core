-- +goose Up
-- The repository a run touches while it executes, resolved from its input when
-- it is queued. Two runs that name the same repository must not run together:
-- they clone, branch and push to one remote, so whichever finishes second loses
-- the other's work.
ALTER TABLE runs.runs ADD COLUMN repository text;

-- Only a running run holds its repository. A run with no worker, suspended for
-- a signal, an approval or a callee, holds nothing, so the queue keeps moving.
CREATE UNIQUE INDEX runs_one_holder_per_repository ON runs.runs (repository)
    WHERE state = 'running' AND repository IS NOT NULL;

-- +goose Down
DROP INDEX runs.runs_one_holder_per_repository;
ALTER TABLE runs.runs DROP COLUMN IF EXISTS repository;
