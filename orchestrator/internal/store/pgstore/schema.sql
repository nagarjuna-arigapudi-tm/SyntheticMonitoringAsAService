-- synmon-aas orchestrator schema. Applied idempotently at startup.

CREATE TABLE IF NOT EXISTS jobs (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE,
    type        TEXT NOT NULL,
    enabled     BOOLEAN NOT NULL DEFAULT TRUE,
    spec        JSONB NOT NULL,
    version     INTEGER NOT NULL DEFAULT 1,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Primary source of truth for the job <-> monitoring center relation.
CREATE TABLE IF NOT EXISTS job_centers (
    job_id  TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    center  TEXT NOT NULL,
    PRIMARY KEY (job_id, center)
);
CREATE INDEX IF NOT EXISTS job_centers_center ON job_centers(center);

CREATE TABLE IF NOT EXISTS centers (
    name         TEXT PRIMARY KEY,
    region       TEXT NOT NULL DEFAULT '',
    platform     TEXT NOT NULL DEFAULT '',
    description  TEXT NOT NULL DEFAULT '',
    shared_key   BYTEA,
    key_hash     TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS workers (
    center      TEXT NOT NULL,
    id          TEXT NOT NULL,
    host        TEXT NOT NULL DEFAULT '',
    version     TEXT NOT NULL DEFAULT '',
    capacity    INTEGER NOT NULL DEFAULT 1,
    running     INTEGER NOT NULL DEFAULT 0,
    kinds       TEXT NOT NULL DEFAULT '',
    first_seen  TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (center, id)
);

-- Scheduler cursor: next run time per job/center. Survives scheduler crashes.
CREATE TABLE IF NOT EXISTS schedule_state (
    job_id       TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    center       TEXT NOT NULL,
    next_run_at  TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (job_id, center)
);

-- Runs. status='pending' rows are the scheduler -> liaison hand-off queue.
CREATE TABLE IF NOT EXISTS runs (
    id                TEXT PRIMARY KEY,
    job_id            TEXT NOT NULL,
    job_name          TEXT NOT NULL,
    job_type          TEXT NOT NULL,
    job_version       INTEGER NOT NULL,
    max_attempts      INTEGER NOT NULL DEFAULT 2,
    center            TEXT NOT NULL,
    scheduled_at      TIMESTAMPTZ NOT NULL,
    status            TEXT NOT NULL,
    attempt           INTEGER NOT NULL DEFAULT 1,
    worker            TEXT NOT NULL DEFAULT '',
    preferred_worker  TEXT NOT NULL DEFAULT '',
    lease_token       TEXT NOT NULL DEFAULT '',
    lease_expires_at  TIMESTAMPTZ,
    handed_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at        TIMESTAMPTZ,
    finished_at       TIMESTAMPTZ,
    result            JSONB,
    error             TEXT NOT NULL DEFAULT '',
    report_status     TEXT NOT NULL DEFAULT '',
    report_attempts   INTEGER NOT NULL DEFAULT 0,
    report_error      TEXT NOT NULL DEFAULT '',
    UNIQUE (job_id, center, scheduled_at)
);
CREATE INDEX IF NOT EXISTS runs_pending ON runs(center, scheduled_at) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS runs_leased ON runs(lease_expires_at) WHERE status IN ('assigned','running');
CREATE INDEX IF NOT EXISTS runs_report ON runs(scheduled_at) WHERE report_status = 'pending';
CREATE INDEX IF NOT EXISTS runs_job ON runs(job_id, scheduled_at DESC);

-- Leadership leases: one active holder per role across primary and DR sites.
CREATE TABLE IF NOT EXISTS leases (
    role        TEXT PRIMARY KEY,
    holder      TEXT NOT NULL,
    site        TEXT NOT NULL DEFAULT '',
    epoch       BIGINT NOT NULL DEFAULT 1,
    expires_at  TIMESTAMPTZ NOT NULL,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS secrets (
    name         TEXT PRIMARY KEY,
    description  TEXT NOT NULL DEFAULT '',
    ciphertext   BYTEA NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Cost tracking: every VM / OpenShift workload the offering runs on.
CREATE TABLE IF NOT EXISTS resources (
    id          TEXT PRIMARY KEY,
    component   TEXT NOT NULL,
    kind        TEXT NOT NULL,
    site        TEXT NOT NULL DEFAULT '',
    spec        JSONB NOT NULL,
    meta        JSONB,
    started_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    stopped_at  TIMESTAMPTZ,
    last_seen   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS app_config (
    key    TEXT PRIMARY KEY,
    value  TEXT NOT NULL
);

-- Release 0.3 (schema 3): tenants. A job belongs to an ORG and a business
-- unit; names are unique per ORG. The columns are the source of truth for the
-- scope, so a 0.2 service that rewrites the spec cannot move a job out of its
-- ORG. Expand-only: 0.2 services keep working against this schema.
ALTER TABLE jobs ADD COLUMN IF NOT EXISTS org TEXT NOT NULL DEFAULT 'default';
ALTER TABLE jobs ADD COLUMN IF NOT EXISTS bu  TEXT NOT NULL DEFAULT 'default';
ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_name_key;
CREATE UNIQUE INDEX IF NOT EXISTS jobs_org_name ON jobs(org, name);
