-- +goose Up
-- Each recorded deciding policy keeps the level that evaluated it, so a
-- decision earns a granting scope per policy instead of one level for all of
-- them.
ALTER TABLE governance.access_decisions
    ADD COLUMN decider_levels text[] NOT NULL DEFAULT '{}';

UPDATE governance.access_decisions
SET decider_levels = array_fill(level, ARRAY[cardinality(policies)])
WHERE cardinality(policies) > 0;

DROP INDEX IF EXISTS governance.idx_governance_access_decisions_dedup;
CREATE UNIQUE INDEX idx_governance_access_decisions_dedup
    ON governance.access_decisions
    (org_id, principal, action, resource_kind, resource_id, outcome, level, policies, decider_levels, minute_at);

-- +goose Down
DROP INDEX IF EXISTS governance.idx_governance_access_decisions_dedup;
CREATE UNIQUE INDEX idx_governance_access_decisions_dedup
    ON governance.access_decisions
    (org_id, principal, action, resource_kind, resource_id, outcome, level, policies, minute_at);
ALTER TABLE governance.access_decisions
    DROP COLUMN IF EXISTS decider_levels;
