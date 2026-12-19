# SPDX-License-Identifier: GPL-3.0-or-later
"""The driver's rules, with fakes and no Agent: inputs, the Agent build check, the command pipe length, scratch
removal and --promql-keep, rerun hints, and the order of the storage phases."""
import os
from pathlib import Path
import shutil
import unittest
from unittest.mock import patch

import pytest

import conftest
from conftest import Broken, Missing, Toolbox
import journal_lookup
import live
import places
import storage

GUARD = "echo 'PromQL fixture requires a private owned directory and explicit configuration.' >&2; exit 1"


class Config:
    def __init__(self, pdb=False, keep=False, **options):
        self.options = {"usepdb": pdb, "--promql-keep": keep, "--promql-agent": None, "--promql-helpers": None,
                        "--promql-emulator": None, "--promql-scratch": None, "--promql-require": "",
                        "--promql-codecs": "array,gorilla"}
        self.options |= {"--" + name.replace("_", "-"): value for name, value in options.items()}
        self.promql_required = set()

    def getoption(self, name, *default):
        return self.options.get(name, *default) if default else self.options[name]


class Node:
    """Stands for a collected test: its file and its node id."""

    def __init__(self, path, nodeid):
        self.path, self.nodeid = Path(path), nodeid


class DriverTest(unittest.TestCase):
    @pytest.fixture(autouse=True)
    def _scratch(self, toolbox):
        # Every fake toolbox keeps its runs in a directory of the real run, which removes it.
        self.root = toolbox.scratch("driver-test")

    def toolbox(self, keep=False, **options):
        return Toolbox(Config(keep=keep, promql_scratch=str(self.root), **options))

    def program(self, name, body, mode=0o755):
        path = self.root / name
        path.write_text("#!/bin/sh\n" + body + "\n")
        path.chmod(mode)
        return path


class InputTests(DriverTest):
    def test_a_missing_input_skips_or_fails_when_required(self):
        for required, outcome in ((set(), pytest.skip.Exception), ({"agent"}, pytest.fail.Exception)):
            with self.subTest(required=required):
                toolbox = self.toolbox()
                toolbox.config.promql_required = required
                with self.assertRaises(outcome) as raised:
                    toolbox.need("agent")
                self.assertIn("agent: no Agent binary: give --promql-agent PATH", str(raised.exception.msg))

    def test_a_broken_input_fails_even_when_not_required(self):
        toolbox = self.toolbox(promql_agent=str(self.root / "absent"))
        with self.assertRaises(pytest.fail.Exception) as raised:
            toolbox.need("agent")
        self.assertIn("is not an executable file", str(raised.exception.msg))

    def test_a_missing_compiler_skips_or_fails_when_required(self):
        for required, outcome in ((set(), pytest.skip.Exception), ({"cc"}, pytest.fail.Exception)):
            toolbox = self.toolbox()
            toolbox.config.promql_required = required
            with (self.subTest(required=required), patch.dict(os.environ, {"CC": "no-such-cc --flag"}),
                  self.assertRaises(outcome) as raised):
                toolbox.need("cc")
            self.assertEqual(str(raised.exception.msg), "cc: no C compiler: no-such-cc is not installed (set CC)")

    def test_helpers_are_found_where_given_or_in_the_dev_build_and_never_built(self):
        empty = self.root / "empty"
        empty.mkdir()
        self.assertIsInstance(self.toolbox(promql_helpers=str(empty)).find("helpers"), Broken)
        with patch.object(places, "DEV_HELPERS", empty):
            found = self.toolbox().find("helpers")
            self.assertIsInstance(found, Missing)
            self.assertIn("cargo build --locked --features fixtures,qualification --bins", found.reason)
            program = self.program(conftest.HELPER, "exit 0")
            shutil.move(program, empty / conftest.HELPER)
            self.assertEqual(self.toolbox().find("helpers"), {"query": empty / conftest.HELPER})

    def test_require_and_codecs_are_checked(self):
        for options, accepted in (({"promql_require": "all"}, True), ({"promql_require": "agent,go"}, False),
                                  ({"promql_codecs": "gorilla"}, True), ({"promql_codecs": "array,array"}, False),
                                  ({"promql_codecs": "raw"}, False), ({"promql_codecs": ""}, False)):
            config = Config(**options)
            with self.subTest(options):
                if accepted:
                    conftest.pytest_configure(config)
                else:
                    with self.assertRaises(pytest.UsageError):
                        conftest.pytest_configure(config)
        config = Config(promql_require="all", promql_codecs="gorilla")
        conftest.pytest_configure(config)
        self.assertEqual((config.promql_required, config.promql_codecs), (set(conftest.INPUTS), ["gorilla"]))


class AgentBuildTests(DriverTest):
    def find(self, body, mode=0o755):
        toolbox = self.toolbox(promql_agent=str(self.program("netdata", body, mode)))
        with patch.dict(os.environ, {"PROMQL_FIXTURE_ROOT": "/inherited", "NETDATA_RUN_DIR": "/inherited"}):
            return toolbox.find("agent")

    def test_a_build_with_the_fixture_entries_is_accepted(self):
        # The probe runs without the fixture's variables, so a suitable build stops at its directory guard.
        found = self.find('[ -n "$PROMQL_FIXTURE_ROOT$NETDATA_RUN_DIR" ] && exit 3; ' + GUARD)
        self.assertEqual(found, {"binary": self.root / "netdata"})

    def test_a_wrong_build_is_broken_with_the_reason(self):
        for body, reason in (
                ("echo \"Unknown -W parameter 'promql-http-fixture'\" >&2; exit 1",
                 "is not a build for these checks: it does not know -W promql-http-fixture"),
                ("echo 'The unit tests are not available, this agent was built with ENABLE_UNITTESTS turned off.' "
                 ">&2; exit 1", "is built with ENABLE_UNITTESTS off"),
                ("echo started; exit 0", "answered with exit 0, not with the fixture's directory guard"),
                ("exec sleep 120", "did not answer")):
            with self.subTest(reason), patch.object(conftest.subprocess, "run", self.quick(conftest.subprocess.run)):
                found = self.find(body)
                self.assertIsInstance(found, Broken)
                self.assertIn(reason, found.reason)
        found = self.find(GUARD, mode=0o644)
        self.assertIsInstance(found, Broken)
        self.assertIn("is not an executable file", found.reason)

    @staticmethod
    def quick(run):
        """subprocess.run with a short time limit, for the build that never answers."""
        return lambda *arguments, **options: run(*arguments, **(options | {"timeout": 2}))


class PipeLengthTests(DriverTest):
    def test_a_deep_directory_fails_before_the_agent_starts(self):
        deep = self.root / ("d" * 60)
        deep.mkdir(mode=0o700)
        deep = deep.resolve()

        def start(*arguments, **options):
            raise AssertionError("the Agent started")

        with patch.object(live.subprocess, "Popen", start), self.assertRaises(RuntimeError) as raised:
            live.qualify(self.root / "netdata", "array", deep)
        message = str(raised.exception)
        self.assertIn(f"must stay under {live.PIPE_BYTES} bytes", message)
        self.assertIn("--promql-scratch", message)


class ScratchTests(DriverTest):
    def test_a_run_removes_its_directory_unless_it_keeps_it(self):
        for keep in (False, True):
            with self.subTest(keep=keep):
                toolbox = self.toolbox(keep=keep)
                first, second = toolbox.scratch("live"), toolbox.scratch("live")
                self.assertNotEqual(first, second)
                self.assertEqual((first.parent, second.parent), (toolbox.run_root(), toolbox.run_root()))
                self.assertEqual(toolbox.run_root().parent, self.root.resolve())
                self.assertEqual(first.stat().st_mode & 0o777, 0o700)
                toolbox.close()
                self.assertEqual(toolbox.run_root().exists(), keep)

    def test_the_default_scratch_root_is_made_when_missing(self):
        absent = self.root / "repository" / ".tmp"
        with patch.object(places, "SCRATCH", absent):
            toolbox = Toolbox(Config())
            self.assertEqual(toolbox.run_root().parent, absent)
            toolbox.close()
        self.assertEqual(list(absent.iterdir()), [])

    def test_paths_the_run_removes_are_shown_only_when_it_keeps_them(self):
        for keep in (False, True):
            with self.subTest(keep=keep):
                toolbox = self.toolbox(keep=keep)
                evidence = toolbox.scratch("live")
                node = Node(places.ROOT / "test_agent.py", "test_agent.py::test_live[array]")
                with self.assertRaises(pytest.fail.Exception) as raised:
                    toolbox.check(node, self.raising(RuntimeError(f"failed; retained logs in {evidence}/array")),
                                  evidence=evidence)
                message = raised.exception.msg
                self.assertEqual(str(evidence) in message, keep)
                self.assertEqual("keep it with --promql-keep" in message, not keep)
                self.assertEqual(f"evidence: {evidence}" in message, keep)

    @staticmethod
    def raising(error):
        def function():
            raise error

        return function


class RerunTests(DriverTest):
    def test_the_hint_repeats_the_options_that_change_the_run_with_absolute_paths(self):
        toolbox = self.toolbox(promql_agent="build/netdata", promql_helpers="/my helpers",
                               promql_emulator="qemu-aarch64 -L /x")
        node = Node(places.ROOT / "test_agent.py", "test_agent.py::test_storage[array-read]")
        with patch.dict(os.environ, {"CC": "gcc -m32"}):
            hint = toolbox.rerun_hint(node)
        self.assertEqual(hint, "Run it again keeping the evidence: CC='gcc -m32' python3 -m pytest "
                               f"'{places.ROOT}/test_agent.py::test_storage[array-read]' "
                               f"--promql-agent={Path('build/netdata').resolve()} --promql-helpers='/my helpers' "
                               f"--promql-emulator='qemu-aarch64 -L /x' --promql-scratch={self.root} --promql-keep")
        with patch.dict(os.environ), self.assertRaises(pytest.fail.Exception) as raised:
            os.environ.pop("CC", None)
            toolbox.check(node, ScratchTests.raising(RuntimeError("array/read failed")))
        self.assertTrue(raised.exception.msg.splitlines()[-1].startswith(
            f"Run it again keeping the evidence: python3 -m pytest '{places.ROOT}/test_agent.py::"))

    def test_check_code_cannot_skip_or_exit(self):
        def skip():
            pytest.skip("not today")

        for function, attempt in ((skip, "skip the test (pytest.skip)"),
                                  (ScratchTests.raising(SystemExit(1)), "exit the process (SystemExit)")):
            with self.subTest(attempt), self.assertRaises(pytest.fail.Exception) as raised:
                self.toolbox().call(function)
            self.assertIs(type(raised.exception), pytest.fail.Exception)
            self.assertTrue(raised.exception.msg.startswith(f"check code tried to {attempt}, "))


class StorageOrderTests(unittest.TestCase):
    def phases(self, failing=()):
        """A Storage whose phases only record that they ran, and fail when named in `failing`."""
        phases = storage.Storage.__new__(storage.Storage)
        phases.codec, phases.passed, phases.ran = "array", {}, []

        def run(phase):
            phases.passed[phase] = False
            phases.ran.append(phase)
            if phase in failing:
                raise RuntimeError(f"array/{phase} failed")
            phases.passed[phase] = True

        phases._phase = run
        return phases

    def test_each_phase_runs_once_and_after_the_phases_it_needs(self):
        phases = self.phases()
        phases.run("census")
        for phase in storage.PHASES:
            if phase not in phases.passed:
                phases.run(phase)
        self.assertEqual(phases.ran, ["write", "read", "census", "append", "journal-order"])
        with self.assertRaisesRegex(RuntimeError, "already ran"):
            phases.run("read")

    def test_a_failed_phase_fails_the_later_ones_that_need_it(self):
        phases = self.phases(failing={"read"})
        phases.run("write")
        with self.assertRaisesRegex(RuntimeError, "array/read failed"):
            phases.run("read")
        for later in ("census", "append"):
            with self.assertRaisesRegex(RuntimeError, rf"array/{later} did not run: the read phase it needs failed "
                                                      r"\(test_storage\[array-read\]\)"):
                phases.run(later)
        phases.run("journal-order")
        self.assertEqual(phases.ran, ["write", "read", "journal-order"])

    def test_a_phase_run_first_for_a_later_one_names_itself(self):
        phases = self.phases(failing={"write"})
        with self.assertRaisesRegex(RuntimeError, "array/append did not run: the write phase it needs ran first and "
                                                  "failed") as raised:
            phases.run("append")
        self.assertEqual(str(raised.exception.__cause__), "array/write failed")


class ExtractionTests(unittest.TestCase):
    SOURCE = """static bool helper(int x);
static bool first(int x) {
    return helper(x) && second_level(x);
}
static inline bool helper(int x) { return x > 0; }
static struct page *second_level(int x) {
    return NULL;
}
"""

    def test_a_call_to_a_static_function_left_out_of_the_extraction_names_it(self):
        extracted = self.SOURCE[self.SOURCE.index("static bool first("):self.SOURCE.index("static inline bool")]
        with self.assertRaises(RuntimeError) as raised:
            journal_lookup.unextracted_calls(extracted, self.SOURCE, "demand.c")
        self.assertEqual(str(raised.exception), "the code extracted from demand.c calls static functions of it that "
                                                "the extraction does not copy: helper, second_level; add them to the "
                                                "extraction list")

    def test_a_function_the_shims_or_the_fixture_define_counts_as_copied(self):
        extracted = self.SOURCE[self.SOURCE.index("static bool first("):]
        with self.assertRaisesRegex(RuntimeError, r"does not copy: helper;"):
            journal_lookup.unextracted_calls(extracted.replace("static inline bool helper", "bool helper"),
                                             self.SOURCE, "demand.c")
        journal_lookup.unextracted_calls(extracted, self.SOURCE, "demand.c")
        journal_lookup.unextracted_calls(self.SOURCE[self.SOURCE.index("static bool first("):
                                                     self.SOURCE.index("static inline bool")],
                                         self.SOURCE, "demand.c",
                                         "static bool helper(int x) { return x; }\n"
                                         "static struct page *second_level(int x) { return 0; }\n")
