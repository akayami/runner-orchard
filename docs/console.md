# Console, collector and MCP

The first console is one Go executable serving a browser UI, read-only JSON API,
seven read-only MCP tools, telemetry ingestion and Prometheus metrics. Optional
provisioning adds a new-machine approval panel; see [setup modes](setup.md).
No database, Node
runtime, persistent volume or frontend build step is needed. One replica is
intentional: data is in memory and collectors must reach the same replica.

## Build and run

Go 1.27 or later:

```bash
GOMAXPROCS=2 go build -p 2 -trimpath -o dist/orchard ./cmd/orchard
cp config/server.example.json config/local.server.json
dist/orchard serve -config config/local.server.json
```

Open http://127.0.0.1:8787. Empty GitHub scope lists are valid; host telemetry can
work on its own. To see runners, edit scopes to `orgs/your-organization` and/or
`repos/your-organization/your-private-app`. Add active-job repositories separately
as `your-organization/your-private-app`, or set `"private_repositories": true` for
every private repository of the scopes' organizations, also new ones. A scope is part of runner identity.

Set GITHUB_TOKEN in the server's environment or provide token_file in its config.
Use a credential permitted to read runner inventory and Actions data in the selected
scopes. Fine-grained permissions depend on whether the scope is an organization or
repository; test both endpoints. Do not grant workflow execution or management
permissions for monitoring alone. Enabling provisioning additionally requires
organization runner registration permission and group reads. Private repository
Actions read access is needed for job details. The UI and collectors never receive
the server credential; an approved installer receives a short-lived registration token.

This version reads the token at startup; restart after rotation. A manually
supplied GitHub App installation token works until expiry but is not renewed
automatically. Automatic App credential management is a later addition.

For Docker: `docker compose up --build` binds only to localhost. Edit the mounted
container example's scope lists for your deployment, preferably using a private
copy of the example. Do not commit credentials or personal configuration.

## Host collection

```bash
cp config/collector.example.json config/local.collector.json
dist/orchard collect -config config/local.collector.json
```

The collector generates a stable random identity in id_file. It reports every
15 seconds, using cheap CPU sampling every two seconds with interval peaks. It
reports memory, swap, disk, load, uptime and available macOS power/lid information.
No process arguments, environment, credentials or user documents are collected.
No inbound listener or root access is required. Losing the console triggers
bounded backoff; it does not affect runner jobs.

Configure runner_dirs with paths to your own runner installations. Only .runner
registration metadata and .drained are read. Each valid GitHub.com scope/runner ID
is explicitly associated with the reporting host. GitHub Enterprise Server URL
support is not implemented in this version. Ambiguous associations remain unknown.
Set power_status to your installed supervisor's status file or leave it empty.

Install as a login service without changing the build runner:

```bash
python3 macos/agent_service.py install --binary dist/orchard --config config/local.collector.json
python3 macos/agent_service.py status
python3 macos/agent_service.py uninstall
```

The collector runs with lower priority. Its private config is stored with mode
0600 under ~/.local/share/runner-orchard/collector. It requires login, independently
of whether the console itself is running continuously in a cluster. Linux hosts
can run the same `collect` command, including on an ARM64 Pi; use an appropriate
user service manager. No Linux kernel battery/lid inference is attempted.

## Semantics and limits

- Host data becomes stale 45 seconds after the last successful receipt. Client
  clock skew cannot extend freshness. Last-known values stay visible as stale.
- GitHub source errors retain prior snapshots and display an error. Sources are
  stale after 90 seconds without success. A failed API is not an empty fleet.
- Offline runner, stale telemetry and a local drain marker are different facts.
  The console never claims that missing telemetry proves sleep.
- Whole-host CPU is 0–100%; sizes/counters are bytes. Memory definitions follow
  each operating system. Swap In/Out are cumulative counters where available,
  not rates. Compressed-memory counters are not yet exposed.
- In-memory history retains up to 480 reports per host, at most two hours.
  Hosts are capped at 128. Server restart loses this history; live snapshots
  repopulate through polling and collector reports. No disk is written by serve.
- GitHub scans are bounded at 2,000 runners per scope, 50 runs in progress per
  repository, and 1,000 jobs per run; of queued runs only the newest 50 are read. Only running jobs are kept. Exceeding a bound produces a visible
  source error. Inventory and jobs share the configured polling interval.
- ARC runners only appear while GitHub reports them. This version does not infer
  pool health or scaled-to-zero state and does not map pods to Kubernetes nodes.
- The browser refreshes every ten seconds. Its no-data messages are intentional,
  not demo data. Host names and job content are rendered as text.

## MCP and HTTP

Connect a Streamable HTTP MCP client to `http://127.0.0.1:8787/mcp`, or the private
deployment URL. No authentication header is needed. For Codex, for example:

```toml
[mcp_servers.runner_orchard]
url = "http://127.0.0.1:8787/mcp"
```

Tools: list_runners, get_runner (`scope#id`), list_hosts, get_host, list_active_jobs,
get_host_history (1–120 minutes), get_fleet_health and get_runner_drift. All tools use the same state
as the web UI. None execute commands, modify hosts, control power or cancel jobs.

HTTP endpoints: GET /api/state, GET /api/drift, GET /api/history/{host-id}?minutes=120,
POST /api/telemetry, GET /metrics and GET /healthz. GET /api/enrollment discovers
provisioning; when enabled, POST /api/enrollment creates a request, and
POST /api/enrollment/{id}/approve or /claim completes its setup handoff.
MCP speaks the official SDK's
protocol, not a custom approximation. /healthz checks the server process, not
GitHub availability; adapter errors are visible in /api/state and MCP.

Runner activity is a fleet view, not a CI queue view: a busy runner shows the
job it is running (repository, name, branch, start time) when a watched
repository of its organization reports an in-progress job for it from a
non-stale source; the newest started job wins. Without one, the runner shows
why: "busy, repository not watched" or "busy, job not known yet" (a stale or
errored source, or busy for less than 90 seconds). A runner whose slot the
gate switched off shows "off-by-gate" even while GitHub still reports it
online; this needs the `orchard-managed` label and the slot's directory in both
`runner_dirs` and `slot_runners`. The console config `runner_sets` adds display-only platform and host
hints for label-less runners matching a scope and name prefix; it is never
used for drift. Update order: the console first, on every host. An older console
rejects whole reports from a newer collector with slot data. Then the collector
and `slotctl.py`, then `slot_runners`, because an older collector does not start
with that key.

The server requires an allowed_hosts list and validates browser Origin. Requests
are size/concurrency/rate bounded. Put all routes behind private ingress/network
restrictions. Ingestion has no authentication: an allowed network peer can spoof
telemetry. Reported data is informational and cannot authorize a host operation.
If adding a public reverse proxy later, keep ingestion and metrics private.

## Raspberry Pi / ARM64 Kubernetes

The image workflow publishes `ghcr.io/akayami/runner-orchard` for linux/arm64 and
linux/amd64. Go cross-compiles the static executable; no emulation or separate
database is needed on the Pi. Prefer an immutable commit tag over latest.

The generic chart is charts/runner-orchard. Select a Linux ARM64 node through
nodeSelector, use one replica, and supply configuration and an existing GitHub
Secret reference. The chart has a ClusterIP service and no ingress by default.
Operators provide private routing and their preferred secret management.

With an existing Prometheus Operator, enable serviceMonitor.enabled to retain
exported metrics outside the console. No extra Prometheus instance is installed.
The console currently charts its in-memory buffer; use Grafana/Prometheus for
durable history until the optional history-query adapter is implemented.

When a host collector is configured with `slots_state_dir`, its reports carry
an optional `slots` object (gate and watchdog state files written by
`linux/slotctl.py`), and `GET /metrics` additionally exports
`orchard_slot_state`, `orchard_slot_wanted_online`, `orchard_slot_state_seconds`,
`orchard_lock_oldest_wait_seconds`, `orchard_lock_orphans`, `orchard_lock_unsure`,
`orchard_slots_source_age_seconds` and `orchard_slots_source_up`. A missing,
malformed or outdated state file (gate 60 s, watchdog 5 min) is reported as an
unavailable source (`orchard_slots_source_up` 0) without values, never as
healthy. `orchard_slot_wanted_online` is absent while the gate leaves a slot
alone. Update in this order: console, collector binary, then `slots_state_dir`
in the collector config. An older console rejects reports with `slots`, and an
older collector does not start with the new key; remove it before a rollback.

Config changes roll the pod through a checksum. Tokens referenced through an
environment Secret need a restart on rotation; change rolloutNonce in Helm/GitOps
configuration to trigger it. Run non-root with read-only root
filesystem; there are no Kubernetes API credentials or host mounts in the pod.

### Power-aware runners

Orchard-managed Apple and Windows pool workflows require `apple-build` or
`windows-build` on every job. The host supervisor withdraws that routing label
on battery (also for unknown power) and keeps the listener alive while work is
assigned. After the runner is idle it takes the listener offline. Connecting
power restores the pool automatically unless the operator drained or paused it.
Runner availability distinguishes ready, busy, battery and finishing on battery.
The raw GitHub online/busy fields remain available in the state API.

For a Mac, provision a unique 32-byte lifecycle credential in the operator vault.
Add a `mac_workers` binding with the registration name, organization, immutable
runner ID and SHA-256 of the decoded credential bytes, matching the Windows
binding format. Pipe the 64-hex lifecycle token on stdin to:
`python3 macos/agent_service.py install --binary bin/orchard --lifecycle-endpoint "$ORCHARD_HTTPS/api/mac-workers/NAME" --runner-id ID --ca "$ORCHARD_CA"`.
Add `--config COLLECTOR.json` to keep collector settings, and `--prerelease` or
`--no-update` as needed.
The power agent runs independently of the build listener and preserves the
runner's signing session and other labels. Install the binding and supervisor
when commissioning another Mac. The Windows installer supplies its SCM
supervisor. The console never grants routing permissions from telemetry alone.

## Dispatch view

With `"dispatch_url"` in the console configuration, the page has a "Dispatch"
view. Tiers are cards in their order, with their machines inside, and the workers
(slots) inside those. A tier says when it is used, and the github tier how much of
the day and month limit of free minutes is used, by which repository, and whether
GitHub billed any minutes. A machine shows its state and why, when it was
last seen and its free workers; a busy worker shows its job, repository, running
time and link. Below are the queued jobs with what each waits for, and recent jobs
with host, wait, duration, result and a GitHub link.

What a label means comes from `label_notes` in the dispatcher's configuration
(label to text, at most 100 labels and 200 bytes each). The page lists the labels of the plan under
"What the labels mean" and shows the texts on each worker; a label without a text
is only named. Without `dispatch_url` the view is hidden.

```json
"dispatch_url": "http://runner-orchard-dispatch.runner-orchard.svc.cluster.local:8080"
```

`GET /api/dispatch` asks the dispatcher's status route on the server side: 4 s
timeout, at most 1 MiB, no redirects, cached for 5 s. It returns
`{"configured":false}`, `{"configured":true,"data":...}` or
`{"configured":true,"error":"..."}`, and passes on only the fields the page uses.
The same host and origin checks apply as for the other routes. No credential is
needed; the URL's host must be in the dispatcher's `allowed_hosts`. The page
warns when the dispatcher cannot be reached (it keeps the last data, with its
time), when a repository's queue cannot be read, or when the queue was last read
more than 3 minutes ago.

The agent reports only ready or not ready, so a host with a closed gate reads
"not accepting new jobs (desktop in use or drained)".
