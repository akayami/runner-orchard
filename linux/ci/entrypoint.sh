#!/bin/bash
# Restore this slot's registration, wait for its dind, then start the listener.
set -euo pipefail
cd /home/runner
for f in .runner .credentials .credentials_rsaparams; do
  if [ ! -f "/state/$f" ]; then
    echo "not registered: /state/$f missing (run register.sh for this slot)" >&2
    sleep 300
    exit 1
  fi
  cp "/state/$f" "./$f"
done
for _ in $(seq 1 120); do docker info >/dev/null 2>&1 && break; sleep 1; done
/opt/orchard/job-completed.sh
# ORCHARD_RUN_ARGS adds optional arguments (e.g. --once for the exclusive
# slot); unchanged when unset.
# shellcheck disable=SC2086
exec ./run.sh ${ORCHARD_RUN_ARGS:-}
