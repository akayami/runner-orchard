# Windows x64 worker

The runner uses an automatic Windows supervisor service and a demand-start
GitHub Actions service. Both use separate Windows virtual service accounts.
The supervisor stores its credential and pause state under an ACL-protected
`ProgramData\RunnerOrchard` directory so startup is independent of desktop
sign-in. The native tray app is optional and starts in each signed-in user's
session. A release installation also creates a SYSTEM update task, enabled by
default, which runs before login at startup and every hour.

## Console and enrollment

Deploy Orchard with a trusted HTTPS certificate and a Windows provisioning
profile. Set `os` to `win` and use a `windows-builds` group restricted to the
selected private repositories. Workflows for this group must require
`windows-build`. Keep the existing Windows VM on its own route.

Read the DevOps secret inventory and verify vault metadata before allocating
credentials. Prepare a machine-specific GCP Secret Manager entry for the
runner identity backup and a distinct entry for a 32-byte random lifecycle
credential. Deliver the latter as 64 hex characters in a restricted file.
The console config gets only the SHA-256 digest of the decoded bytes.

Download `runner-orchard-<version>-windows-amd64.zip` from the GitHub release
and check it as described in "To check a published release by hand" in
`docs/releases.md`. Extract it and use its `orchard.exe` and
`windows\install.ps1`. To build `orchard.exe` from a source checkout instead,
run `go build -trimpath -o orchard.exe ./cmd/orchard` (development only).
Use elevated Windows PowerShell for enrollment and activation. Run the configure action first
if you want to preview the location and service names.

```powershell
.\windows\install.ps1 -Action Enroll -ConsoleUrl https://orchard.akayami.home -VaultProject YOUR_PROJECT -RunnerBackupSecret runner-orchard-windows-LAPTOP-backup -InstallTools
```

Approve the request code with the Windows profile. Enrollment verifies the
runner ZIP checksum, registers offline, backs up the machine-bound runner
identity, and prints the numeric runner ID. `-InstallTools` is optional and
installs missing machine-wide Git/LFS, PowerShell, Python, and MSVC/SDK
prerequisites. The reviewed Iron Horse workflow installs the pinned Rust
toolchain for the service account. Complete any reported Windows restart
before worker qualification.

Add the returned `worker_id`, `organization` and `runner_id` as a
`windows_workers` entry in the deployed server config, with the digest in
`token_sha256`. After GitOps synchronizes that binding, activate.

```powershell
.\windows\install.ps1 -Action Activate -ConsoleUrl https://orchard.akayami.home -OrchardExe .\orchard.exe -WorkerTokenFile C:\private\orchard-worker-token -InstallTray
```

Add `-ManageACPower` only if you want Orchard to manage the three AC settings
for closed-lid operation. The installer reports supported sleep states and
captures the current power scheme. During an eligible AC period, the service
sets lid close to Do Nothing and sleep and hibernate timeouts to Never. A
manual pause, loss of AC, or uninstall restores settings still owned by
Orchard. A different plan or independently modified setting stops further
management. Check the console for power warnings and verify the behavior on
the physical laptop, including Modern Standby where applicable.

Keep the original private token delivery file outside Git. The installer
copies it into the supervisor's ACL boundary. If the certificate is signed
by a private CA, install the approved trust chain for the machine so the
supervisor service can validate HTTPS before login.

## Unattended updates

The `RunnerOrchardUpdate` scheduled task runs the release updater as SYSTEM
without an interactive login or administrator prompt. It checks for a newer
published release, verifies the Ed25519 signature and the Windows ZIP checksum,
and expands the complete bundle to `ProgramData\RunnerOrchard\versions\<tag>`.
It defers installation while the runner is busy. The supervisor drains the
GitHub listener before the CLI/supervisor executable is atomically replaced.
The task waits for telemetry from the new version before switching its own
executable and the optional native tray to the same release. Running versioned
trays restart in their existing user sessions; signed-in users of the older
tray are migrated by the SYSTEM task, and future sign-ins launch the current
version. The installer, tray build tooling and documentation are included in
the versioned bundle.

The previous executable is retained for rollback. An update that fails health
verification restores the previous supervisor, task and tray registration.
If interruption leaves an installation transaction incomplete, the next task
run recovers it before checking for another release. A failing release is
quarantined only if the preceding release reports successfully after rollback;
otherwise the task retries at a later interval.

For an existing Windows worker installed before automatic updates were
available, download and verify a release that contains the updater and native
tray (see [release verification](../docs/releases.md)). Extract the bundle,
then run this one-time operation in elevated PowerShell from its root:

```powershell
.\windows\install.ps1 -Action EnableUpdates -OrchardExe .\bin\orchard.exe
```

The operation starts the task immediately. It does not require enrollment,
runner credentials, or a configuration change. Release-candidate installations
follow the prerelease channel; pass `-Prerelease` to opt in from a stable
installation. `-NoUpdate` opts out during activation, and
`-Action DisableUpdates` removes the task when no update is in progress.
Development builds do not register an updater.

To check the scheduled update and force another check from an elevated shell:

```powershell
Get-ScheduledTask -TaskName RunnerOrchardUpdate
Get-ScheduledTaskInfo -TaskName RunnerOrchardUpdate
Start-ScheduledTask -TaskName RunnerOrchardUpdate
Get-Content "$env:ProgramData\RunnerOrchard\update.log" -Tail 30
```

The GitHub Actions runner retains its native automatic software-update policy
and updates itself when connected to GitHub, including while idle. Orchard
refuses to enable unattended updates if the runner was registered with
`--disableupdate`. GitHub controls the availability of runner updates;
Orchard's task does not execute or overwrite the runner's service-account-owned
files as SYSTEM. Build prerequisites such as Git, PowerShell, Python and the
Visual Studio toolchain are managed by their installation and build workflows.

Telemetry failures and recovery are recorded in the service's protected
`private\supervisor.log` file. On Windows each accepted report refreshes
`private\last-report`, and a long pause in sampling (such as Modern Standby
or hibernation) resets the telemetry retry delay on resume.

## Controls and qualification

Use `orchard.exe status`, `orchard.exe pause`, `orchard.exe pause -hours 1.5`,
or `orchard.exe resume`. Local signed-in accounts can use these commands
and the tray app. A new pause replaces the old deadline. Expiry and early
resume recheck eligibility. The service owns persistent state, and an
ordinary battery power transition does not clear a manual pause.

Run Iron Horse's reviewed Orchard Windows qualification workflow on AC after
a cold boot, before anyone signs in. It requires Session 0, runs native source
tests and compilation, and validates offscreen startup of the exact Windows
ZIP. Confirm the laptop's lid state physically and exercise both idle and busy
unplug, timed pause, early resume, remote outage, and recovery. Record any
assigned-job interruption from ordinary battery sleep. Add the release-routing
capability only after this qualification passes.

Use `-Action Uninstall` from elevated Windows PowerShell with the same console
URL. The installer waits for the service to drain, unregisters the offline
runner, and removes the update task, two service registrations and tray startup entry.
The ACL-protected files remain available for explicit cleanup and audit.
