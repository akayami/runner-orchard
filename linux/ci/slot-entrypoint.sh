#!/bin/bash
# Prepare the shared slot volumes, start the dind-restart watchdog, then run
# the normal entrypoint.
/opt/orchard/slot-prepare.sh

# Watchdog: when dind restarts, its network namespace is replaced and this
# runner keeps a dead one with only lo, and never recovers. Check for a
# default route every 10 s; treat a missing one as dead only after two
# consecutive checks. When dead, wait until docker info works again (the
# socket is a shared volume), then end the container by terminating the main
# process so the restart policy starts it in the new namespace. The watchdog
# must NOT exit while dind is down: Docker does not retry a start that fails
# because the network container is not running. $$ is this script's pid, which
# the exec chain below keeps for the runner's main process (pid 1 is docker-init).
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
    until docker info >/dev/null 2>&1; do sleep 5; done
    kill -TERM $$ 2>/dev/null
    exit 0
  done
) &

exec /opt/orchard/entrypoint.sh
