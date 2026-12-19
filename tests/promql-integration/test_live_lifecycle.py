# SPDX-License-Identifier: GPL-3.0-or-later
"""Check how the HTTP check ends the Agent it started, with a fake child process and no Agent.

Every path that started the child ends it and waits for it; /exit goes only to an Agent whose identity was verified.
"""

import json
from pathlib import Path
import socket
import subprocess
import unittest
from unittest.mock import patch

import pytest

import live

READY = {"pid": 12345, "port": 1, "host": "owned-fixture", "base": 1700002800, "child": "child"}


class FakeChild:
    """Stands for the Agent's Popen object: it runs until killed, or until it follows /exit when told to."""

    def __init__(self, follows_exit=False):
        self.pid, self.returncode, self.follows_exit = READY["pid"], None, follows_exit
        self.killed, self.waits = False, []

    def poll(self):
        return self.returncode

    def wait(self, timeout=None):
        self.waits.append(timeout)
        if self.returncode is None:
            if timeout is None:
                raise AssertionError("an unbounded wait on a child that runs")
            raise subprocess.TimeoutExpired("netdata", timeout)
        return self.returncode

    def kill(self):
        self.killed, self.returncode = True, -9


class LifecycleTests(unittest.TestCase):
    @pytest.fixture(autouse=True)
    def _scratch(self, toolbox):
        # A private directory in this run's scratch, removed with it.
        self.toolbox = toolbox

    def qualify(self, child, answer, ready=True):
        """Run qualify() against `child`; `answer(target)` stands for each HTTP request. Returns the targets."""
        run = self.toolbox.scratch("identity")
        targets = []

        def launch(command, **options):
            root = Path(options["cwd"])
            if ready:
                (root / "cache/promql-live-ready.json").write_text(json.dumps(READY))
                with socket.socket(socket.AF_UNIX) as pipe:  # what the Agent creates before it is ready
                    pipe.bind(options["env"]["NETDATA_PIPENAME"])
            for name in sorted(live.HOST_CASES):
                options["stdout"].write((json.dumps({"host_readiness_case": name, "errors": 0}) + "\n").encode())
            return child

        def request(port, target, *arguments, **options):
            targets.append(target)
            return answer(target)

        with patch.object(live.subprocess, "Popen", launch), patch.object(live, "request", request):
            live.qualify(run / "unused-netdata", "array", run, runtime=self.toolbox.agent_runtime())
        return targets

    @staticmethod
    def identity(uid):
        return {"status": 200}, json.dumps({"uid": uid, "mirrored_hosts": ["promql-fixture-main"]}).encode()

    def test_wrong_http_identity_never_receives_exit(self):
        child, targets = FakeChild(), []
        with self.assertRaisesRegex(RuntimeError, "HTTP instance identity differs"):
            targets = self.qualify(child, lambda target: self.identity("another-fixture"))
        self.assertTrue(child.killed)
        self.assertEqual(child.waits[-1], None)
        self.assertNotIn("/exit", targets)

    def test_an_interrupt_during_the_checks_ends_and_reaps_the_child(self):
        child, targets = FakeChild(), []

        def answer(target):
            targets.append(target)
            if target == "/api/v1/info":
                return self.identity(READY["host"])
            if target == "/exit":
                raise TimeoutError("timed out")
            raise KeyboardInterrupt

        with self.assertRaises(KeyboardInterrupt):
            self.qualify(child, answer)
        self.assertEqual(targets[0], "/api/v1/info")
        self.assertEqual(targets[-1], "/exit")
        self.assertEqual(child.waits, [live.STOP_SECONDS, None])
        self.assertTrue(child.killed)

    def test_a_readiness_timeout_ends_and_reaps_the_child(self):
        child = FakeChild()
        with (patch.object(live, "READY_SECONDS", 0.2),
              self.assertRaisesRegex(RuntimeError, "did not publish readiness")):
            self.qualify(child, lambda target: self.fail(f"no request before readiness: {target}"), ready=False)
        self.assertTrue(child.killed)
        self.assertEqual(child.waits, [live.STOP_SECONDS, None])


class EndTests(unittest.TestCase):
    def test_a_child_that_follows_exit_is_not_killed(self):
        child, item = FakeChild(), {}

        def request(port, target, **options):
            self.assertEqual((port, target, options), (1, "/exit", {"timeout": live.EXIT_REQUEST_SECONDS}))
            child.returncode = 0
            raise TimeoutError("timed out")

        with patch.object(live, "request", request):
            live.end(child, 1, item, live.EXIT_SECONDS)
        self.assertFalse(child.killed)
        self.assertEqual(item, {"shutdown_read_error": "timed out", "exit": 0})

    def test_a_child_that_ignores_exit_is_killed_after_the_grace_time(self):
        child, item = FakeChild(), {}
        with patch.object(live, "request", side_effect=TimeoutError("timed out")):
            live.end(child, 1, item, 0.1)
        self.assertTrue(child.killed)
        self.assertEqual(item, {"shutdown_read_error": "timed out", "killed": True, "exit": -9})

    def test_an_interrupt_while_waiting_still_kills_and_reaps(self):
        child, item = FakeChild(), {}

        def wait(timeout=None):
            if timeout is not None:
                raise KeyboardInterrupt
            return FakeChild.wait(child, timeout)

        child.wait = wait
        with patch.object(live, "request", side_effect=TimeoutError("timed out")), \
                self.assertRaises(KeyboardInterrupt):
            live.end(child, 1, item, live.EXIT_SECONDS)
        self.assertTrue(child.killed)
        self.assertEqual(item["exit"], -9)
