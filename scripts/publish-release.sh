#!/bin/bash
# Verify, sign and publish a draft release built by the Release workflow.
#   scripts/publish-release.sh VERSION [KEY_FILE]
# By default the signing key is read from GCP Secret Manager
# (ORCHARD_SIGNING_PROJECT / ORCHARD_SIGNING_SECRET) and piped straight into
# the signer, so it never touches disk. Pass KEY_FILE to sign with a local key.
set -euo pipefail
version=${1:?usage: publish-release.sh VERSION [KEY_FILE]}
key_file=${2:-}
project=${ORCHARD_SIGNING_PROJECT:-akayami-me}
secret=${ORCHARD_SIGNING_SECRET:-runner-orchard-release-signing-key}
root=$(git rev-parse --show-toplevel)
cd "$root"
pubkey=$(tr -d '[:space:]' < internal/release/signing.pub)
[[ -n $pubkey ]] || { echo "internal/release/signing.pub is empty; see docs/releases.md" >&2; exit 1; }
[[ $(gh release view "$version" --json isDraft -q .isDraft) == true ]] || { echo "$version is not a draft release" >&2; exit 1; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
gh release download "$version" --dir "$work/assets"
go build -o "$work/orchard" ./cmd/orchard
# sign re-hashes every asset against SHA256SUMS before signing it.
if [[ -n $key_file ]]; then
  "$work/orchard" release sign -key "$key_file" -dir "$work/assets"
else
  gcloud secrets versions access latest --project "$project" --secret "$secret" |
    "$work/orchard" release sign -key - -dir "$work/assets"
fi
"$work/orchard" release verify -pubkey "$pubkey" -dir "$work/assets"
gh release upload "$version" "$work/assets/SHA256SUMS.sig"
if [[ $version == *-* ]]; then
  gh release edit "$version" --draft=false --prerelease
else
  gh release edit "$version" --draft=false --latest
fi
echo "Published $version"
