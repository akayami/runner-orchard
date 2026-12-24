CREATE TABLE IF NOT EXISTS plans (
  name text PRIMARY KEY,
  revision bigint NOT NULL,
  plan jsonb NOT NULL
);
-- When any pod last began a poll, one row for each plan.
CREATE TABLE IF NOT EXISTS polls (
  plan text PRIMARY KEY,
  last timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS jobs (
  job_id bigint PRIMARY KEY,
  first_seen timestamptz NOT NULL,
  last_seen timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS hosts (
  host text PRIMARY KEY,
  seq bigint NOT NULL,
  ready boolean NOT NULL,
  free_slots text[] NOT NULL,
  seen timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS dispatches (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  job_id bigint NOT NULL,
  repository text NOT NULL,
  job_name text NOT NULL,
  host text NOT NULL,
  slot text NOT NULL,
  state text NOT NULL,
  runner_id bigint NOT NULL DEFAULT 0,
  -- At most 63 characters: also the name of a Kubernetes Job.
  runner_name text GENERATED ALWAYS AS (left(host, 20) || '-' || left(slot, 20) || '-' || id::text) STORED,
  runner_gone boolean NOT NULL DEFAULT false,
  claim_sha256 text NOT NULL DEFAULT '',
  reason text NOT NULL DEFAULT '',
  created timestamptz NOT NULL,
  claimed_at timestamptz,
  running_at timestamptz,
  changed timestamptz NOT NULL,
  ended timestamptz,
  -- When cleanup may look at it again. Failing rows must not block others.
  next_check timestamptz NOT NULL DEFAULT '-infinity'
);
-- One runner on its way per job; a running one may have taken another job.
CREATE UNIQUE INDEX IF NOT EXISTS dispatches_job ON dispatches (job_id) WHERE state IN ('reserved', 'claimed');
-- One runner per slot.
CREATE UNIQUE INDEX IF NOT EXISTS dispatches_slot ON dispatches (host, slot) WHERE state IN ('reserved', 'claimed', 'running');
CREATE INDEX IF NOT EXISTS dispatches_by_job ON dispatches (job_id);
CREATE INDEX IF NOT EXISTS dispatches_cleanup ON dispatches (id) WHERE ended IS NOT NULL AND NOT runner_gone;
