#!/usr/bin/env python3
"""Install the unprivileged telemetry collector independently of the build runner."""
import argparse
import json
import os
from pathlib import Path
import platform
import plistlib
import re
import shutil
import subprocess

LABEL = "io.runner-orchard.collector"
UPDATER = "io.runner-orchard.updater"
BASE = Path.home() / ".local/share/runner-orchard/collector"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["install", "status", "uninstall"])
    parser.add_argument("--binary", type=Path)
    parser.add_argument("--config", type=Path)
    parser.add_argument("--prerelease", action="store_true", help="let the updater install pre-releases")
    parser.add_argument("--no-update", action="store_true", help="do not install the hourly updater")
    args = parser.parse_args()
    if platform.system() != "Darwin" or os.getuid() == 0:
        parser.error("run as the regular macOS login user, never root")
    agents = Path.home() / "Library/LaunchAgents"
    plist = agents / f"{LABEL}.plist"
    updater_plist = agents / f"{UPDATER}.plist"
    target = f"gui/{os.getuid()}/{LABEL}"
    updater_target = f"gui/{os.getuid()}/{UPDATER}"
    if args.command == "status":
        return subprocess.run(["launchctl", "print", target]).returncode
    loaded = subprocess.run(["launchctl", "print", target], capture_output=True).returncode == 0
    updater_loaded = subprocess.run(["launchctl", "print", updater_target], capture_output=True).returncode == 0
    if updater_loaded:
        subprocess.run(["launchctl", "bootout", updater_target], check=True)
    if args.command == "uninstall":
        if loaded:
            subprocess.run(["launchctl", "bootout", target], check=True)
        plist.unlink(missing_ok=True)
        updater_plist.unlink(missing_ok=True)
        print(f"Collector unloaded. Private config/binary retained at {BASE} for review.")
        return 0
    if not args.binary or not args.config:
        parser.error("install requires --binary and --config")
    config = json.loads(args.config.read_text())
    if not isinstance(config.get("endpoint"), str):
        parser.error("config needs endpoint")
    if loaded:
        subprocess.run(["launchctl", "bootout", target], check=True)
    BASE.mkdir(parents=True, exist_ok=True, mode=0o700)
    BASE.chmod(0o700)
    # versions/<version>/orchard holds each release; the orchard symlink names
    # the one the service runs, so the updater can switch and roll back.
    version = subprocess.run([str(args.binary), "version"], capture_output=True, text=True, check=True).stdout.strip()
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9.+_-]{0,63}", version):
        parser.error("binary reported an invalid version")
    installed = BASE / "versions" / version / "orchard"
    if args.binary.resolve() != installed.resolve():
        installed.parent.mkdir(parents=True, exist_ok=True)
        temporary = installed.with_suffix(".tmp")
        shutil.copyfile(args.binary, temporary)
        temporary.chmod(0o755)
        temporary.replace(installed)
    binary = BASE / "orchard"
    link = BASE / "orchard.new"
    link.unlink(missing_ok=True)
    link.symlink_to(installed)
    link.replace(binary)
    saved = BASE / "config.json"
    saved.write_text(json.dumps(config, indent=2) + "\n")
    saved.chmod(0o600)
    plist.parent.mkdir(parents=True, exist_ok=True)
    plist.write_bytes(plistlib.dumps({
        "Label": LABEL, "ProgramArguments": [str(binary), "collect", "-config", str(saved)],
        "RunAtLoad": True, "KeepAlive": True, "ThrottleInterval": 30, "Nice": 10,
        "ProcessType": "Background",
        "StandardOutPath": str(BASE / "collector.log"),
        "StandardErrorPath": str(BASE / "collector.log"),
    }))
    subprocess.run(["launchctl", "bootstrap", f"gui/{os.getuid()}", str(plist)], check=True)
    if args.no_update:
        updater_plist.unlink(missing_ok=True)
    else:
        command = [str(binary), "update", "-dir", str(BASE), "-config", str(saved), "-service", LABEL]
        updater_plist.write_bytes(plistlib.dumps({
            "Label": UPDATER, "ProgramArguments": command + (["-prerelease"] if args.prerelease else []),
            "RunAtLoad": True, "StartInterval": 3600, "Nice": 10, "ProcessType": "Background",
            "StandardOutPath": str(BASE / "updater.log"),
            "StandardErrorPath": str(BASE / "updater.log"),
        }))
        subprocess.run(["launchctl", "bootstrap", f"gui/{os.getuid()}", str(updater_plist)], check=True)
    print("Collector installed. Existing runners and power services were not changed.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
