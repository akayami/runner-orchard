#!/bin/bash
# Test ci/job-started.sh and its release. Needs only bash, flock and setsid; run
# it in a throwaway container or CI job, as it uses the hook's files in /tmp:
#   bash linux/test_host_lock.sh
# Conditions are passed as strings and evaluated by check and within.
# shellcheck disable=SC2016,SC2329
set -u
hook=$(cd "$(dirname "$0")" && pwd)/ci/job-started.sh
dir=$(mktemp -d); export ORCHARD_HOST_LOCK=$dir/host.lock
failed=0; workers=()
trap 'kill -9 "${workers[@]}" 2>/dev/null; rm -rf "$dir"' EXIT
check() { if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; failed=1; fi; }
free() { flock "$1" -n "$ORCHARD_HOST_LOCK" true; }
within() { local i; for ((i = 0; i < $1; i++)); do eval "$2" && return 0; sleep 1; done; return 1; }
# A stand-in for Runner.Worker: runs the hook like the runner does, then lives on.
# The holder's pid is saved before the result: the next hook overwrites the file.
worker() { # name mode [wait]
  ORCHARD_HOST_LOCK_MODE=$2 ORCHARD_HOST_LOCK_WAIT=${3:-60} \
    bash -c 'bash -e "$1" >"$2.log" 2>&1; rc=$?; cp /tmp/orchard-host-lock.pid "$2.pid"; echo $rc >"$2.rc"; exec sleep 600' _ "$hook" "$dir/$1" &
  last=$!; workers+=("$last"); disown "$last"
}
gone() { ! kill -0 "$(cat "$dir/$1.pid")" 2>/dev/null; }
rc() { cat "$dir/$1.rc" 2>/dev/null; }

worker a shared; a=$last; within 10 '[[ $(rc a) == 0 ]]'
worker b shared
check "two shared holders at once" "within 10 '[[ \$(rc b) == 0 ]]'"
worker x exclusive; x=$last; sleep 4
check "exclusive waits for shared" '[[ -z $(rc x) ]]'
holder=$(cat /tmp/orchard-host-lock.pid); kill -9 "$x"
check "worker killed while its hook waits: hook and holder end" \
  "within 15 '! pgrep -f \"^bash -e $hook\" >/dev/null && ! kill -0 $holder 2>/dev/null'"
kill -9 "$a"
check "worker killed while holding: its holder ends" "within 15 'gone a'"
check "the other shared holder keeps the lock" '! free -x'
kill "$(cat "$dir/b.pid")"; sleep 1
check "release by job-completed is immediate, and no leftover takes the lock" 'free -x'
sleep 12
check "lock is still free later" 'free -x'
worker e exclusive; e=$last
check "exclusive holder" "within 10 '[[ \$(rc e) == 0 ]]' && ! free -s"
sleep 15
check "lock is kept while the job runs" '! free -s'
worker t shared 3
check "timeout fails the job" "within 20 '[[ \$(rc t) == 1 ]]' && grep -q '^::error title=Runner host busy::' $dir/t.log"
kill -9 "$e"
check "worker killed while holding exclusively: lock is released" "within 15 'free -s'"
exit $failed
