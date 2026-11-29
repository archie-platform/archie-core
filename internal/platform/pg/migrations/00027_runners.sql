-- +goose Up
CREATE SCHEMA runners;

-- A registration token is shown once and exchanged for a runner credential. Only
-- the SHA-256 of either is stored.
CREATE TABLE runners.registration_tokens (
    id         uuid PRIMARY KEY,
    org_id     text NOT NULL,
    token_hash text NOT NULL UNIQUE,
    labels     jsonb NOT NULL,
    created_by text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    used_at    timestamptz,
    runner_id  uuid
);

CREATE TABLE runners.runners (
    id              uuid PRIMARY KEY,
    org_id          text NOT NULL,
    name            text NOT NULL,
    labels          jsonb NOT NULL,
    credential_hash text NOT NULL UNIQUE,
    registered_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at    timestamptz,
    revoked_at      timestamptz
);
ALTER TABLE runners.registration_tokens
    ADD FOREIGN KEY (runner_id) REFERENCES runners.runners (id) ON DELETE SET NULL;

-- A job is one judged connector action a runner carries out. A runner leases it
-- for a limited time and every write it makes is fenced by the lease token, so
-- a runner that lost its lease can neither renew nor report. A lease that
-- expires makes the job claimable again until attempts runs out. The
-- idempotency key makes enqueueing the same action twice return one job.
CREATE TABLE runners.jobs (
    id               uuid PRIMARY KEY,
    org_id           text NOT NULL,
    installation_id  uuid NOT NULL,
    label            text NOT NULL,
    action           text NOT NULL,
    input            jsonb NOT NULL,
    idempotency_key  text NOT NULL DEFAULT '',
    digest           text NOT NULL,
    package          jsonb NOT NULL,
    state            text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'leased', 'finished')),
    runner_id        uuid REFERENCES runners.runners (id) ON DELETE SET NULL,
    lease_token      uuid,
    lease_expires_at timestamptz,
    attempts         integer NOT NULL DEFAULT 0,
    output           text NOT NULL DEFAULT '',
    failure          text NOT NULL DEFAULT '',
    error            text NOT NULL DEFAULT '',
    created_at       timestamptz NOT NULL DEFAULT now(),
    finished_at      timestamptz,
    CHECK ((state = 'leased') = (lease_token IS NOT NULL)),
    CHECK ((state = 'finished') = (finished_at IS NOT NULL))
);
CREATE UNIQUE INDEX jobs_by_key ON runners.jobs (org_id, installation_id, idempotency_key) WHERE (idempotency_key <> '');
CREATE INDEX jobs_claimable ON runners.jobs (label, created_at) WHERE (state <> 'finished');

CREATE TABLE runners.job_logs (
    job_id uuid NOT NULL REFERENCES runners.jobs (id) ON DELETE CASCADE,
    seq    bigint GENERATED ALWAYS AS IDENTITY,
    line   text NOT NULL,
    at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (job_id, seq)
);

-- +goose Down
DROP SCHEMA runners CASCADE;
