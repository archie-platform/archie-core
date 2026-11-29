-- +goose Up
CREATE SCHEMA runs;

CREATE TABLE runs.runs (
    id               uuid PRIMARY KEY,
    org_id           text NOT NULL,
    workflow_id      uuid,
    start_key        text,
    input            jsonb NOT NULL,
    state            text NOT NULL CHECK (state IN ('queued', 'running', 'waiting', 'succeeded', 'failed', 'cancelled', 'parked', 'waiting_approval', 'declined')),
    lease_token      uuid,
    lease_owner      text,
    lease_expires_at timestamptz,
    deadline_at      timestamptz,
    wake_at          timestamptz,
    waiting_for      text,
    cancel_requested boolean NOT NULL DEFAULT false,
    attempts         integer NOT NULL DEFAULT 0,
    result           jsonb,
    outputs          jsonb,
    error            text,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    finished_at      timestamptz,
    workflow_version integer NOT NULL DEFAULT 1,
    dry              boolean NOT NULL DEFAULT false,
    overlay          jsonb,
    detail           text,
    parent_run_id    uuid REFERENCES runs.runs (id) ON DELETE CASCADE,
    parent_signal    text,
    call_depth       integer NOT NULL DEFAULT 0,
    UNIQUE (org_id, start_key),
    -- Only a test run of a document that isn't a workflow yet has no workflow.
    CHECK (dry OR workflow_id IS NOT NULL)
);
CREATE INDEX runs_claimable ON runs.runs (created_at) WHERE (state IN ('queued', 'waiting', 'running'));
CREATE INDEX runs_runs_parent ON runs.runs (parent_run_id) WHERE (parent_run_id IS NOT NULL);

CREATE TABLE runs.steps (
    run_id      uuid NOT NULL REFERENCES runs.runs (id) ON DELETE CASCADE,
    seq         integer NOT NULL,
    name        text NOT NULL,
    outcome     text NOT NULL CHECK (outcome IN ('done', 'failed', 'unknown')),
    output      json,
    error       text,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, seq)
);

CREATE TABLE runs.signals (
    run_id      uuid NOT NULL REFERENCES runs.runs (id) ON DELETE CASCADE,
    key         text NOT NULL,
    payload     jsonb NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, key)
);

-- A workflow is the kind table for workflow artefacts; its name, active state,
-- retirement, versions and draft live in proposals.artefacts under the same id.
CREATE TABLE runs.workflows (
    id         uuid PRIMARY KEY,
    org_id     text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP SCHEMA runs CASCADE;
