# Releases

Each release publishes one bundle per platform plus a signed checksum file:

| Asset | Contents |
|---|---|
| `runner-orchard-VERSION-darwin-arm64.tar.gz`, `…-darwin-amd64.tar.gz` | `bin/orchard`, `bin/runner-orchard-power` (macOS 12+), `install.sh`, `macos/` |
| `runner-orchard-VERSION-linux-amd64.tar.gz`, `…-linux-arm64.tar.gz` | `bin/orchard`, `linux/` runner kit |
| `runner-orchard-VERSION-windows-amd64.zip` | `bin/orchard.exe`, `bin/orchard-tray.exe`, `windows/` tooling |
| `SHA256SUMS`, `SHA256SUMS.sig` | SHA-256 of every bundle, Ed25519 signature over that file |

Every bundle also carries `VERSION`, `config/` examples, docs and licences.
Bundle contents come from `git archive`, so ignored and local files can never be
included. Running `bash install.sh` from an extracted macOS bundle uses the
prebuilt collector and power helper, so it needs neither Go nor Swift.

## Versions

`orchard version` prints the build: a release tag such as `v0.2.0`, or
`dev+<commit>` (`-dirty` with uncommitted changes) for a local build.
Collectors send their version in the `User-Agent` header of telemetry, and the
console shows each host's collector version and its own. Hosts whose collector
predates version reporting show "version unknown".

Older consoles reject unknown telemetry fields, which is why the version is a
header and not part of the report: new collectors work with old consoles and
the other way round, so hosts and the console can be upgraded in any order.

## Signing key

The private key lives only in GCP Secret Manager: secret
`runner-orchard-release-signing-key` in project `akayami-me`. That project is
readable by the maintainer account alone; no cluster, CI or service account has
access, so a compromised workflow, token or workload cannot produce a release
hosts would trust. The project has a deletion lien and the secret destroys
versions only after 30 days.

`internal/release/signing.pub` holds the matching public key, the trust root
updaters embed. To check the stored key still matches it:

```bash
gcloud secrets versions access latest --project akayami-me --secret runner-orchard-release-signing-key |
  go run ./cmd/orchard release pubkey -key -
```

To rotate, generate the replacement straight into the secret so it never
touches disk, then commit the public key it prints on stderr:

```bash
go run ./cmd/orchard release keygen -out - |
  gcloud secrets versions add runner-orchard-release-signing-key --project akayami-me --data-file=-
```

Hosts trust only keys in `signing.pub`, so ship a release that trusts the new
key, signed with the old one, before signing with the new key.

## Cutting a release

1. Merge to `main` and note the full commit SHA you reviewed.
2. Run the **Release** workflow with that SHA and a version (`v0.2.0`, or
   `v0.2.0-rc.1` for a pre-release). It tests the commit, packages every bundle
   on GitHub-hosted macOS and Windows runners and uploads them to an unsigned **draft**
   release. Release CI never uses self-hosted runners, because this repository
   is public.
   Only the final job holds a write token, and it runs no repository build code.
3. Locally, from a checkout, logged into gcloud: `scripts/publish-release.sh v0.2.0`.
   It downloads the draft, re-hashes every asset against `SHA256SUMS`, signs it
   with the key piped from Secret Manager,
   verifies the signature against `internal/release/signing.pub`, uploads
   `SHA256SUMS.sig` and publishes the release.

To check a published release by hand:

```bash
gh release download v0.2.0 --dir /tmp/orchard-v0.2.0
go run ./cmd/orchard release verify -pubkey "$(cat internal/release/signing.pub)" -dir /tmp/orchard-v0.2.0
```

Installed hosts update themselves; see below.

## Automatic updates

Hosts installed from a release update the orchard binary themselves; Windows
also updates its scheduled updater and native tray from the complete bundle.
Development builds (`dev+...`) never update.

- macOS: `macos/agent_service.py install` adds the
  `io.runner-orchard.updater` LaunchAgent, which runs `orchard update` at login
  and hourly. `--prerelease` also takes release candidates; `--no-update` opts
  out.
- Linux: enable `runner-orchard-update.timer` (see `linux/README.md`).
- Windows: the `RunnerOrchardUpdate` SYSTEM scheduled task checks at startup
  and hourly. It drains an idle runner, verifies the entire Windows ZIP,
  replaces the supervisor/CLI, and waits for a new accepted report before
  switching its own executable and the native tray. Interrupted updates are
  recovered on the next run. See [Windows unattended updates](../windows/README.md#unattended-updates).

`orchard update`:

- picks the newest published release newer than the running one; it never
  downgrades.
- checks `SHA256SUMS.sig` against the public keys built into the running
  binary, then checks the bundle against `SHA256SUMS`.
- on macOS and Linux, installs the binary under `versions/<tag>/` and switches
  the `orchard` symlink; on Windows, stages the full signed bundle under
  `versions/<tag>/` and replaces the supervisor/CLI executable after draining.
- restarts the agent and waits up to three minutes for the collector to
  record a report accepted by the console (the `last-report` file next to
  `collector.id`).
- without an accepted report, switches back, restarts the previous version and
  appends the tag to `bad-versions` so it is not retried. Delete that file to
  retry.
- keeps the current and previous versions. Windows also retains older bundles
  while an updater or tray executable is still running from them.

The macOS/Linux updater does not update the root power helper or Python tooling.

Manual checks on macOS:

```bash
~/.local/share/runner-orchard/agent/orchard version
tail ~/.local/share/runner-orchard/agent/updater.log
launchctl kickstart gui/$(id -u)/io.runner-orchard.updater   # check now
```

Linux:

```bash
journalctl -u runner-orchard-update.service
sudo systemctl start runner-orchard-update.service
```

GitHub's release list can lag a minute after publishing.
