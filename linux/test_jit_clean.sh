#!/bin/bash
# Test ci/jit-clean.sh. Needs only bash and git; works in a temporary folder:
#   bash linux/test_jit_clean.sh
# Conditions are passed as strings and evaluated by check.
# shellcheck disable=SC2016,SC2034
set -u
clean=$(cd "$(dirname "$0")" && pwd)/ci/jit-clean.sh
dir=$(mktemp -d); trap 'chmod -R u+rwx "$dir"; rm -rf "$dir"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
failed=0
check() { if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; failed=1; fi; }
# sudo that never works: the test must not need rights, nor use them.
mkdir "$dir/bin"; printf '#!/bin/sh\nexit 1\n' >"$dir/bin/sudo"; chmod +x "$dir/bin/sudo"
export PATH="$dir/bin:$PATH"

# The fault this is for: a checkout of one file, then a full one in the same
# folder, with the Git commands of actions/checkout.
git init -q "$dir/origin"
mkdir -p "$dir/origin/.github/workflows" "$dir/origin/scripts"
touch "$dir/origin/.github/workflows/ci.yml" "$dir/origin/scripts/one.py"
git -C "$dir/origin" add .
git -C "$dir/origin" -c user.name=t -c user.email=t@example.test commit -qm first
work=$dir/work; repo=$work/example/example
full() {
  mkdir -p "$repo"; [ -d "$repo/.git" ] || { git init -q "$repo"; git -C "$repo" remote add origin "$dir/origin"; }
  git -C "$repo" fetch -q --depth=1 origin HEAD
  git -C "$repo" sparse-checkout disable 2>/dev/null
  git -C "$repo" config --local --unset-all extensions.worktreeConfig
  git -C "$repo" checkout -q --force FETCH_HEAD
}
sparse() {
  full
  git -C "$repo" config core.sparseCheckout true
  echo scripts/one.py >"$repo/.git/info/sparse-checkout"
  git -C "$repo" checkout -q --force FETCH_HEAD
  git -C "$repo" read-tree -mu HEAD
}
sparse; full; full
check "without cleaning, a full checkout after a sparse one lacks files" '[ ! -e "$repo/.github/workflows/ci.yml" ]'
"$clean" "$work"; rc=$?
check "the folder itself stays and is empty" '[ $rc = 0 ] && [ -d "$work" ] && [ -z "$(ls -A "$work")" ]'
full
check "after cleaning, the full checkout is complete" '[ -e "$repo/.github/workflows/ci.yml" ] && [ -e "$repo/scripts/one.py" ]'

mkdir -p "$work/_tool" "$work/.store" "$work/-rf" "$work/a b" "$dir/outside"
touch "$dir/outside/keep" "$work/.hidden"; ln -s "$dir/outside" "$work/link"
"$clean" "$work"; rc=$?
check "tools, hidden files and odd names go" '[ $rc = 0 ] && [ -z "$(ls -A "$work")" ]'
check "links are not followed" '[ -e "$dir/outside/keep" ]'
"$clean" "$work"; rc=$?
check "an empty folder is fine" '[ $rc = 0 ]'
"$clean" "$dir/none"; rc=$?
check "a missing folder is fine" '[ $rc = 0 ]'
mkdir -p "$work/locked/in"; touch "$work/locked/in/file"; chmod 500 "$work/locked/in"
"$clean" "$work" 2>"$dir/err"; rc=$?
check "what cannot be removed is an error that names it" '[ $rc = 1 ] && grep -q "left: .*locked" "$dir/err"'
chmod -R u+rwx "$work"

# The start script calls it, and takes no job when something is left. Its two
# fixed folders point to the test's; run.sh stands in for the runner.
kit=$dir/kit; home=$dir/home; mkdir "$kit" "$home"
cp "$(dirname "$clean")"/*.sh "$kit"
printf '#!/bin/sh\nexit 0\n' | tee "$kit/slot-prepare.sh" "$kit/job-completed.sh" >/dev/null
printf '#!/bin/sh\n[ "$1" = ps ] && cat "%s/containers" 2>/dev/null\nexit 0\n' "$dir" >"$dir/bin/docker"
printf '#!/bin/sh\necho "$ACTIONS_RUNNER_INPUT_JITCONFIG $(ls -A "%s" | wc -l)" >"%s/ran"\n' "$work" "$dir" >"$home/run.sh"
printf '#!/bin/sh\nexec "%s" "%s"\n' "$clean" "$work" >"$kit/jit-clean.sh"
chmod +x "$kit"/*.sh "$home/run.sh" "$dir/bin/docker"
sed -e "s#/opt/orchard#$kit#g" -e "s#cd /home/runner#cd $home#" "$(dirname "$clean")/jit-entrypoint.sh" >"$kit/jit-entrypoint.sh"
start() { rm -f "$dir/ran"; echo config-1 | timeout 20 bash "$kit/jit-entrypoint.sh" >/dev/null 2>"$dir/err"; rc=$?
  pkill -f "$kit/jit-entrypoint.sh"; } # its watchdog, which outlives the stand-in
mkdir -p "$work/old/old"; start
check "the runner starts in an empty folder with its configuration" '[ $rc = 0 ] && [ "$(cat "$dir/ran")" = "config-1 0" ]'
mkdir -p "$work/locked/in"; touch "$work/locked/in/file"; chmod 500 "$work/locked/in"; start
check "no runner when the folder cannot be emptied" '[ $rc != 0 ] && [ ! -e "$dir/ran" ]'
chmod -R u+rwx "$work"; echo abc123 >"$dir/containers"; start
check "no runner while a container of an earlier job is there" '[ $rc != 0 ] && [ ! -e "$dir/ran" ]'
# A slot without a Docker sidecar: no Docker answers, and nobody waits for it.
printf '#!/bin/sh\necho x >>"%s/asked"\nexit 1\n' "$dir" >"$dir/bin/docker"; mkdir -p "$work/old"
export ORCHARD_NO_DOCKER=1; SECONDS=0; start; took=$SECONDS
check "without Docker the runner starts at once, in an empty folder" '[ $rc = 0 ] && [ "$(cat "$dir/ran")" = "config-1 0" ] && [ "$took" -lt 10 ] && [ ! -e "$dir/asked" ]'
mkdir -p "$work/locked/in"; touch "$work/locked/in/file"; chmod 500 "$work/locked/in"; start
check "without Docker too, no runner when the folder cannot be emptied" '[ $rc != 0 ] && [ ! -e "$dir/ran" ]'
chmod -R u+rwx "$work"
exit "$failed"
