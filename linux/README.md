# Linux x64 workers

Linux hosts join the console as monitored workers: containerised GitHub Actions
runners (this directory's kit, or your own) plus the Orchard collector on the
host, so the console can show host load and admission.

## Runner kit

`compose.yaml` runs two job slots. Each slot is a runner container with its own
Docker-in-Docker sidecar, the same shape as an Actions Runner Controller pod, so
jobs written for controller-managed runners behave the same here. Use the same
runner image as those pods (`RUNNER_IMAGE`) and give these runners the same
label set if both pools should serve the same jobs.

1. Install Docker and the compose plugin; enable the docker service.
2. Copy this directory to e.g. `/opt/orchard-runners`, owned by root, and copy
   `.env.example` to `.env`.
3. Register each slot once (token on stdin; nothing but the slot's own runner
   credential is stored, in `state/<slot>` with mode 0700 and uid 1001):

   ```bash
   gh api -X POST orgs/example-org/actions/runners/registration-token --jq .token |
     ssh builder 'cd /opt/orchard-runners && sudo ./register.sh runner-1 builder-1 linux-x64,orchard-managed'
   ```

4. `sudo docker compose up -d`. The containers restart with the host.

After every job `ci/job-completed.sh` removes the job's containers, volumes and
networks inside that slot's dind and drops workspaces untouched for a day. Image
and build caches are kept but pruned (7 days and 3 days). Registrations are
persistent rather than ephemeral, which is what keeps organisation credentials
off the host; jobs from all repositories allowed in the runner group share the
slot, as with any persistent self-hosted runner.

Each slot shares one workspace volume (`work-N`) between the runner and its
dind, and the runner shares the dind's network namespace, so published job
ports answer on the runner's `127.0.0.1`. The runner's own `externals`
directory is deliberately not a mount point (self-update renames it, which
fails on a mount); instead `ci/slot-prepare.sh` copies it to the shared
`externals-N` volume (mounted at `/externals-share` in the runner and at
`/home/runner/externals` in the dind) whenever the runner's version changes.
Because the workspace is shared and persistent, `slot-prepare.sh` also hands
root-owned files left by job containers back to the runner user before each
job. A watchdog in `ci/slot-entrypoint.sh` notices when a dind restart leaves
the runner with a dead network namespace and restarts the runner container so
it rejoins the new one; slots stay persistent across that, unlike a pod.

Updating an existing installation (`docker compose up -d` after a pull) recreates
both containers of a slot, so do it only while the slot is idle; the
registrations in `state/` are kept. The workspace volume, including the `_tool`
and `_actions` caches, survives. To reset it, remove the slot's containers and
its `work-N` volume, then run `up -d` again. When updating from a kit without
the shared workspace, also review `RUNNER_MEMORY` and `DIND_MEMORY` in `.env`:
the defaults moved memory from the dind to the runner, where job steps run.

With `ORCHARD_HOST_LOCK` set, build slots share a host-wide lock and an
exclusive slot (`ORCHARD_HOST_LOCK_MODE=exclusive`) runs alone. The wait happens
in the job-started hook, so it counts against the job's own time limit. The lock
belongs to the job's worker process: when a job is cancelled, even while it
waits, its lock process ends within seconds. `test_host_lock.sh` tests this.

### Slots that cannot run together

`slotctl.py` (Python 3.9 or later, run as root) keeps such slots from waiting:

- **Slot gate** (`runner-orchard-slot-gate.service`): while the exclusive slot
  runs a job, idle build slots go offline, so GitHub gives new jobs to other
  runners; and the other way round. Build slots come first: the exclusive slot
  is online only after all build slots have been idle for `idle_seconds`. Give
  the exclusive runner `ORCHARD_RUN_ARGS=--once` and `restart: "no"`, so it ends
  after each job and the gate decides when it returns. The runner images need
  `pkill`.
- **Lock watchdog** (`runner-orchard-lock-watchdog.timer`): every minute it looks
  for processes that hold or wait for the lock without a running job, and ends
  one it has seen for at least 45 seconds. What it cannot identify it only logs.

If two jobs start at the same moment, the lock still decides. The second job
waits up to `ORCHARD_HOST_LOCK_WAIT` (600 s) and then fails with a clear message.
A small risk remains: a runner accepts a job a second or two before the gate can
see it, and a slot taken offline in that moment cancels the job.

Install `slotctl.py` next to `compose.yaml`, adapt `slots.example.json` as
`/etc/runner-orchard/slots.json` and the paths in the units, and enable the
service and the timer. `slotctl.py status` shows the slots. To update containers,
run `slotctl.py drain`, wait until `slotctl.py idle` succeeds, stop the gate,
update, start the gate, and run `slotctl.py resume`.

Each slot's Docker-in-Docker uses its own address ranges (`DIND_BIP`,
`DIND_ADDRESS_POOL`, defaults 10.250.0.1/24 and 10.251.0.0/16). Keep them clear
of the host's Docker ranges: if the inner bridge reused 172.17.0.1 while the
host serves container DNS on its own docker0 (172.17.0.1), every lookup inside
the sidecar would go to itself and fail.

Each slot's resources are capped in `.env` (dind holds the job's containers).
On a laptop, also install `logind-always-on.conf` so lid closure or idleness
never suspends the host mid-job.

To update the runner image: `sudo docker compose pull && sudo docker compose up -d`
(do it while idle; a recreated slot drops a running job). To remove a slot,
stop it and delete the runner in GitHub, then delete `state/<slot>`.

## Single-use runners

Every job starts in an empty work folder: `ci/jit-clean.sh` empties the `work-N`
volume, including `_tool` and `_actions`, before the runner starts, and the
runner does not start when something is left. Only the slot's Docker images and
build cache are kept. `test_jit_clean.sh` tests this.

`orchard agent` starts one single-use (JIT) runner per queued job, on orders
from the dispatcher (see `docs/dispatch.md`). No registration is stored on the
host. `compose.jit.yaml` overrides `compose.yaml` (Docker Compose 2.24.4 or
later).

1. Set up the kit as above, but skip `register.sh`. When converting a host, wait
   until the slots are idle, remove the runner containers and delete their
   registrations in GitHub.
2. Pull the runner image first (`sudo docker compose -f compose.yaml -f
   compose.jit.yaml pull`): the agent gives a container creation 30 s, so it
   cannot wait for a download. Repeat this to update the image. Then start only
   the sidecars:
   `sudo docker compose -f compose.yaml -f compose.jit.yaml up -d dind-1 dind-2`.
   Never run `up` for the runner services; the agent creates them.
3. Write `/etc/runner-orchard/agent.json` from `agent.example.json`. Container
   names follow `COMPOSE_PROJECT_NAME`. Put the host's dispatch token in
   `token_file`, readable only by `orchard-agent`; the plan holds its SHA-256.
4. Install `runner-orchard-agent.service` and enable it. If a private CA issued the
   dispatcher's certificate, put the CA certificate on the host and set
   `SSL_CERT_FILE` in the unit; the system's trust store stays unchanged.

A slot can be another service of its own, for example an emulator with its own image,
`devices: ["/dev/kvm:/dev/kvm"]` and no Docker sidecar. Give it the `x-jit` settings of
`compose.jit.yaml` and `ORCHARD_NO_DOCKER: "1"`, so that the start does not wait for a
Docker daemon, name it in `agent.json`, and add it to the plan last. On a small host, mark
the slot `exclusive` in the plan (`docs/dispatch.md`).

`gate_file` is optional: JSON `{"time": <unix seconds>, "drain": false}` that
your own gate rewrites every 2 s. When it is older than 10 s, unreadable or
draining, the host takes no new jobs; running jobs finish. Do not put it in
`/tmp` (the service has a private one). Restarting the agent does not touch
containers. The JIT configuration reaches the runner only through the
container's stdin.

`status_file` is optional: an absolute path (the packaged unit provides
`/run/runner-orchard-agent/status.json`) where the agent rewrites one small
public JSON object about once a second: the time, whether the host accepts jobs
and each slot's state with the time it entered it. It holds no secret, job name
or repository. [gnome-indicator](gnome-indicator/README.md) shows it in the top
bar of a GNOME desktop and its login screen.

With an exclusive slot that stays static (see "Slots that cannot run together"),
set `"on_demand": true` in `slots.json` and point `gate_file` at the gate's
`gate.json`. The gate then leaves the build slots to the agent. The exclusive
runner is online only after all build containers have been stopped or missing
for `idle_seconds`, and goes offline when one runs. `gate.json` drains while the
exclusive slot runs a job, or after `slotctl.py drain`; the host lock remains the
fallback. A build runner that already waits for its job still takes it during a
drain, so before an update check that `slotctl.py status` shows the build slots
`stopped`.

## What the collector reports on Linux

- CPU, peak CPU, memory, swap and free space on `/`, from kernel counters
  (the same 15 s cadence and bounded reads as on other platforms).
- AC power from `/sys/class/power_supply`: a `Mains` or `USB` supply with
  `online=1` means external power. A host with no battery at all (desktop or
  server) is treated as on mains. A battery with no readable external supply
  is reported as unknown rather than guessed.
- Lid state from `/proc/acpi/button/lid/*/state` when the platform exposes it.
- The runners it hosts, from each configured runner directory's `.runner`
  file (registration id and scope only; credentials are never read or sent).

## Admission in the console

A Linux runner labelled `orchard-managed` shows:

- `ready` when GitHub reports it online and idle and the host is on AC power;
- `busy`, `offline`, `battery` or `finishing-on-battery` as on other platforms;
- `unknown` while no fresh host report (45 s) or AC state is available.

Linux workers have no Orchard pause/drain channel. To stop new jobs, stop or
deregister the runners themselves.

## Collector service

Install the `orchard` binary from a release bundle into a versioned directory,
so the updater can switch versions and roll back:

```bash
v=$(bin/orchard version)
sudo install -D -m 755 bin/orchard /usr/local/lib/runner-orchard/versions/$v/orchard
sudo ln -sfn /usr/local/lib/runner-orchard/versions/$v/orchard /usr/local/lib/runner-orchard/orchard
```

Then write `/etc/runner-orchard/collector.json` (synthetic values):

```json
{
  "endpoint": "https://orchard.example.internal/api/telemetry",
  "name": "linux-builder-1",
  "id_file": "/var/lib/runner-orchard/collector.id",
  "runner_dirs": ["/opt/orchard-runners/state/runner-1", "/opt/orchard-runners/state/runner-2"],
  "slots_state_dir": "/var/lib/runner-orchard-slots",
  "slot_runners": {"builder-1": "/opt/orchard-runners/state/runner-1"}
}
```

`slots_state_dir` is optional: when set, the collector reads the gate and
watchdog state files written by `slotctl.py` from that directory and adds them
to its report (see `docs/console.md` for the metrics and the update order).
Missing, malformed or outdated files are reported as unavailable, never as healthy.
`slot_runners` is optional too: it maps a gate slot name to that slot's runner
directory, and the collector adds the slot's runner reference (from the
directory's `.runner` file) to the report, so the console can show a runner as
"off-by-gate" when the gate switched its slot off. A missing file only means
no reference.

Install `runner-orchard-collector.service`, `runner-orchard-update.service` and
`runner-orchard-update.timer` (it runs as a locked `ci-runner`
account with uid 1001, which owns the slot state directories; the file shows
how to create it) and `systemctl enable --now runner-orchard-collector runner-orchard-update.timer`. The
collector only reads the `.runner` files, never the credentials. Measured cost is the same as the macOS collector: one small HTTP POST
every 15 s and no process scans. If the console is unreachable the collector
backs off exponentially (up to 4 minutes between attempts) and resumes the
15 s cadence once a report is accepted; nothing is queued on disk.
