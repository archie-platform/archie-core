-- tasks.restart_requeues counts the daemon restarts that re-queued the task
-- while it ran; at the cap the task parks, and an operator retry resets it.

-- +goose Up

ALTER TABLE tasks ADD COLUMN restart_requeues bigint NOT NULL DEFAULT 0;

-- +goose Down

ALTER TABLE tasks DROP COLUMN restart_requeues;
