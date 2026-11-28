-- tasks.resume_history is the conversation of a stage that stopped on its step
-- budget, kept so the continuation after approval starts from it.

-- +goose Up

ALTER TABLE tasks ADD COLUMN resume_history jsonb NOT NULL DEFAULT 'null';

-- +goose Down

ALTER TABLE tasks DROP COLUMN resume_history;
