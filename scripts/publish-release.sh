#!/bin/bash
# Verify, sign and publish a draft release built by the Release workflow.
#   scripts/publish-release.sh VERSION [KEY_FILE]
# KEY_FILE defaults to ~/.config/runner-orchard/release-signing.key. The key
# never leaves this machine; only SHA256SUMS.sig is uploaded.
set -euo pipefail
version=${1:?usage: publish-release.sh VERSION [KEY_FILE]}
key=${2:-$HOME/.config/runner-orchard/release-signing.key}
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
"$work/orchard" release sign -key "$key" -dir "$work/assets"
"$work/orchard" release verify -pubkey "$pubkey" -dir "$work/assets"
gh release upload "$version" "$work/assets/SHA256SUMS.sig"
if [[ $version == *-* ]]; then
  gh release edit "$version" --draft=false --prerelease
else
  gh release edit "$version" --draft=false --latest
fi
echo "Published $version"
