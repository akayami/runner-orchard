#!/bin/bash
# Best-effort preparation of the shared slot volumes, called by
# slot-entrypoint.sh and slot-job-started.sh. Prints a warning on failure and
# always exits 0 so it never fails the caller.
set +e
# A failed read side of the externals copy must count as a failed copy.
set -o pipefail
warn() { echo "slot-prepare: $*" >&2; }

runner_uid=$(id -u)

# Fresh named volumes are root-owned; hand the mount points to the runner user.
for mp in /home/runner/_work /externals-share; do
  if [ -d "$mp" ]; then
    sudo -n chown "$runner_uid" "$mp" 2>/dev/null || warn "cannot chown $mp"
  fi
done

# Job containers write root-owned files into the shared workspace. The slot is
# persistent, so the next checkout would fail on them: hand everything under
# _work that is not owned by the runner user back to it. -xdev stays inside
# the volume and chown -h never follows symlinks.
if [ -d /home/runner/_work ]; then
  sudo -n find /home/runner/_work -xdev ! -user "$runner_uid" -exec chown -h "$runner_uid" {} + 2>/dev/null ||
    warn "cannot fix _work ownership"
fi

# Resync the shared externals copy when the runner's current externals differ
# from the last synced version. Self-update renames /home/runner/externals and
# symlinks it to a new versioned directory, so resolve the symlink. The stamp
# is written last so an interrupted copy is redone.
dll=/home/runner/bin/Runner.Listener.dll
stamp=/externals-share/.orchard-externals-stamp
if [ -e "$dll" ] && [ -d /externals-share ]; then
  sum=$(sha256sum "$dll" 2>/dev/null | cut -d" " -f1)
  if [ -n "$sum" ] && [ "$(cat "$stamp" 2>/dev/null)" != "$sum" ]; then
    src=$(readlink -f /home/runner/externals 2>/dev/null)
    if [ -n "$src" ] && [ -d "$src" ]; then
      if (cd "$src" && tar -cf - .) | (cd /externals-share && tar -xf -) 2>/dev/null; then
        echo "$sum" >"$stamp" 2>/dev/null || warn "cannot write externals stamp"
      else
        warn "externals copy failed"
      fi
    fi
  fi
fi
exit 0
