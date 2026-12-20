#!/bin/bash
# Controller-managed runner pods get a brand-new dind per job. Emulate that for
# containers, volumes and networks, keep bounded image/build caches, and drop
# stale workspaces. Never fails the job.
# The runner runs hooks with `bash -e -o pipefail`; nothing here may fail a
# job (e.g. on a slot without a Docker daemon), so turn that off.
set +e +o pipefail
# Release the optional host lock taken by job-started.sh.
[ -f /tmp/orchard-host-lock.pid ] && kill "$(cat /tmp/orchard-host-lock.pid)" 2>/dev/null; rm -f /tmp/orchard-host-lock.pid
docker ps -aq | xargs -r docker rm -f >/dev/null 2>&1
docker volume ls -q | xargs -r docker volume rm -f >/dev/null 2>&1
docker network prune -f >/dev/null 2>&1
docker builder prune -af --filter "until=${ORCHARD_BUILD_CACHE_HOURS:-72}h" >/dev/null 2>&1
docker image prune -af --filter "until=${ORCHARD_IMAGE_CACHE_HOURS:-168}h" >/dev/null 2>&1
find /home/runner/_work -mindepth 1 -maxdepth 1 ! -name '_*' -mmin +1440 -exec rm -rf {} + 2>/dev/null
exit 0
