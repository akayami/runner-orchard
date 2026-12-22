#!/bin/bash
# Prepare the shared slot volumes, then run the normal job-started hook.
/opt/orchard/slot-prepare.sh || true
# Same shell options the runner uses for a hook script.
exec bash -e -o pipefail /opt/orchard/job-started.sh
