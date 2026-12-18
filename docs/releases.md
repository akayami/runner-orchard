# Releases

Each release publishes one bundle per platform plus a signed checksum file:

| Asset | Contents |
|---|---|
| `runner-orchard-VERSION-darwin-arm64.tar.gz`, `…-darwin-amd64.tar.gz` | `bin/orchard`, `bin/runner-orchard-power` (macOS 12+), `install.sh`, `macos/` |
| `runner-orchard-VERSION-linux-amd64.tar.gz`, `…-linux-arm64.tar.gz` | `bin/orchard`, `linux/` runner kit |
| `runner-orchard-VERSION-windows-amd64.zip` | `bin/orchard.exe`, `windows/` scripts |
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

## Signing key (one-time)

The key stays on a maintainer machine and is never stored on GitHub, so a
compromised workflow or token cannot produce a release that hosts would trust.

```bash
mkdir -p ~/.config/runner-orchard && chmod 700 ~/.config/runner-orchard
go run ./cmd/orchard release keygen -out ~/.config/runner-orchard/release-signing.key
```

Commit the printed public key to `internal/release/signing.pub` (that file is
the trust root updaters will embed). Back up the private key somewhere offline;
losing it means shipping a new public key to every host by hand.

## Cutting a release

1. Merge to `main` and note the full commit SHA you reviewed.
2. Run the **Release** workflow with that SHA and a version (`v0.2.0`, or
   `v0.2.0-rc.1` for a pre-release). It tests the commit, packages every bundle
   on an `apple-build` Mac and uploads them to an unsigned **draft** release.
   Only the final job holds a write token, and it runs no repository build code.
3. Locally, from a checkout: `scripts/publish-release.sh v0.2.0`.
   It downloads the draft, re-hashes every asset against `SHA256SUMS`, signs it,
   verifies the signature against `internal/release/signing.pub`, uploads
   `SHA256SUMS.sig` and publishes the release.

To check a published release by hand:

```bash
gh release download v0.2.0 --dir /tmp/orchard-v0.2.0
go run ./cmd/orchard release verify -pubkey "$(cat internal/release/signing.pub)" -dir /tmp/orchard-v0.2.0
```

Hosts do not update themselves yet; see the development plan.
