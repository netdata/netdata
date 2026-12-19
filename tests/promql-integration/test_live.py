# SPDX-License-Identifier: GPL-3.0-or-later
"""Check the actual HTTP launch environment without starting an Agent."""

import os
from pathlib import Path
import unittest
from unittest.mock import patch

import pytest

import live


class LaunchRecorded(Exception):
    pass


class LiveLaunchTests(unittest.TestCase):
    @pytest.fixture(autouse=True)
    def _scratch(self, toolbox):
        # A private directory in this run's scratch, removed with it.
        self.toolbox = toolbox

    def launch(self, runtime=None):
        """The keyword arguments with which qualify() starts the Agent, from a run directory of this run."""
        run = self.toolbox.scratch("launch")
        captured = {}

        def record_launch(command, **options):
            captured.update(options)
            raise LaunchRecorded

        inherited = {"NETDATA_RUN_DIR": "/inherited-fixture-run",
                     "NETDATA_PIPENAME": "/inherited-fixture.pipe", "NETDATA_OTHER_FIXTURE": "unused"}
        with patch.dict(os.environ, inherited), patch.object(live.subprocess, "Popen", record_launch):
            with self.assertRaises(LaunchRecorded):
                live.qualify(run / "unused-netdata", "array", run, runtime=runtime)
        return captured

    def check_launch(self, given):
        captured = self.launch(given)
        environment = captured["env"]
        self.assertEqual({key for key in environment if key.startswith("NETDATA_")},
                         {"NETDATA_RUN_DIR", "NETDATA_PIPENAME"})
        fixture = Path(captured["cwd"])
        runtime = Path(environment["NETDATA_RUN_DIR"]).resolve(strict=True)
        pipe = Path(environment["NETDATA_PIPENAME"])
        self.assertEqual(runtime, given.resolve() if given else fixture / "run")
        self.assertEqual(runtime.stat().st_uid, os.getuid())
        self.assertEqual(runtime.stat().st_mode & 0o077, 0)
        self.assertEqual(pipe, runtime / live.PIPE_NAME)
        self.assertEqual(environment["PROMQL_FIXTURE_ROOT"], str(fixture))
        self.assertEqual(environment["DO_NOT_TRACK"], "1")
        return pipe

    def test_launch_uses_the_drivers_runtime_after_filtering_inherited_settings(self):
        pipe = self.check_launch(self.toolbox.agent_runtime())
        self.assertLess(len(os.fsencode(pipe)), live.PIPE_BYTES)

    def test_launch_without_a_runtime_uses_one_in_the_fixture(self):
        # The timing tools start the Agent this way, in their own directories: their pipe path is not within the
        # driver's budget, so this test does not hold it to the limit.
        with patch.object(live, "PIPE_BYTES", 4096):
            self.check_launch(None)
