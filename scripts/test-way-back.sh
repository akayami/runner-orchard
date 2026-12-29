#!/usr/bin/env bash
# Is a rollback safe? Runs the dispatch tests of an older version against the
# schema of this checkout. The schema is embedded and applied at every start, so
# after a rollback a database first has the new schema, then the old one runs.
#
# Usage: scripts/test-way-back.sh <old-ref>
# Needs Go and the local PostgreSQL binaries (the tests start their own server).
set -euo pipefail

if [ "$#" -ne 1 ]; then
  echo "usage: $0 <old-ref>" >&2
  exit 2
fi

schema=internal/dispatch/schema.sql
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
commit=$(git -C "$root" rev-parse --verify --quiet --end-of-options "$1^{commit}") || {
  echo "not a commit: $1" >&2
  exit 2
}

tmp=$(mktemp -d)
old=$tmp/old
# shellcheck disable=SC2329 # called by the trap
cleanup() {
  if [ -e "$old" ]; then
    git -C "$root" worktree remove --force "$old" || echo "could not remove the worktree $old" >&2
  fi
  rm -rf "$tmp"
}
trap cleanup EXIT

git -C "$root" worktree add --quiet --detach "$old" "$commit"

if cmp -s "$root/$schema" "$old/$schema"; then
  echo "way back to $1: the schema is the same, nothing to test"
  exit 0
fi

cp "$old/$schema" "$tmp/old.sql"
# The empty statement keeps the two apart if the new one lacks its last ";".
{ cat "$root/$schema"; printf '\n;\n'; cat "$tmp/old.sql"; } > "$old/$schema"

status=0
# CI=true: without PostgreSQL the tests must fail, not pass with nothing run.
(cd "$old" && CI=true go test -count=1 ./internal/dispatch) || status=$?

if [ "$status" -eq 0 ]; then
  echo "way back to $1: OK, its dispatch tests pass with the new schema"
else
  echo "way back to $1: FAILED (exit $status), a rollback to it is not shown to be safe" >&2
fi
exit "$status"
