#!/bin/bash
# Optional host-wide lock shared by every slot on the host (ORCHARD_HOST_LOCK =
# a file on a volume mounted into all slots). Build slots take it shared, an
# exclusive slot (e.g. an emulator e2e runner) takes it exclusively: e2e jobs
# wait for running builds, builds wait while an e2e job runs. A background
# holder keeps the lock for the whole job; job-completed.sh releases it.
[[ -n ${ORCHARD_HOST_LOCK:-} ]] || exit 0
mode=${ORCHARD_HOST_LOCK_MODE:-shared}
flag=-s; [[ $mode == exclusive ]] && flag=-x
wait=${ORCHARD_HOST_LOCK_WAIT:-5400}
state=/tmp/orchard-host-lock.state pidfile=/tmp/orchard-host-lock.pid
rm -f "$state"
# RUNNER_TRACKING_ID is cleared so the runner does not reap the holder when
# this hook step ends; job-completed.sh (or the container exit) ends it.
RUNNER_TRACKING_ID="" setsid bash -c '
  exec 9>>"$1"
  if flock '"$flag"' -w "$2" 9; then echo ok > "$3"; exec sleep infinity
  else echo timeout > "$3"; fi' _ "$ORCHARD_HOST_LOCK" "$wait" "$state" </dev/null >/dev/null 2>&1 &
echo $! > "$pidfile"
echo "waiting for the $mode host lock ($ORCHARD_HOST_LOCK, up to ${wait}s)"
until [[ -s $state ]]; do sleep 2; done
if [[ $(cat "$state") != ok ]]; then
  echo "host busy: no $mode host lock after ${wait}s" >&2
  exit 1
fi
echo "host lock acquired ($mode)"
