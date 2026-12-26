#!/usr/bin/env bash
# Installs or removes the build status indicator for GNOME Shell.
#   sudo ./install.sh [USER...]            login screen and these desktop users
#   sudo ./install.sh --remove [USER...]   removes both
# A running shell notices it after the next login; the login screen after
# "systemctl restart gdm", which ends every desktop session.
set -euo pipefail

uuid=build-status@runner-orchard.github.io
source_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/$uuid
target=/usr/share/gnome-shell/extensions/$uuid
profile=/etc/dconf/profile/gdm
database=/etc/dconf/db/gdm.d
settings=$database/90-runner-orchard-build-status
profile_text='user-db:user
system-db:gdm
file-db:/usr/share/gdm/greeter-dconf-defaults'

die() { echo "$*" >&2; exit 1; }

# Adds or removes only our entry in the user's own list of extensions.
switch_user() { # add|remove USER
  local uid home
  local -a run
  uid=$(id -u "$2")
  home=$(getent passwd "$2" | cut -d: -f6)
  if [ -S "/run/user/$uid/bus" ]; then
    run=(env "HOME=$home" "XDG_RUNTIME_DIR=/run/user/$uid" "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$uid/bus")
  else
    run=(env -u XDG_RUNTIME_DIR "HOME=$home" dbus-run-session --)
  fi
  (cd / && runuser -u "$2" -- "${run[@]}" gjs -c "
    const Gio = imports.gi.Gio;
    const settings = new Gio.Settings({schema_id: 'org.gnome.shell'});
    const key = 'enabled-extensions';
    const list = settings.get_strv(key).filter(uuid => uuid !== '$uuid');
    if ('$1' === 'add')
        list.push('$uuid');
    if (!settings.set_strv(key, list))
        throw new Error('cannot write the setting');
    Gio.Settings.sync();
    print('$2: ' + settings.get_value(key).print(false));
  ")
}

action=add
if [ "${1:-}" = --remove ]; then action=remove; shift; fi
[ "$(id -u)" = 0 ] || die "run as root"
for user in "$@"; do
  [ "$(id -u "$user")" -ge 1000 ] || die "$user is not a desktop user"
done

if [ "$action" = add ]; then
  if [ -e "$profile" ] && ! grep -qx 'system-db:gdm' "$profile"; then
    die "$profile exists without system-db:gdm; add that line first"
  fi
  if grep -rsl --exclude="${settings##*/}" '^enabled-extensions' "$database"; then
    die "the file above already sets enabled-extensions for the login screen; add $uuid there"
  fi
  install -d -m 755 "$target" "$database" "${profile%/*}"
  install -m 644 "$source_dir"/{metadata.json,extension.js,state.js} "$target"
  [ -e "$profile" ] || install -m 644 /dev/stdin "$profile" <<<"$profile_text"
  install -m 644 /dev/stdin "$settings" <<<"[org/gnome/shell]
enabled-extensions=['$uuid']"
else
  rm -f "$settings"
  # The profile and the database go only if nothing else uses them.
  if [ -d "$database" ] && rmdir --ignore-fail-on-non-empty "$database" && [ ! -e "$database" ]; then
    rm -f "${database%.d}"
    if [ -e "$profile" ] && [ "$(cat "$profile")" = "$profile_text" ]; then rm "$profile"; fi
  fi
  rm -rf "$target"
fi
dconf update
for user in "$@"; do switch_user "$action" "$user"; done
