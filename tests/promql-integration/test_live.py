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

    def test_launch_uses_private_runtime_after_filtering_inherited_settings(self):
        run = self.toolbox.scratch("live-launch")
        captured = {}

        def record_launch(command, **options):
            captured.update(options)
            raise LaunchRecorded

        inherited = {"NETDATA_RUN_DIR": "/inherited-fixture-run",
                     "NETDATA_PIPENAME": "/inherited-fixture.pipe", "NETDATA_OTHER_FIXTURE": "unused"}
        with patch.dict(os.environ, inherited), patch.object(live.subprocess, "Popen", record_launch):
            with self.assertRaises(LaunchRecorded):
                live.qualify(run / "unused-netdata", "array", run)

        environment = captured["env"]
        self.assertEqual({key for key in environment if key.startswith("NETDATA_")},
                         {"NETDATA_RUN_DIR", "NETDATA_PIPENAME"})
        fixture = Path(captured["cwd"])
        runtime = Path(environment["NETDATA_RUN_DIR"]).resolve(strict=True)
        pipe = Path(environment["NETDATA_PIPENAME"])
        self.assertEqual(runtime.parent, fixture)
        self.assertEqual(runtime.stat().st_uid, os.getuid())
        self.assertEqual(runtime.stat().st_mode & 0o077, 0)
        self.assertEqual(pipe.parent.resolve(strict=True), runtime)
        self.assertEqual(environment["PROMQL_FIXTURE_ROOT"], str(fixture))
        self.assertEqual(environment["DO_NOT_TRACK"], "1")
        self.assertLess(len(os.fsencode(pipe)), 104)

