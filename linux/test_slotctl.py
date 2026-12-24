import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import slotctl
from slotctl import Gate, Unknown

CONFIG = {"shared": ["a", "b"], "exclusive": "x", "idle_seconds": 60}


class FakeDocker:
    def __init__(self, **states):
        self.states, self.calls, self.policies = states, [], {}
        self.on_end = lambda name: self.states.update({name: "stopped"})
        self.fail_start = False

    def state(self, name, missing_is_stopped=False):
        if self.states[name] == "missing" and missing_is_stopped:
            return "stopped"
        if self.states[name] == "unknown":
            raise Unknown("test")
        return self.states[name]

    def restart_policy(self, name, policy):
        self.policies[name] = policy

    def end_listener(self, name):
        self.calls.append(("end", name))
        self.on_end(name)

    def start(self, name):
        self.calls.append(("start", name))
        if self.fail_start:
            raise Unknown("no network container")
        self.states[name] = "idle"


class GateTest(unittest.TestCase):
    def setUp(self):
        self.now = 1000.0
        mock.patch.object(slotctl, "log", lambda *_: None).start()
        self.addCleanup(mock.patch.stopall)

    def gate(self, **states):
        self.docker = FakeDocker(**states)
        return Gate(CONFIG, self.docker, lambda: self.now)

    def run_for(self, gate, seconds, drain=False):
        for _ in range(int(seconds / 2)):
            gate.step(drain)
            self.now += 2

    def test_exclusive_starts_only_after_quiet_time(self):
        gate = self.gate(a="idle", b="idle", x="stopped")
        self.run_for(gate, 58)
        self.assertEqual(self.docker.calls, [])
        self.run_for(gate, 6)
        self.assertEqual(self.docker.calls, [("start", "x")])
        self.assertEqual(self.docker.policies["x"], "no")

    def test_shared_job_resets_quiet_time_and_takes_exclusive_offline(self):
        gate = self.gate(a="idle", b="idle", x="idle")
        self.run_for(gate, 40)
        self.docker.states["a"] = "busy"
        self.run_for(gate, 6)
        self.assertEqual(self.docker.calls, [])  # settling
        self.run_for(gate, 4)
        self.assertEqual(self.docker.calls, [("end", "x")])
        self.docker.states["a"] = "idle"
        self.run_for(gate, 50)
        self.assertEqual(self.docker.states["x"], "stopped")

    def test_exclusive_job_takes_shared_offline_and_they_return_first(self):
        gate = self.gate(a="idle", b="idle", x="busy")
        self.run_for(gate, 10)
        self.assertEqual(self.docker.calls, [("end", "a"), ("end", "b")])
        self.assertEqual(self.docker.policies, {"a": "no", "b": "no", "x": "no"})
        self.docker.calls.clear()
        self.docker.states["x"] = "stopped"  # --once: ends with its job
        self.run_for(gate, 30)
        self.assertEqual(self.docker.calls, [("start", "a"), ("start", "b")])
        self.assertEqual(self.docker.policies["a"], "unless-stopped")

    def test_busy_slot_is_never_touched(self):
        for drain in (False, True):
            gate = self.gate(a="busy", b="busy", x="busy")
            self.run_for(gate, 200, drain)
            self.assertEqual(self.docker.calls, [])
            self.assertEqual(self.docker.policies, {"x": "no"})

    def test_unknown_is_not_idle(self):
        gate = self.gate(a="unknown", b="idle", x="stopped")
        self.run_for(gate, 300)
        self.assertEqual(self.docker.calls, [])
        gate = self.gate(a="idle", b="stopped", x="unknown")
        self.run_for(gate, 300)
        self.assertEqual(self.docker.calls, [])
        self.run_for(gate, 10)  # not for ever: build slots return
        self.assertEqual(self.docker.calls, [("start", "b")])
        gate = self.gate(a="unknown", b="unknown", x="unknown")
        self.run_for(gate, 300, drain=True)
        self.assertEqual(self.docker.calls, [])

    def test_job_that_arrives_while_going_offline_keeps_the_slot(self):
        gate = self.gate(a="idle", b="idle", x="busy")
        self.docker.on_end = lambda name: self.docker.states.update({name: "busy"})
        self.run_for(gate, 14)
        self.assertEqual(self.docker.calls, [("end", "a"), ("end", "b")])
        self.assertEqual(self.docker.policies, {"a": "unless-stopped", "b": "unless-stopped", "x": "no"})

    def test_jobs_that_arrive_together_are_not_cut_off(self):
        gate = self.gate(a="busy", b="idle", x="idle")
        self.run_for(gate, 4)
        self.docker.states["x"] = "busy"
        self.run_for(gate, 100)
        self.assertEqual(self.docker.calls, [("end", "b")])

    def test_slow_or_failed_end_is_repeated(self):
        gate = self.gate(a="idle", b="stopped", x="busy")
        attempts = []
        def end(_name):
            attempts.append(self.now)
            raise Unknown("exec failed")
        self.docker.end_listener = end
        self.run_for(gate, 60)
        self.assertTrue(2 <= len(attempts) <= 3)
        self.docker.states["x"] = "stopped"
        self.run_for(gate, 4)
        self.assertEqual(self.docker.policies["a"], "unless-stopped")

    def test_job_seen_just_before_the_signal(self):
        gate = self.gate(a="idle", b="stopped", x="busy")
        self.docker.restart_policy = lambda name, policy: self.docker.states.update({name: "busy"})
        self.run_for(gate, 10)
        self.assertEqual(self.docker.calls, [])

    def test_failed_start_backs_off(self):
        gate = self.gate(a="stopped", b="idle", x="stopped")
        self.docker.fail_start = True
        self.run_for(gate, 120)
        self.assertGreater(len(self.docker.calls), 3)
        self.assertLess(len(self.docker.calls), 10)

    def test_drain_and_resume(self):
        gate = self.gate(a="idle", b="busy", x="idle")
        self.run_for(gate, 12, drain=True)
        self.assertEqual(sorted(self.docker.calls), [("end", "a"), ("end", "x")])
        self.docker.states["b"] = "idle"
        self.run_for(gate, 12, drain=True)
        self.assertEqual(set(self.docker.states.values()), {"stopped"})
        self.docker.calls.clear()
        self.run_for(gate, 10)
        self.assertEqual(self.docker.calls, [("start", "a"), ("start", "b")])

    def test_release(self):
        gate = self.gate(a="stopped", b="busy", x="stopped")
        gate.observe()
        gate.release()
        self.assertEqual(self.docker.calls, [("start", "a")])
        gate = self.gate(a="stopped", b="stopped", x="busy")
        gate.observe()
        gate.release()
        self.assertEqual(self.docker.calls, [])

    def test_status_marks_the_exclusive_slot(self):
        gate = self.gate(a="idle", b="idle", x="stopped")
        gate.step()
        status = gate.status(False)
        self.assertFalse(status["drain"])
        self.assertTrue(status["slots"]["x"]["exclusive"])
        self.assertFalse(status["slots"]["a"]["exclusive"])
        self.assertFalse(status["slots"]["b"]["exclusive"])
        self.assertEqual(status["slots"]["a"]["state"], "idle")


class OnDemandGateTest(unittest.TestCase):
    def setUp(self):
        self.now = 1000.0
        mock.patch.object(slotctl, "log", lambda *_: None).start()
        self.addCleanup(mock.patch.stopall)

    def gate(self, **states):
        self.docker = FakeDocker(**states)
        return Gate({**CONFIG, "on_demand": True}, self.docker, lambda: self.now)

    run_for = GateTest.run_for

    def test_shared_slots_are_never_touched(self):
        for drain in (False, True):
            for x in ("stopped", "idle", "busy", "unknown"):
                for shared in ("stopped", "missing", "idle", "busy", "unknown"):
                    gate = self.gate(a=shared, b=shared, x=x)
                    self.run_for(gate, 400, drain)
                    gate.release()
                    self.assertEqual([c for c in self.docker.calls if c[1] != "x"], [])
                    self.assertLessEqual(set(self.docker.policies), {"x"})
                    self.assertEqual((gate.wanted["a"], gate.wanted["b"]), (None, None))

    def test_exclusive_waits_for_all_shared_to_be_stopped(self):
        gate = self.gate(a="missing", b="idle", x="stopped")
        self.run_for(gate, 200)
        self.assertEqual(self.docker.calls, [])
        self.docker.states["b"] = "stopped"
        self.run_for(gate, 58)
        self.assertEqual(self.docker.calls, [])
        self.run_for(gate, 6)
        self.assertEqual(self.docker.calls, [("start", "x")])

    def test_waiting_or_busy_shared_runner_takes_exclusive_offline(self):
        for state in ("idle", "busy"):
            gate = self.gate(a=state, b="unknown", x="idle")
            self.run_for(gate, 4)
            self.assertEqual(self.docker.calls, [])  # settling
            self.run_for(gate, 6)
            self.assertEqual(self.docker.calls, [("end", "x")])

    def test_unknown_shared_slot_leaves_exclusive_alone(self):
        for x in ("idle", "stopped"):
            gate = self.gate(a="unknown", b="missing", x=x)
            self.run_for(gate, 200)
            self.assertIsNone(gate.wanted["x"])
            self.assertEqual(self.docker.calls, [])

    def test_gate_file_drains_for_operator_or_exclusive_job(self):
        for x, drained in (("busy", True), ("idle", False), ("stopped", False), ("unknown", False)):
            gate = self.gate(a="stopped", b="stopped", x=x)
            gate.step()
            self.assertEqual(gate.status(False)["drain"], drained, x)
            self.assertTrue(gate.status(True)["drain"])

    def test_operator_drain_takes_exclusive_offline(self):
        gate = self.gate(a="missing", b="stopped", x="idle")
        self.run_for(gate, 12, drain=True)
        self.assertEqual(self.docker.calls, [("end", "x")])

    def test_jobs_on_both_kinds_at_once(self):
        gate = self.gate(a="stopped", b="missing", x="idle")
        self.run_for(gate, 4)
        self.docker.states.update(a="busy", x="busy")
        self.run_for(gate, 100)
        self.assertEqual(self.docker.calls, [])
        self.assertTrue(gate.status(False)["drain"])

    def test_after_an_exclusive_job_builds_come_first(self):
        gate = self.gate(a="stopped", b="missing", x="busy")
        self.run_for(gate, 200)
        self.docker.states["x"] = "stopped"
        self.run_for(gate, 58)
        self.assertFalse(gate.status(False)["drain"])
        self.assertEqual(self.docker.calls, [])
        self.run_for(gate, 6)
        self.assertEqual(self.docker.calls, [("start", "x")])


class DockerStateTest(unittest.TestCase):
    def state(self, output, commands=()):
        docker = slotctl.Docker()
        with mock.patch.object(docker, "call", return_value=output), \
                mock.patch.object(docker, "commands", return_value=list(commands)):
            return docker.state("a")

    def test_states(self):
        self.assertEqual(self.state("exited 0\n"), "stopped")
        self.assertEqual(self.state("running 7\n", ["bash", slotctl.LISTENER]), "idle")
        self.assertEqual(self.state("running 7\n", [slotctl.LISTENER, slotctl.WORKER]), "busy")

    def test_everything_else_is_unknown(self):
        for output, commands in (("", []), ("running 0\n", []), ("running 7\n", []), ("running 7\n", ["bash"]),
                                 ("restarting 7\n", [slotctl.LISTENER]), ("paused 7\n", [slotctl.LISTENER])):
            with self.assertRaises(Unknown):
                self.state(output, commands)

    def test_missing_container(self):
        def inspect(stderr, **options):
            with mock.patch("subprocess.run", return_value=mock.Mock(returncode=1, stdout="", stderr=stderr)):
                return slotctl.Docker().state("a", **options)
        for stderr in ("error: no such object: a", "Error response from daemon: No such container: a"):
            self.assertEqual(inspect(stderr, missing_is_stopped=True), "stopped")
            with self.assertRaises(Unknown):
                inspect(stderr)
        with self.assertRaises(Unknown):
            inspect("Cannot connect to the Docker daemon", missing_is_stopped=True)

    def test_docker_error_is_unknown(self):
        with mock.patch("subprocess.run", return_value=mock.Mock(returncode=1, stdout="", stderr="no PID column")):
            with self.assertRaises(Unknown):
                slotctl.Docker().state("a")


class CommandTest(unittest.TestCase):
    def run_command(self, on_demand, command):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "slots.json"
            path.write_text(json.dumps({**CONFIG, "on_demand": on_demand, "state_dir": directory}))
            with mock.patch("sys.argv", ["slotctl", "--config", str(path), command]), \
                    mock.patch("subprocess.run", return_value=mock.Mock(returncode=1, stdout="", stderr="error: no such object: a")), \
                    mock.patch("builtins.print") as printed:
                try:
                    slotctl.main()
                    code = 0
                except SystemExit as error:
                    code = error.code
            return code, [call.args[0] for call in printed.call_args_list]

    def test_status_and_idle(self):
        code, lines = self.run_command(True, "idle")
        self.assertEqual((code, lines[:2]), (1, ["a: stopped", "b: stopped"]))  # x is missing too: unknown
        self.assertIn("unknown", lines[2])
        self.assertIn("unknown", self.run_command(False, "status")[1][0])
        self.assertIn("on_demand", self.run_command("yes", "status")[0])


class WatchdogTest(unittest.TestCase):
    BUILD, OTHER = "a" * 64, "b" * 64

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.proc, self.state = self.root / "proc", self.root / "state"
        self.proc.mkdir()
        self.state.mkdir()
        (self.proc / "uptime").write_text("5000.00 1.00\n")
        self.lock = self.root / "host.lock"
        self.lock.touch()
        self.logged, self.ended = [], []
        for name, value in (("PROC", self.proc), ("log", self.logged.append)):
            mock.patch.object(slotctl, name, value).start()
        self.addCleanup(mock.patch.stopall)

    def process(self, pid, comm, container=BUILD, inner=None, parent=0, argv=("x",), lock=False, started=1000):
        path = self.proc / str(pid)
        (path / "fd").mkdir(parents=True)
        cgroup = f"0::/system.slice/docker-{container}.scope\n" if container else "0::/user.slice\n"
        (path / "cgroup").write_text(cgroup)
        (path / "comm").write_text(comm + "\n")
        (path / "status").write_text(f"Name:\t{comm}\nPPid:\t{parent}\nNSpid:\t{pid}\t{inner or pid}\n")
        (path / "stat").write_text(f"{pid} ({comm} x) S {parent} " + "0 " * 17 + f"{started} 0\n")
        (path / "cmdline").write_text("\0".join(argv) + "\0")
        (path / "fd" / "0").symlink_to("/dev/null")
        if lock:
            (path / "fd" / "9").symlink_to(self.lock)

    def holder(self, pid, job, **options):
        # The script argument has many lines, and the path is the container's.
        argv = ("bash", "-c", "\n  lock=$1\n  exec 9>>\"$lock\"\n", "_", "/locks/host.lock", "-s", "600", "/tmp/s", str(job))
        self.process(pid, "bash", argv=argv, lock=True, **options)

    def check(self, now, end=None):
        def record(pid, _started):
            self.ended.append(pid)
            return True
        slotctl.check_lock(str(self.lock), self.state, now=now, end=end or record)
        return json.loads((self.state / "watchdog.json").read_text())

    def test_live_job_is_kept(self):
        self.process(10, slotctl.WORKER, inner=72)
        self.holder(20, 72)
        self.process(21, "flock", parent=20, lock=True)
        for now in (0, 100, 200):
            report = self.check(now)
        self.assertEqual((self.ended, report["live"], report["waiting"]), ([], 2, 1))
        self.assertGreater(report["oldest_wait_seconds"], 4000)

    def test_orphan_needs_two_sightings(self):
        self.holder(20, 72)
        self.check(0)
        self.check(30)
        self.assertEqual(self.ended, [])
        self.assertEqual(self.check(60)["removed_total"], 1)
        self.assertEqual(self.ended, [20])

    def test_leftover_next_to_a_live_job(self):
        self.process(10, slotctl.WORKER, inner=80)
        self.holder(20, 72)
        self.holder(30, 80)
        self.process(21, "flock", parent=20, lock=True)
        self.check(0)
        self.check(60)
        self.assertEqual(sorted(self.ended), [20, 21])

    def test_worker_in_another_container_does_not_count(self):
        self.process(10, slotctl.WORKER, inner=72, container=self.OTHER)
        self.holder(20, 72)
        self.assertEqual(slotctl.classify(20)[0], "orphan")

    def test_old_form_holder(self):
        self.process(20, "sleep", argv=("sleep", "infinity"), lock=True)
        self.assertEqual(slotctl.classify(20)[0], "orphan")
        self.process(10, slotctl.WORKER)
        self.assertEqual(slotctl.classify(20)[0], "unsure")

    def test_reused_pid_starts_again(self):
        self.holder(20, 72)
        self.check(0)
        (self.proc / "20" / "stat").write_text("20 (bash) S 0 " + "0 " * 17 + "2000 0\n")
        self.check(60)
        self.assertEqual(self.ended, [])

    def test_not_in_a_container_is_reported_only(self):
        self.process(20, "flock", container=None, lock=True)
        self.check(0)
        self.check(60)
        self.assertEqual(self.ended, [])
        self.assertTrue(any("WARNING" in line for line in self.logged))

    def test_any_failed_lookup_is_unsure(self):
        self.holder(20, 72)
        self.process(10, slotctl.WORKER, inner=72)
        real = slotctl.read_proc
        for broken in ("comm", "cgroup", "status", "cmdline"):
            def failing(pid, name, broken=broken):
                if name == broken:
                    raise Unknown("no access")
                return real(pid, name)
            with mock.patch.object(slotctl, "read_proc", failing):
                self.assertEqual(slotctl.classify(20)[0], "unsure", broken)
        (self.proc / "10" / "status").write_text("Name:\tx\n")
        self.assertEqual(slotctl.classify(20)[0], "unsure")

    def end(self, kinds):
        sent, kinds = [], iter(kinds)
        with mock.patch("os.pidfd_open", return_value=os.open("/dev/null", os.O_RDONLY)), \
                mock.patch("signal.pidfd_send_signal", lambda _, number: sent.append(int(number))), \
                mock.patch("time.sleep"), mock.patch.object(slotctl, "classify", lambda _: (next(kinds), "")):
            return slotctl.end_process(20, "1000"), sent

    def test_end_rechecks_before_each_signal(self):
        self.holder(20, 72)
        self.assertEqual(self.end(["live"]), (False, []))
        self.assertEqual(self.end(["orphan", "unsure"]), (False, [15]))
        self.assertEqual(self.end(["orphan", "orphan"]), (False, [15, 9]))
        with mock.patch("os.pidfd_open", side_effect=ProcessLookupError):
            self.assertTrue(slotctl.end_process(20, "1000"))


if __name__ == "__main__":
    unittest.main()
