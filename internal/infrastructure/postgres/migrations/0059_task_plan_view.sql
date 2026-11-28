-- An OpenUI Lang view of a task's plan, rendered on the approval card.

-- +goose Up
ALTER TABLE tasks ADD COLUMN plan_view text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE tasks DROP COLUMN plan_view;
