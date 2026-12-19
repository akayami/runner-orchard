#!/usr/bin/env python3
"""Install the Orchard agent: one LaunchAgent running `orchard supervise`.

The agent reports telemetry and serves `orchard status/pause/resume`. With a
console lifecycle binding it also gates the runner on AC power and pauses. A
second LaunchAgent runs `orchard update` hourly. Installing replaces the older
separate collector, power-routing and health agents and imports their settings.
"""
import argparse
import json
import os
from pathlib import Path
import platform
import plistlib
import re
import shutil
import subprocess
import sys
import time

SHARE = Path.home() / ".local/share/runner-orchard"
BASE = SHARE / "agent"
RUNNER = SHARE / "runner"
AGENTS = Path.home() / "Library/LaunchAgents"
LABEL = "io.runner-orchard.agent"
UPDATER = "io.runner-orchard.updater"
# Replaced by the agent; removed on install.
LEGACY = ["io.runner-orchard.collector", "io.runner-orchard.power-routing", "io.runner-orchard-health"]
LEGACY_COLLECTOR = SHARE / "collector"
LEGACY_ROUTING = SHARE / "power-routing"


def domain():
    return f"gui/{os.getuid()}"


def launchctl(*args, check=True):
    return subprocess.run(["/bin/launchctl", *map(str, args)], capture_output=True, text=True, check=check)


def loaded(label):
    return launchctl("print", f"{domain()}/{label}", check=False).returncode == 0


def unload(label):
    if loaded(label):
        launchctl("bootout", f"{domain()}/{label}")
    (AGENTS / f"{label}.plist").unlink(missing_ok=True)


def private_write(path, data):
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    temporary = path.with_name("." + path.name + ".tmp")
    temporary.write_bytes(data)
    temporary.chmod(0o600)
    temporary.replace(path)


def runner_label():
    if not (RUNNER / ".service").is_file():
        return ""
    value = (RUNNER / ".service").read_text().strip()
    label = Path(value).stem if value.startswith("/") else value
    if not label.startswith("actions.runner."):
        raise SystemExit("Runner LaunchAgent label not found in .service")
    return label


def install_binary(source):
    version = subprocess.run([str(source), "version"], capture_output=True, text=True, check=True).stdout.strip()
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9.+_-]{0,63}", version):
        raise SystemExit("binary reported an invalid version")
    installed = BASE / "versions" / version / "orchard"
    if source.resolve() != installed.resolve():
        installed.parent.mkdir(parents=True, exist_ok=True)
        temporary = installed.with_suffix(".tmp")
        shutil.copyfile(source, temporary)
        temporary.chmod(0o755)
        temporary.replace(installed)
    link = BASE / "orchard.new"
    link.unlink(missing_ok=True)
    link.symlink_to(installed)
    link.replace(BASE / "orchard")
    return BASE / "orchard"


def lifecycle(args):
    """Return the lifecycle binding: explicit flags, else the legacy power-routing install."""
    if args.lifecycle_endpoint:
        token = sys.stdin.readline().strip()
        if not re.fullmatch(r"[0-9a-fA-F]{64}", token):
            raise SystemExit("Expected the host-specific lifecycle token on stdin")
        ca = args.ca.read_bytes() if args.ca else None
        return {"endpoint": args.lifecycle_endpoint, "runner_id": args.runner_id}, token, ca
    legacy = LEGACY_ROUTING / "config.json"
    if legacy.is_file():
        config = json.loads(legacy.read_text())
        ca = LEGACY_ROUTING / "ca.pem"
        return ({"endpoint": config["endpoint"], "runner_id": config["runner_id"]},
                (LEGACY_ROUTING / "token").read_text().strip(), ca.read_bytes() if ca.is_file() else None)
    current = BASE / "agent.json"
    if current.is_file():
        config = json.loads(current.read_text())
        if config.get("lifecycle_endpoint"):
            ca = BASE / "ca.pem"
            return ({"endpoint": config["lifecycle_endpoint"], "runner_id": config["runner_id"]},
                    (BASE / "token").read_text().strip(), ca.read_bytes() if ca.is_file() else None)
    return None, None, None


def set_runner_program(label, gated):
    """Point the runner LaunchAgent at the AC gate, or back at runsvc.sh.

    Editing the plist on disk leaves a running listener and its job untouched;
    launchd reads it at the next load."""
    path = AGENTS / f"{label}.plist"
    settings = plistlib.loads(path.read_bytes())
    runsvc = str(RUNNER / "runsvc.sh")
    program = [str(BASE / "orchard"), "gate", "-pause", str(BASE / "pause"), runsvc] if gated else [runsvc]
    if settings.get("ProgramArguments") != program:
        settings["ProgramArguments"] = program
        path.write_bytes(plistlib.dumps(settings))


def wait_for_agent(binary):
    for _ in range(30):
        result = subprocess.run([str(binary), "status"], capture_output=True, text=True)
        if result.returncode == 0:
            return result.stdout.strip()
        time.sleep(1)
    raise SystemExit(f"Agent did not start; inspect {BASE / 'agent.log'}")


def install(args):
    collector_config = args.config or (BASE / "agent.json" if (BASE / "agent.json").is_file() else LEGACY_COLLECTOR / "config.json")
    collector = json.loads(Path(collector_config).read_text())
    collector = collector.get("collector", collector)
    if not isinstance(collector.get("endpoint"), str):
        raise SystemExit("collector config needs endpoint")
    label = runner_label()
    binding, token, ca = lifecycle(args)
    if binding and not label:
        raise SystemExit("A lifecycle binding needs the Orchard runner in " + str(RUNNER))
    BASE.mkdir(parents=True, exist_ok=True, mode=0o700)
    BASE.chmod(0o700)
    binary = install_binary(args.binary)
    config = {"runner_service": label, "runner_dir": str(RUNNER),
              "pause_file": str(BASE / "pause"), "control_socket": str(BASE / "control.sock"),
              "collector": collector}
    if binding:
        private_write(BASE / "token", token.encode() + b"\n")
        config.update(lifecycle_endpoint=binding["endpoint"], runner_id=binding["runner_id"],
                      token_file=str(BASE / "token"))
        if ca:
            private_write(BASE / "ca.pem", ca)
            config["ca_file"] = str(BASE / "ca.pem")
    private_write(BASE / "agent.json", (json.dumps(config, indent=2) + "\n").encode())

    for old in LEGACY + [LABEL, UPDATER]:
        unload(old)
    if label:
        set_runner_program(label, gated=binding is not None)
    AGENTS.mkdir(parents=True, exist_ok=True)
    log = str(BASE / "agent.log")
    (AGENTS / f"{LABEL}.plist").write_bytes(plistlib.dumps({
        "Label": LABEL, "ProgramArguments": [str(binary), "supervise", "-config", str(BASE / "agent.json")],
        "RunAtLoad": True, "KeepAlive": True, "ThrottleInterval": 10, "Nice": 5,
        "StandardOutPath": log, "StandardErrorPath": log,
    }))
    launchctl("bootstrap", domain(), AGENTS / f"{LABEL}.plist")
    if not args.no_update:
        command = [str(binary), "update", "-dir", str(BASE), "-config", str(BASE / "agent.json"), "-service", LABEL]
        (AGENTS / f"{UPDATER}.plist").write_bytes(plistlib.dumps({
            "Label": UPDATER, "ProgramArguments": command + (["-prerelease"] if args.prerelease else []),
            "RunAtLoad": True, "StartInterval": 3600, "Nice": 10, "ProcessType": "Background",
            "StandardOutPath": str(BASE / "updater.log"), "StandardErrorPath": str(BASE / "updater.log"),
        }))
        launchctl("bootstrap", domain(), AGENTS / f"{UPDATER}.plist")
    print(wait_for_agent(binary))

    # The agent now owns everything these held.
    shutil.rmtree(LEGACY_ROUTING, ignore_errors=True)
    shutil.rmtree(LEGACY_COLLECTOR, ignore_errors=True)
    for name in ("health.py", "health.json", "health.log", ".health-options.json"):
        (RUNNER / name).unlink(missing_ok=True)
    mode = "supervising the runner" if binding else "reporting only (no lifecycle binding)"
    print(f"Agent installed, {mode}. Updates: {'off' if args.no_update else 'hourly'}.")


def uninstall():
    for label in [LABEL, UPDATER]:
        unload(label)
    label = runner_label()
    if label:
        set_runner_program(label, gated=False)
    print(f"Agent unloaded; the runner starts directly again. Files retained at {BASE}.")


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("command", choices=["install", "status", "uninstall"])
    parser.add_argument("--binary", type=Path, help="orchard binary to install")
    parser.add_argument("--config", type=Path, help="collector config (default: keep the installed one)")
    parser.add_argument("--lifecycle-endpoint", help="https://CONSOLE/api/mac-workers/NAME; token on stdin")
    parser.add_argument("--runner-id", type=int, help="GitHub runner ID bound in the console")
    parser.add_argument("--ca", type=Path, help="console CA certificate (PEM), if privately signed")
    parser.add_argument("--prerelease", action="store_true", help="let the updater install pre-releases")
    parser.add_argument("--no-update", action="store_true", help="do not install the hourly updater")
    args = parser.parse_args()
    if platform.system() != "Darwin" or os.getuid() == 0:
        parser.error("run as the regular macOS login user, never root")
    if args.command == "status":
        return subprocess.run([str(BASE / "orchard"), "status"]).returncode
    if args.command == "uninstall":
        uninstall()
        return 0
    if not args.binary:
        parser.error("install requires --binary")
    if args.lifecycle_endpoint and (not args.runner_id or not args.lifecycle_endpoint.startswith("https://")):
        parser.error("--lifecycle-endpoint must be HTTPS and needs --runner-id")
    install(args)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
