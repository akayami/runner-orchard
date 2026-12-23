#!/bin/bash
# Optional host-wide lock shared by every slot on the host (ORCHARD_HOST_LOCK =
# a file on a volume mounted into all slots). Build slots take it shared, an
# exclusive slot (e.g. an emulator e2e runner) takes it exclusively: e2e jobs
# wait for running builds, builds wait while an e2e job runs. A background
# holder keeps the lock for the whole job; job-completed.sh releases it.
#
# A job cancelled during this hook gets no job-completed hook, and the runner
# leaves the hook's processes running. The holder therefore belongs to the
# job's worker process (the hook's parent) and ends within seconds of it,
# whether it is still waiting or already has the lock.
[[ -n ${ORCHARD_HOST_LOCK:-} ]] || exit 0
mode=${ORCHARD_HOST_LOCK_MODE:-shared}
flag=-s; [[ $mode == exclusive ]] && flag=-x
wait=${ORCHARD_HOST_LOCK_WAIT:-600}
pidfile=/tmp/orchard-host-lock.pid
# One state file per hook, so a leftover holder cannot answer for a later job.
state=$(mktemp /tmp/orchard-host-lock.state.XXXXXX)
trap 'rm -f "$state"' EXIT
# RUNNER_TRACKING_ID is cleared so the runner does not reap the holder when
# this hook step ends.
# shellcheck disable=SC2016
RUNNER_TRACKING_ID="" setsid bash -c '
  lock=$1 flag=$2 wait=$3 state=$4 job=$5
  # Start time of the worker (guards against pid reuse); empty when it is gone.
  born() {
    local s
    { s=$(<"/proc/$job/stat"); } 2>/dev/null || return 0
    set -- ${s##*) }
    [[ $1 == Z ]] || echo "${20}"
  }
  started=$(born)
  same() { [[ -n $started && $(born) == "$started" ]]; }
  # Two misses, so one failed read cannot drop the lock during a job.
  alive() { same || { sleep 1 9>&-; same; }; }
  exec 9>>"$lock"
  end=$((SECONDS + wait))
  until flock "$flag" -w 5 9; do
    alive || exit 0
    if ((SECONDS >= end)); then echo timeout >"$state"; exit 0; fi
  done
  alive || exit 0
  echo ok >"$state"
  # The sleep must not inherit the lock, or it would outlive a killed holder.
  while alive; do sleep 5 9>&-; done
' _ "$ORCHARD_HOST_LOCK" "$flag" "$wait" "$state" "$PPID" </dev/null >/dev/null 2>&1 &
holder=$!
echo "$holder" > "$pidfile"
echo "waiting for the $mode host lock ($ORCHARD_HOST_LOCK, up to ${wait}s)"
until [[ -s $state ]]; do
  if ! kill -0 "$holder" 2>/dev/null && [[ ! -s $state ]]; then
    echo "host lock holder ended before it got the lock" >&2
    exit 1
  fi
  sleep 2
done
if [[ $(cat "$state") != ok ]]; then
  echo "::error title=Runner host busy::No $mode host lock after ${wait}s: another job is using this host. No step of this job ran. This is not a fault in the code; rerun the job."
  exit 1
fi
echo "host lock acquired ($mode)"
