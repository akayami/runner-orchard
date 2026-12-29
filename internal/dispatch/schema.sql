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
-- Columns added later: tables exist already, and older pods insert without them.
ALTER TABLE hosts ADD COLUMN IF NOT EXISTS reported text[]; -- all slots in the last report
-- The queue as the last poll saw it, for the status of either pod.
CREATE TABLE IF NOT EXISTS queue (
  plan text PRIMARY KEY,
  observed timestamptz NOT NULL,
  total int NOT NULL,
  jobs jsonb NOT NULL,
  errors jsonb NOT NULL
);
-- The organization's last Actions usage report, one row.
CREATE TABLE IF NOT EXISTS github_usage (
  one boolean PRIMARY KEY CHECK (one),
  read_at timestamptz NOT NULL,
  month_usd float8 NOT NULL,
  day_usd float8 NOT NULL
);
ALTER TABLE github_usage
  ADD COLUMN IF NOT EXISTS billed_usd float8,
  ADD COLUMN IF NOT EXISTS repositories jsonb;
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
-- The job the runner really had, which may differ from job_id.
ALTER TABLE dispatches
  ADD COLUMN IF NOT EXISTS run_job_id bigint,
  ADD COLUMN IF NOT EXISTS run_repository text,
  ADD COLUMN IF NOT EXISTS run_job_name text,
  ADD COLUMN IF NOT EXISTS run_url text,
  ADD COLUMN IF NOT EXISTS run_queued_at timestamptz,
  ADD COLUMN IF NOT EXISTS run_started_at timestamptz,
  ADD COLUMN IF NOT EXISTS run_completed_at timestamptz,
  ADD COLUMN IF NOT EXISTS conclusion text,
  ADD COLUMN IF NOT EXISTS result_check timestamptz NOT NULL DEFAULT '-infinity',
  ADD COLUMN IF NOT EXISTS result_tries int NOT NULL DEFAULT 0;
ALTER TABLE dispatches ADD COLUMN IF NOT EXISTS run_title text;
ALTER TABLE dispatches ADD COLUMN IF NOT EXISTS github_run bigint; -- the run on GitHub's machine
-- The watch for jobs on GitHub's machines (watch.go). The runs it has seen:
CREATE TABLE IF NOT EXISTS watched_runs (
  run_id bigint PRIMARY KEY,
  repository text NOT NULL,
  attempt int NOT NULL,
  done boolean NOT NULL, -- read after it had ended
  first timestamptz NOT NULL DEFAULT now(),
  at timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS github_jobs (
  job_id bigint PRIMARY KEY,
  repository text NOT NULL,
  started timestamptz NOT NULL,
  minutes float8 NOT NULL,
  ours boolean NOT NULL -- started by the dispatcher
);
CREATE TABLE IF NOT EXISTS strays (
  repository text NOT NULL,
  workflow text NOT NULL,
  event text NOT NULL,
  job text NOT NULL,
  machine text NOT NULL,
  url text NOT NULL,
  first timestamptz NOT NULL,
  last_url text NOT NULL,
  last timestamptz NOT NULL,
  runs int NOT NULL,
  jobs text[] NOT NULL, -- names of all such jobs
  PRIMARY KEY (repository, workflow, event)
);
CREATE TABLE IF NOT EXISTS watch_state (
  one boolean PRIMARY KEY CHECK (one),
  ok timestamptz, -- the last pass without a problem
  problem text NOT NULL DEFAULT '',
  usage_ok timestamptz, -- the same for the usage report
  usage_problem text NOT NULL DEFAULT ''
);
ALTER TABLE watch_state ADD COLUMN IF NOT EXISTS unserved jsonb;
CREATE INDEX IF NOT EXISTS dispatches_runner ON dispatches (runner_id) WHERE runner_id > 0;
CREATE INDEX IF NOT EXISTS dispatches_result ON dispatches (result_check) WHERE run_job_id IS NOT NULL AND conclusion IS NULL;
-- One runner on its way per job; a running one may have taken another job.
CREATE UNIQUE INDEX IF NOT EXISTS dispatches_job ON dispatches (job_id) WHERE state IN ('reserved', 'claimed');
-- One runner per slot.
CREATE UNIQUE INDEX IF NOT EXISTS dispatches_slot ON dispatches (host, slot) WHERE state IN ('reserved', 'claimed', 'running');
CREATE INDEX IF NOT EXISTS dispatches_by_job ON dispatches (job_id);
CREATE INDEX IF NOT EXISTS dispatches_cleanup ON dispatches (id) WHERE ended IS NOT NULL AND NOT runner_gone;
