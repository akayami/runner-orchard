#!/bin/bash
# Single-use runner: prepare the slot like slot-entrypoint.sh, take one JIT
# configuration from stdin (never from a file or the container settings), run
# one job, end. The host agent starts a fresh container for every job.
set -euo pipefail
cd /home/runner
# Nothing before the read may consume stdin.
/opt/orchard/slot-prepare.sh </dev/null || true
# ORCHARD_NO_DOCKER=1: a slot without a Docker sidecar (an emulator). Waiting for
# one would take longer than the dispatcher waits for the runner.
if [ "${ORCHARD_NO_DOCKER:-}" != 1 ]; then
  for _ in $(seq 1 120); do docker info </dev/null >/dev/null 2>&1 && break; sleep 1; done
  /opt/orchard/job-completed.sh </dev/null
  # A job starts without anything of an earlier one, or not at all. A container
  # that is still there could write into the folder again.
  if [ -n "$(docker ps -aq </dev/null 2>/dev/null)" ]; then
    echo 'containers of an earlier job are still there' >&2
    exit 1
  fi
fi
/opt/orchard/jit-clean.sh </dev/null
if ! IFS= read -r -t 60 config || [ -z "$config" ]; then
  echo 'no JIT configuration on stdin' >&2
  exit 1
fi
export ACTIONS_RUNNER_INPUT_JITCONFIG="$config"
unset config

# Watchdog: a dind restart leaves this container without a network for good.
# Without a job there is nothing to wait for, so end (no restart: the agent
# makes a new container). A running job is left to finish or fail by itself.
# $$ stays the runner's main process through the exec below.
(
  misses=0
  while :; do
    sleep 10
    if awk '$2 == "00000000" {found=1} END {exit !found}' /proc/net/route 2>/dev/null; then
      misses=0
      continue
    fi
    misses=$((misses + 1))
    [ "$misses" -lt 2 ] && continue
    grep -qx Runner.Worker /proc/[0-9]*/comm 2>/dev/null && continue
    kill -TERM $$ 2>/dev/null
    exit 0
  done
) </dev/null &

exec ./run.sh </dev/null
