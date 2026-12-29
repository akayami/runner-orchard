#!/bin/bash
# Empty the work folder of a single-use slot, so that a job never finds what an
# earlier one left there. actions/checkout reuses a Git folder it finds, and
# state in it can survive: after a sparse checkout, `sparseCheckout = true`
# stayed and the next full checkout silently lacked most files.
# Fails when something is left: the slot must then not take a job.
#   jit-clean.sh [folder]
set -u
work=${1:-/home/runner/_work}
[ -d "$work" ] || exit 0
clean() { "$@" find "$work" -xdev -mindepth 1 -maxdepth 1 -exec "$@" rm -rf --one-file-system -- {} + 2>/dev/null; }
left() { find "$work" -mindepth 1 -maxdepth 1 -print -quit 2>&1; }
clean
# Containers of a job may have left files of root.
[ -z "$(left)" ] || clean sudo -n
[ -z "$(left)" ] && exit 0
echo "jit-clean: cannot empty $work, left: $(left)" >&2
exit 1
