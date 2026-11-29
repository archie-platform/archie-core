-- +goose Up

-- One row per organisation records that its starter policies, controls and
-- workflows were drafted. The row is the claim that keeps two processes from
-- drafting at once; a drafting claim that outlives its process is taken over.
CREATE TABLE proposals.first_run (
    org_id      text PRIMARY KEY,
    state       text NOT NULL CHECK (state IN ('drafting', 'done', 'failed')),
    started_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    drafted     integer NOT NULL DEFAULT 0,
    error       text NOT NULL DEFAULT '',
    CHECK ((state = 'drafting') = (finished_at IS NULL))
);

-- A starter item has at most one live proposal, so drafting twice, or on two
-- processes, never duplicates a draft. A rejected one can be drafted again.
CREATE UNIQUE INDEX proposals_one_live_starter ON proposals.proposals (org_id, (evidence ->> 'starter'))
    WHERE evidence ->> 'starter' IS NOT NULL AND state IN ('pending', 'approved', 'published');

-- Every model call the module makes: the whole request and response, so a
-- review can see what the model was asked and what it answered. No
-- credential is part of either.
CREATE TABLE proposals.model_calls (
    id         uuid PRIMARY KEY,
    org_id     text NOT NULL,
    purpose    text NOT NULL,
    model      text NOT NULL DEFAULT '',
    request    jsonb NOT NULL,
    response   jsonb,
    error      text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX model_calls_by_time ON proposals.model_calls (org_id, created_at DESC);

-- +goose Down
DROP TABLE proposals.model_calls;
DROP INDEX proposals.proposals_one_live_starter;
DROP TABLE proposals.first_run;
