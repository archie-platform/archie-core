-- +goose Up
ALTER TABLE judgement.policy_sets
    DROP CONSTRAINT IF EXISTS policy_sets_kind_check;
ALTER TABLE judgement.policy_sets
    ADD CONSTRAINT policy_sets_kind_check
    CHECK (kind IN ('hard_rules', 'change_request', 'basic'));

-- +goose Down
ALTER TABLE judgement.policy_sets
    DROP CONSTRAINT IF EXISTS policy_sets_kind_check;
ALTER TABLE judgement.policy_sets
    ADD CONSTRAINT policy_sets_kind_check
    CHECK (kind IN ('hard_rules', 'change_request'));
