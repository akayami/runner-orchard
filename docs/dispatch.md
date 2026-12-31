# On-demand runner dispatch

`orchard dispatch` finds queued GitHub Actions jobs and starts one single-use
(JIT) runner for each, on the best free machine. `orchard agent` runs on each
Linux Docker host and starts the runner containers. Both are off unless
deployed; the console works without them.

    GitHub  <--poll 30 s--  dispatcher (2 pods)  <--long poll--  agent on a host
                              |        |
                          PostgreSQL   +--Kubernetes API--> one-shot Job

The dispatcher is a separate Deployment. The console keeps telemetry and
enrollments in memory, so it stays at one replica.

## Going back to an older version

The database only grows: new tables, new columns with a default or without one, never
a rename, a removal or a stricter rule. So the version before works with the newer
database; `scripts/test-way-back.sh <older ref>` runs its tests that way (on an empty
database), and every pull request does so. Settings are different: a version does not
start with a setting it does not know. Add a new setting only after the version that
knows it is live, and take it out before, or together with, going back.

## Plan: hosts and tiers

The plan is JSON: `hosts` (slots with labels, runner group, allowed
repositories; kind `agent`, `kubernetes` or `github`) and ordered `tiers` of
host names. It is stored in PostgreSQL so
both pods always use the same one. A pod writes its configured plan at start
only when `revision` is higher than the stored one: **raise `revision` with every
change.** `name` allows more than one plan later; only `default` is used now.

With `private_repositories` in the configuration, the dispatcher reads the queues
of every private repository of the organization that is not archived, besides the
listed `repositories`. It reads the list every 5 minutes, so a new repository needs
no change. In a slot, `"repositories": ["private"]` allows all of them (not on the
github host, where every repository needs its own key); jobs with code from a fork
need the repository's name in the slot. The runner groups must not allow public
repositories: a runner takes any matching job its group allows. A repository that becomes
public is no longer served. When GitHub does not return the list, the last one
stays in use and the status shows the error.

A job matches a slot when all its labels are among the slot's labels (ignoring
case) and the slot allows its repository. GitHub does not say which runner group
a queued job asks for; labels must therefore be enough to choose a slot.

For each queued job, oldest first: walk tiers, hosts and slots in order and take
the first free match. A tier with `overflow_delay_seconds` is skipped until the
job has waited that long, but only while an earlier tier has a live matching slot
that is merely busy. If no earlier tier can run the job, there is no delay —
except when GitHub's machines could take the job: the delay then caps at one
minute, so a restart of our own hosts does not hold a job back for long. A tier
with `only_without` naming the github host serves the job only while that host
is used up, cannot be used or is off.

A slot that becomes free gets the next job from the list of the last poll at once.

`exclusive` slots (an emulator on a small host) never share the host: they start
only when every other slot of the host has been free for
`exclusive_idle_seconds`, and nothing else starts while one is active.

## Life of a dispatch

`reserved` -> `claimed` -> `running` -> `done`; or `expired`, `failed`, `cancelled`.

- **reserved:** one transaction inserts the row. Partial unique indexes allow one
  waiting dispatch per job and one active dispatch per slot, so two pods cannot
  start the same job twice. There is no leader.
- **claimed:** the pod that talks to the host (or to the Kubernetes pod) changes
  the row first, then asks GitHub for the JIT configuration and returns it in the
  same response. The configuration is a credential: it is never logged, stored in
  the database, put in a Kubernetes object, or put in container settings.
- **running:** the runner has a job. GitHub does not tie a runner to one job, so it
  may take another matching one. The original job, if still queued, may then be
  dispatched again.
- **Not picked up within `claim_timeout_seconds` (120; a Kubernetes pod has
  `start_timeout_seconds`, 600, to start):** ask GitHub. Busy: running.
  Otherwise delete the runner first, then release job and slot. GitHub refuses to
  delete a busy runner, so a job that starts at that moment is safe.
- A job is dispatched again only when a poll that began at least 10 s after the
  last change of its previous dispatch still shows it queued. After failures it
  waits 15 s, 30 s, ... up to 10 minutes, and prefers hosts that did not fail.

## GitHub's machines as a host

A host with kind `github` uses GitHub's own machines instead of an agent. When a
job is placed there, the dispatcher starts a small workflow in the job's own
repository with `workflow_dispatch`. The workflow file is the same one in every
repository of the host (`workflow`, started from `ref`); it starts one
single-use runner whose JIT configuration arrives as an input. Workflow inputs
are visible in the run, so the configuration is sealed first: `Seal` encrypts it
with RSA-OAEP (SHA-256) plus AES-256-GCM (base64 of the encrypted key, nonce and
ciphertext; the runner name authenticates it), and the workflow decrypts it with
the repository's private key.

The settings live in `github_hosted`: `workflow`, `ref`, `public_keys` (per
repository, base64 DER RSA public key, at least 3072 bits), `day_limit_usd` and
`month_limit_usd` (0 < day ≤ month ≤ 1000), and `disabled` to take the host out
without a new plan. The dispatcher reads the organization's Actions usage report
every 5 minutes; a report older than 30 minutes is no report.

The host is in one of four states: `available`; `used up` when the day or month
limit would be crossed by one more machine; `cannot be used` without a fresh
usage report or for an hour after three failed starts in a row; and `off`. A tier
with `only_without` naming this host is used only while it is `used up`, `cannot
be used` or `off`; jobs of repositories without a github slot use it as if there
were no such host. A job that this host could take waits for that tier as long as
it would for this host, if that is longer. A job waits for a tier by its `overflow_delay_seconds` (see
above); forks are never placed on GitHub's machines. Give the host's slots a
runner group that only their repositories may use: a runner takes any matching
job its group allows, and a job on the machine could get at the private key.

The credential needs `Actions: write` on the repositories (to start the
workflow) and `Administration: read` on the organization (for
the usage report). A start that fails marks the dispatch `failed` ("GitHub did
not start the machine"). A runner that took no job within five minutes is removed
and counts as a failed start, unless its job no longer waits.

Slots with `free_disk` ask the workflow to remove preinstalled software first,
before the runner takes the job. Do not let the labels of such a slot overlap
with other github slots: a runner may take any matching job, so it would run on
the wrong disk budget.

The limits compare with the list price of the free minutes used this month and
today, not with money spent. Public repositories are left out: their minutes are
free and do not come out of the organization's free minutes. While the list of
repositories is unknown, every minute counts. As soon as GitHub bills any minute of
the month, the host is used up whatever the limits say. Jobs on GitHub's machines that
the dispatcher did not start are added as soon as the watch sees them; one that still
runs counts as 20 minutes or more. The status shows the use of each
repository, and what GitHub really billed for minutes (storage is not included).

## Watch for jobs that bypass the dispatcher

With `"github_machines_watch": {"since": "2030-01-01T00:00:00Z"}` the dispatcher
looks every minute at the newest runs of every private repository, also runs that
took only seconds, and follows each run until it is over. A job on one of GitHub's own machines is reported, unless the
dispatcher started it: the run must be the first attempt of the `github_hosted`
workflow, and its title (`run-name`) must contain the runner name of a dispatch of
that repository that no other run has used. GitHub shows the title a moment late, so
a run of that workflow without a known name is reported only after 2 minutes. Nothing is cancelled. Public
repositories and runs before `since` are left out.

`allowed` lists workflows that may use GitHub's machines on purpose, each as
`owner/repository/file.yml`. It holds for that file on the branch `main` when the run
was started by hand or by another workflow (`workflow_dispatch`); every other run is
reported. Their minutes count in the limits like all others.

A report names repository, workflow, job, labels, link and time. It stays until a
later run of the same workflow and event has no such job (a skipped job proves
nothing), or the workflow is deleted or disabled. Dependabot's own runs are left
out: they use no minutes. So a corrected workflow that
runs only for releases stays in the list until its next run.

Second check: the usage report's minutes of today and yesterday (UTC) are compared
with the jobs the watch knows. More than 2 unexplained minutes are reported as the
workflow `(usage report)`.

Jobs that nobody will take: every minute the watch also looks at the repositories
that are not served, such as public ones. A job there that asks for labels of our
slots and has waited 10 minutes is shown as a problem in the Dispatch view, as
`unserved` in the status, and as `orchard_unserved_job_since_seconds{repository,ci_job,url}`
(the oldest one of each repository). Without such a job the metric is one series
without these labels and with the value 0, so an alert needs `> 0`; while the watch is
switched on, no series at all means a fault. It only warns: correct `runs-on`, or
serve the repository.

It appears in the status (`watch`), in the Dispatch view, and in the metrics:
`orchard_stray_workflow_first_seconds{repository,workflow,ci_job,url}` and
`orchard_watch_last_ok_seconds`, the time when both checks last ran without a
problem. Alert
on both: when GitHub does not answer, the watch is blind.

`orchard_github_month_usd` and `orchard_github_month_limit_usd` are the use of this
month and its limit, as the status shows them, for an alert before it is used up.
They are the estimate at list price, not billed money, and are missing while there is
no fresh usage report or the `github` host is off.

## Agent protocol

`POST /api/dispatch/v1/poll`, bearer token (the plan holds only its SHA-256), at
most 25 s. The agent has one request open at a time; `seq` only grows, and an older
request is ignored unless the host was silent for 45 s. A slot reported free has no runner: the server ends whatever
dispatch it had there. When the local gate closes, the agent drops the open
request and polls with `ready: false`; running jobs finish. A start that arrives
anyway is returned in `rejected`.

`stop` lists dispatches whose GitHub runner is already deleted. The agent stops the
container only when it has no `Runner.Worker` process. Unknown never means idle.

`POST /api/dispatch/v1/claim` serves Kubernetes pods. The Job object holds a random
token that works once, for one dispatch, until it expires.

## Setup

- `orchard dispatch -config FILE`, see `config/dispatch.example.json`. Environment:
  `DATABASE_URL` (a database of its own; the tables are created at start) and
  `GITHUB_TOKEN`, or `github_app` in the file. The credential needs read access to
  Actions of the repositories and write access to the organization's self-hosted
  runners. A GitHub App is better: it has a request limit of its own.
- Each pod polls every `poll_seconds` (30). A timestamp in PostgreSQL keeps the pods
  at least half of that apart, so two pods together look about every 15 s and a
  single one every 30 s. Unchanged answers are free (ETag), but a running workflow
  changes often: allow about 120 requests an hour for each pod and active run. A pod
  polls once a minute below 1500 requests left, every two minutes below 500.
  Watch `orchard_dispatch_github_requests_left`.
- GitHub's lists of queued and running runs sometimes lack a waiting run for
  minutes. Each poll therefore also looks at the 20 newest runs of a repository. A job
  found only there twice is logged ("missing in GitHub's lists").
- Agent token: `openssl rand -hex 32`; the plan gets its SHA-256
  (`printf %s TOKEN | sha256sum`). Use HTTPS between agent and dispatcher: answers
  contain runner credentials.
- Do not give a slot labels that another system also serves (a static runner or an
  ARC scale set): both start a runner for the same job. The surplus runner is
  removed after the claim timeout.
- Look at `GET /api/dispatch/v1/status` for hosts, active and recent dispatches.
  It also has `plan_hosts` (each slot's state and why it is unavailable),
  `queued_jobs` (at most 100, with `queued_total`) and `history` (50 ended
  dispatches). The console's Dispatch view shows these (see `docs/console.md`).
  It has no token hashes or claim data.

## The job a runner really had

GitHub may give a runner another matching job than the one it was started for.
A poll records the job it sees on each runner, also a finished one while its run
goes on, and after the dispatch ends the dispatcher reads that job's conclusion
(`GET /repos/{repo}/actions/jobs/{id}`): at most 8 tries with doubling waits from
30 s, and none below 1500 requests left. For a runner whose job no poll saw, it
looks for the runner in the run of the job it was started for: at most 3 tries,
and only within 7 days. If that finds nothing, for example because the runner took
the last job of another run, the history shows "Unknown job" and "result
unknown", and names the job the runner was started for.
This changes nothing about which job is started where.

The tables are upgraded at start by adding columns, so old and new pods can run
together. The queue list is empty until a new pod has polled.
