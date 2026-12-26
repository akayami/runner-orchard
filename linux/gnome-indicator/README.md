# Build status in the GNOME top bar

A small GNOME Shell extension for a desktop that also runs builds. It shows on the
login screen, the desktop and the lock screen whether the machine is building. It
only displays: no menu, no button, no influence on when builds run.

| Text | Meaning |
|---|---|
| `Building · 12 min` | a build runs |
| `Finishing a build · 12 min` | a build runs, new ones are not accepted |
| `Free` | nothing runs, new builds are not accepted |
| `Idle, builds may start` | nothing runs, a build may start at any time |
| `Builds: unknown` | the status file is missing, unclear or older than 15 s |

It reads `/run/runner-orchard-agent/status.json` every 3 seconds. `orchard agent`
writes that file when `agent.json` has `"status_file"` set to this path and the unit
has `RuntimeDirectory=runner-orchard-agent`.

It is made for GNOME Shell 51. Another version does not load it until
`shell-version` in `metadata.json` names that version; test it there first.

## Install

    sudo ./install.sh alice bob

This installs it for the whole system, switches it on for the login screen (dconf
database `gdm`) and adds it to the extensions of the users named. Their other
extensions stay as they are. Users see it after their next login.

The login screen shows it after `sudo systemctl restart gdm`. **That ends every
desktop session**, so do it only when nobody is logged in.

## Remove, also when the login screen does not work

Over SSH:

    sudo ./install.sh --remove alice bob
    sudo systemctl restart gdm

Name the same users as at the install; an entry left in the list of another user
does nothing.

For the first restart, let the machine go back by itself if nobody stops it:

    sudo systemd-run --on-active=5min --unit=indicator-undo \
      sh -c '/path/to/install.sh --remove; systemctl restart gdm'
    sudo systemctl restart gdm
    sudo systemctl stop indicator-undo.timer    # once the login screen works

## Test

`node --test linux/gnome-indicator/test_state.mjs` checks the texts. To see the
extension without a login, start `gnome-shell --headless --virtual-monitor 1280x720
--mode=gdm` (or `--mode=user`) with a home directory and session bus of its own.
