-- +goose Up
-- One approval can cover a sequence of actions, approved in one act. The
-- request's own action columns describe the first action; actions lists all of
-- them in the order they run, each with the decision and digest that bind its
-- approval.
ALTER TABLE approvals.requests ADD COLUMN actions jsonb NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE approvals.requests DROP COLUMN actions;
