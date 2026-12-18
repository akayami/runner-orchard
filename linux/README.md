# Linux x64 workers (collector only)

Linux hosts can join the console as monitored workers. Orchard does not install
or control the runners on them: bring your own GitHub Actions runners (for
example containerised runners with a Docker-in-Docker sidecar) and run only the
Orchard collector on the host, so the console can show host load and admission.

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

## Example collector service

Build `orchard` for `linux/amd64`, install it as `/usr/local/bin/orchard`, and
write `/etc/runner-orchard/collector.json` (synthetic values):

```json
{
  "endpoint": "https://orchard.example.internal/api/telemetry",
  "name": "linux-builder-1",
  "id_file": "/var/lib/runner-orchard/collector.id",
  "runner_dirs": ["/srv/runners/state/runner-1", "/srv/runners/state/runner-2"]
}
```

```ini
# /etc/systemd/system/runner-orchard-collector.service
[Unit]
Description=Runner Orchard host collector
Wants=network-online.target
After=network-online.target

[Service]
ExecStart=/usr/local/bin/orchard collect -config /etc/runner-orchard/collector.json
StateDirectory=runner-orchard
User=runner-orchard
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
```

The service user only needs read access to the runner directories' `.runner`
files. Measured cost is the same as the macOS collector: one small HTTP POST
every 15 s and no process scans. If the console is unreachable the collector
backs off exponentially (up to 4 minutes between attempts) and resumes the
15 s cadence once a report is accepted; nothing is queued on disk.
