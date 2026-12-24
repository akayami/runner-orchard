#!/usr/bin/env python3
"""Host tools for runner slots that share one host lock (see ci/job-started.sh).

gate      service: keeps a runner offline while it could only wait for the lock,
          so GitHub gives its jobs to another runner. Shared slots come first.
watchdog  one check (run it every minute): ends lock processes without a job.
status, idle NAME..., drain, resume    for operators.

Rule for all of it: a failed or incomplete lookup is Unknown. Unknown is never
treated as idle or orphaned and never leads to an action.
"""
import argparse
import json
import os
import re
import signal
import subprocess
import sys
import time
from pathlib import Path

PROC = Path("/proc")
CGROUP = Path("/sys/fs/cgroup")
DEFAULT_CONFIG = "/etc/runner-orchard/slots.json"
POLL_SECONDS = 2
STOP_RETRY_SECONDS = 20
# A listener accepts a job a second or two before its worker process exists.
# Jobs often arrive together, so wait this long before taking a slot offline.
SETTLE_SECONDS = 6
# With the exclusive slot unreadable for longer, build slots return; the lock
# still protects the host.
UNKNOWN_LIMIT_SECONDS = 300
REMIND_SECONDS = 600
MAX_BACKOFF = 60
ORPHAN_SECONDS = 45
WORKER, LISTENER = "Runner.Worker", "Runner.Listener"
GONE = (FileNotFoundError, ProcessLookupError)


class Unknown(Exception):
    """The state could not be established."""


def log(message):
    print(message, flush=True)


def load_config(path):
    config = json.loads(Path(path).read_text())
    shared, exclusive = config["shared"], config["exclusive"]
    if (not isinstance(shared, list) or not shared or not isinstance(exclusive, str) or not exclusive
            or len({*shared, exclusive}) != len(shared) + 1):
        raise SystemExit("config: shared (list) and exclusive (name) must be distinct container names")
    config.setdefault("idle_seconds", 60)
    if not isinstance(config.setdefault("on_demand", False), bool):
        raise SystemExit("config: on_demand must be true or false")
    config.setdefault("state_dir", "/var/lib/runner-orchard-slots")
    return config


def write_json(path, data):
    temporary = path.with_suffix(".tmp")
    temporary.write_text(json.dumps(data) + "\n")
    temporary.replace(path)


def read_proc(pid, name):
    """Contents of /proc/PID/NAME; None when the process is gone."""
    try:
        return (PROC / str(pid) / name).read_bytes().decode(errors="replace")
    except GONE:
        return None
    except OSError as error:
        raise Unknown(f"cannot read {name} of pid {pid}: {error}") from error


# --- containers -------------------------------------------------------------

class Docker:
    def call(self, *args):
        try:
            result = subprocess.run(["docker", *args], capture_output=True, text=True, timeout=30, check=False)
        except (OSError, subprocess.TimeoutExpired) as error:
            raise Unknown(f"docker {args[0]}: {error}") from error
        if result.returncode:
            raise Unknown(f"docker {args[0]}: {result.stderr.strip()[:200]}")
        return result.stdout

    def commands(self, pid):
        """Command names of all processes in the container with main process pid."""
        text = read_proc(pid, "cgroup")
        match = re.search(r"^0::(/.+)$", text or "", re.M)
        if not match:
            raise Unknown(f"no cgroup for pid {pid}")
        try:
            pids = (CGROUP / match[1].lstrip("/") / "cgroup.procs").read_text().split()
        except OSError as error:
            raise Unknown(f"cannot list container processes: {error}") from error
        return [name.strip() for name in (read_proc(p, "comm") for p in pids) if name]

    def state(self, name, missing_is_stopped=False):
        """stopped, busy or idle; anything else raises Unknown."""
        try:
            output = self.call("inspect", "-f", "{{.State.Status}} {{.State.Pid}}", name)
        except Unknown as error:
            if missing_is_stopped and re.search("no such (object|container)", str(error), re.I):
                return "stopped"
            raise
        status, _, pid = output.strip().partition(" ")
        if status in ("exited", "created"):
            return "stopped"
        if status != "running" or not pid.isdigit() or pid == "0":
            raise Unknown(f"container is {status or 'unreadable'}")
        commands = self.commands(pid)
        if WORKER in commands:
            return "busy"
        if LISTENER in commands:
            return "idle"
        raise Unknown("no runner process yet")

    def restart_policy(self, name, policy):
        self.call("update", f"--restart={policy}", name)

    def end_listener(self, name):
        # INT ends the listener cleanly, including its GitHub session.
        self.call("exec", name, "pkill", "-INT", "-x", LISTENER)

    def start(self, name):
        self.call("start", name)


# --- gate -------------------------------------------------------------------

class Gate:
    def __init__(self, config, docker, clock=time.monotonic):
        self.shared, self.exclusive = config["shared"], config["exclusive"]
        self.idle_seconds = config["idle_seconds"]
        # Shared slots are single-use runners that "orchard agent" creates and starts.
        self.on_demand = config.get("on_demand", False)
        self.docker, self.clock = docker, clock
        self.states, self.since, self.wanted = {}, {}, {}
        self.quiet_since = None
        self.stopping = {}  # name -> time the listener was asked to end
        self.retry = {}     # name -> (time of next start attempt, delay)
        self.unwanted = {}  # name -> since when it is idle but should be offline
        self.changed = {}   # name -> time of the last state change
        self.reported = {}

    def note(self, name, message):
        last, since = self.reported.get(name, (None, 0))
        if message and (message != last or self.clock() - since >= REMIND_SECONDS):
            log(f"WARNING {name}: {message}")
        elif message or not last:
            return
        self.reported[name] = (message, self.clock())

    def observe(self):
        for name in [*self.shared, self.exclusive]:
            try:
                state, problem = self.docker.state(name, self.on_demand and name in self.shared), None
            except Unknown as error:
                state, problem = "unknown", f"state unknown: {error}"
            self.note(name, problem)
            if self.states.get(name) != state:
                self.states[name], self.since[name] = state, time.time()
                self.changed[name] = self.clock()
                if name == self.exclusive and state in ("idle", "busy"):
                    # However it was started, it must not restart by itself.
                    try:
                        self.docker.restart_policy(name, self.policy(name))
                    except Unknown as error:
                        log(f"WARNING {name}: {error}")

    def decide(self, drain):
        """What each slot should be: online, offline, or None (leave it alone)."""
        shared = [self.states[name] for name in self.shared]
        exclusive = self.states[self.exclusive]
        now = self.clock()
        # A waiting single-use runner is about to have a job, so only stopped is quiet.
        quiet = "stopped" if self.on_demand else "idle"
        if all(state == quiet for state in shared) and exclusive != "busy":
            self.quiet_since = now if self.quiet_since is None else self.quiet_since
        else:
            self.quiet_since = None
        if drain:
            offline = dict.fromkeys(self.states, "offline")
            return {**offline, **dict.fromkeys(self.shared)} if self.on_demand else offline
        for_shared = {"busy": "offline", "unknown": None}.get(exclusive, "online")
        if exclusive == "unknown" and now - self.changed[self.exclusive] >= UNKNOWN_LIMIT_SECONDS:
            for_shared = "online"
        for_exclusive = None
        if "busy" in shared or (self.on_demand and "idle" in shared):
            for_exclusive = "offline"
        elif self.quiet_since is not None and now - self.quiet_since >= self.idle_seconds:
            for_exclusive = "online"
        if self.on_demand:
            for_shared = None  # the agent's; gate.json holds it back
        return {**dict.fromkeys(self.shared, for_shared), self.exclusive: for_exclusive}

    def policy(self, name):
        # The exclusive runner ends after each job; only the gate starts it.
        return "no" if name == self.exclusive else "unless-stopped"

    def step(self, drain=False):
        self.observe()
        self.wanted = self.decide(drain)
        for name, wanted in self.wanted.items():
            try:
                self.act(name, wanted)
            except Unknown as error:
                log(f"{name}: {error}")

    def act(self, name, wanted):
        state, now = self.states[name], self.clock()
        if name in self.stopping:
            if state == "stopped":
                del self.stopping[name]
                log(f"{name}: offline")
            elif state == "busy" or (state == "idle" and wanted == "online"):
                # It took a job after all, or is wanted again before it ended.
                self.docker.restart_policy(name, self.policy(name))
                del self.stopping[name]
                log(f"{name}: stays online ({state})")
        if wanted != "offline" or state != "idle":
            self.unwanted.pop(name, None)
        if wanted == "offline" and state == "idle":
            if now - self.unwanted.setdefault(name, now) < SETTLE_SECONDS:
                return
            if now - self.stopping.get(name, float("-inf")) >= STOP_RETRY_SECONDS:
                self.stopping[name] = now
                self.docker.restart_policy(name, "no")
                if self.docker.state(name) == "idle":
                    self.docker.end_listener(name)
        elif wanted == "online" and state == "stopped":
            due, delay = self.retry.get(name, (now, 1))
            if now >= due:
                self.retry[name] = (now + delay, min(delay * 2, MAX_BACKOFF))
                self.docker.restart_policy(name, self.policy(name))
                self.docker.start(name)
                log(f"{name}: started")
        elif state in ("idle", "busy"):
            self.retry.pop(name, None)

    def status(self, drain):
        # gate.json is also the agent's gate file: no build starts beside an exclusive job.
        drain = drain or (self.on_demand and self.states[self.exclusive] == "busy")
        return {"time": time.time(), "drain": drain, "slots": {
            name: {"state": self.states[name], "since": self.since[name], "wanted": self.wanted[name],
                   "exclusive": name == self.exclusive}
            for name in self.states}}

    def release(self):
        """On a normal stop, do not leave build slots offline."""
        if self.on_demand:
            return
        if self.states.get(self.exclusive) == "busy":
            log("stopping while the exclusive slot runs a job; offline slots stay offline")
            return
        for name in self.shared:
            if self.states.get(name) == "stopped" or name in self.stopping:
                try:
                    self.docker.restart_policy(name, self.policy(name))
                    self.docker.start(name)
                except Unknown as error:
                    log(f"{name}: {error}")


def run_gate(config, state_dir):
    gate, drain = Gate(config, Docker()), state_dir / "drain"
    ended = []
    for number in (signal.SIGTERM, signal.SIGINT):
        signal.signal(number, lambda *_: ended.append(True))
    log("gate started")
    while not ended:
        gate.step(drain.exists())
        write_json(state_dir / "gate.json", gate.status(drain.exists()))
        time.sleep(POLL_SECONDS)
    if not drain.exists():
        gate.release()


# --- watchdog ---------------------------------------------------------------

def container_of(pid):
    """Docker container id; None when the process is gone or not in a container."""
    match = re.search(r"docker[-/]([0-9a-f]{64})", read_proc(pid, "cgroup") or "")
    return match[1] if match else None


def status_field(pid, field):
    text = read_proc(pid, "status")
    if text is None:
        return None
    match = re.search(rf"^{field}:\s*(.+)$", text, re.M)
    if not match:
        raise Unknown(f"no {field} for pid {pid}")
    return match[1].split()[-1]


def start_time(pid):
    text = read_proc(pid, "stat")
    fields = text.rpartition(")")[2].split() if text else []
    return fields[19] if len(fields) > 19 and fields[0] != "Z" else None


def all_pids():
    return [int(entry) for entry in os.listdir(PROC) if entry.isdigit()]


def lock_users(lock):
    """Processes that have the lock file open. The path differs per container."""
    wanted, found = os.stat(lock), []
    for pid in all_pids():
        try:
            for fd in os.listdir(PROC / str(pid) / "fd"):
                try:
                    info = os.stat(PROC / str(pid) / "fd" / fd)
                except GONE:
                    continue
                if (info.st_dev, info.st_ino) == (wanted.st_dev, wanted.st_ino):
                    found.append(pid)
                    break
        except GONE:
            continue
        except OSError as error:
            raise Unknown(f"cannot read open files of pid {pid}: {error}") from error
    return found


def holder_job(pid):
    """Worker pid named by a holder: bash -c SCRIPT _ LOCK FLAG WAIT STATE JOB."""
    argv = (read_proc(pid, "cmdline") or "").split("\0")[:-1]
    if (len(argv) == 9 and argv[1] == "-c" and argv[3] == "_" and argv[5] in ("-s", "-x")
            and argv[6].isdigit() and argv[8].isdigit()):
        return argv[8]
    return None


def owner(pid, container):
    """(holder pid, its job) for a process or its nearest holder ancestor."""
    while pid and container_of(pid) == container:
        job = holder_job(pid)
        if job:
            return pid, job
        pid = int(status_field(pid, "PPid") or 0)
    return None, None


def workers(container):
    """Pids, inside the container, of its running jobs."""
    found = []
    for pid in all_pids():
        name = read_proc(pid, "comm")
        if name is None:
            continue
        if not name.strip():
            raise Unknown(f"empty name for pid {pid}")
        if name.strip() == WORKER and container_of(pid) == container:
            inner = status_field(pid, "NSpid")
            if inner:
                found.append(inner)
    return found


def classify(pid):
    """live, orphan or unsure, with the reason."""
    try:
        container = container_of(pid)
        if not container:
            return "unsure", "not in a container"
        _, job = owner(pid, container)
        running = workers(container)
    except Unknown as error:
        return "unsure", str(error)
    if job:
        return ("live", f"job {job}") if job in running else ("orphan", f"job {job} is gone")
    return ("unsure", "unknown process while a job runs") if running else ("orphan", "no job in its container")


def end_process(pid, started):
    """End an orphan. The pidfd makes sure no other process gets the signal."""
    try:
        handle = os.pidfd_open(pid)
    except ProcessLookupError:
        return True
    try:
        for number in (signal.SIGTERM, signal.SIGKILL):
            if start_time(pid) != started or classify(pid)[0] != "orphan":
                return start_time(pid) is None
            signal.pidfd_send_signal(handle, number)
            for _ in range(50):
                if start_time(pid) != started:
                    return True
                time.sleep(0.1)
        return False
    except ProcessLookupError:
        return True
    finally:
        os.close(handle)


def check_lock(lock, state_dir, dry_run=False, now=None, end=end_process):
    now = time.time() if now is None else now
    report = state_dir / "watchdog.json"
    try:
        previous = json.loads(report.read_text())
    except (OSError, ValueError):
        previous = {}
    seen, result = previous.get("orphans", {}), {"live": 0, "unsure": 0, "waiting": 0}
    orphans, removed, oldest = {}, previous.get("removed_total", 0), 0
    uptime = float((PROC / "uptime").read_text().split()[0])
    for pid in lock_users(lock):
        kind, reason = classify(pid)
        started = start_time(pid)
        if started is None:
            continue
        if (read_proc(pid, "comm") or "").strip() == "flock":
            result["waiting"] += 1
            holder, _ = owner(pid, container_of(pid))
            born = start_time(holder or pid)
            if born:
                oldest = max(oldest, uptime - int(born) / os.sysconf("SC_CLK_TCK"))
        if kind != "orphan":
            result[kind] += 1
            if kind == "unsure":
                log(f"WARNING lock process {pid} left alone: {reason}")
            continue
        key = f"{pid}:{started}"
        first = seen.get(key, now)
        if now - first >= ORPHAN_SECONDS and not dry_run:
            if end(pid, started):
                removed += 1
                log(f"ended lock process {pid} without a job ({reason})")
                continue
            log(f"WARNING lock process {pid} could not be ended ({reason})")
        else:
            log(f"lock process {pid} has no job ({reason}), first seen {now - first:.0f}s ago")
        orphans[key] = first
    write_json(report, {"time": now, **result, "orphans": orphans, "removed_total": removed,
                        "oldest_wait_seconds": round(oldest)})


# --- command line -----------------------------------------------------------

def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--config", default=DEFAULT_CONFIG)
    parser.add_argument("--dry-run", action="store_true", help="watchdog: report only")
    parser.add_argument("command", choices=["gate", "watchdog", "status", "idle", "drain", "resume"])
    parser.add_argument("names", nargs="*")
    args = parser.parse_args()
    config = load_config(args.config)
    state_dir = Path(config["state_dir"])
    slots = [*config["shared"], config["exclusive"]]
    if args.command == "gate":
        run_gate(config, state_dir)
    elif args.command == "watchdog":
        try:
            check_lock(config["lock"], state_dir, args.dry_run)
        except (Unknown, OSError) as error:
            sys.exit(f"WARNING lock check failed: {error}")
    elif args.command in ("drain", "resume"):
        if args.command == "drain":
            (state_dir / "drain").touch()
        else:
            (state_dir / "drain").unlink(missing_ok=True)
    else:
        ready = True
        for name in args.names or slots:
            try:
                state = Docker().state(name, config["on_demand"] and name in config["shared"])
            except Unknown as error:
                state = f"unknown ({error})"
            ready = ready and state in ("idle", "stopped")
            print(f"{name}: {state}")
        if (state_dir / "drain").exists():
            print("draining")
        if args.command == "idle" and not ready:
            sys.exit(1)


if __name__ == "__main__":
    main()
