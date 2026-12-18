# SPDX-License-Identifier: GPL-3.0-or-later
"""The driver's in-process path: Toolbox.call and Toolbox.capture, Verdict, Run and the families of the groups."""
import gc
from pathlib import Path
import unittest
import weakref

import pytest

import compare
from conftest import ScriptFailed, Toolbox
import query
from reference_json import MissingTestdata
import test_conformance
from test_conformance import BY_NAME, GROUPS, Group, Run, family
from verdict import Verdict


class Config:
    def __init__(self, pdb=False):
        self.options = {"usepdb": pdb, "--promql-keep": False}

    def getoption(self, name):
        return self.options[name]


class Data:
    """Stands for what a check loads; a weak reference shows whether a failure keeps it alive."""


class CallTests(unittest.TestCase):
    def test_returns_the_value(self):
        self.assertEqual(Toolbox(Config()).call(lambda: 7), 7)

    def test_every_exception_fails_the_test_without_keeping_the_call_alive(self):
        for make in (lambda: ValueError("bad value"), lambda: SystemExit(0), lambda: SystemExit("stopped"),
                     lambda: unittest.SkipTest("skipped"), lambda: MissingTestdata("no test data")):
            with self.subTest(make().__class__.__name__):
                held = []

                def fail():
                    data = Data()
                    held.append(weakref.ref(data))
                    raise make()

                with self.assertRaises(pytest.fail.Exception) as raised:
                    Toolbox(Config()).call(fail)
                gc.collect()
                self.assertIsNone(held[0](), "the failure keeps the failed call's data alive")
                self.assertIsNone(raised.exception.__context__)
                self.assertIsNone(raised.exception.__cause__)
                self.assertIn(make().__class__.__name__, raised.exception.msg.splitlines()[-1])

    def test_a_test_failure_passes_through(self):
        failure = ScriptFailed("a script failed")

        def fail():
            raise failure

        with self.assertRaises(ScriptFailed) as raised:
            Toolbox(Config()).call(fail)
        self.assertIs(raised.exception, failure)

    def test_pdb_gets_the_original_exception(self):
        with self.assertRaises(KeyError):
            Toolbox(Config(pdb=True)).call(lambda: {}["missing"])

    def test_the_decoding_caches_are_emptied(self):
        def fill(fail):
            compare.bits("3ff0000000000000")
            compare.byte_value("YQ==")
            query.byte_base64("61")
            if fail:
                raise ValueError("after filling the caches")

        for fail in (False, True):
            with self.subTest(fail=fail):
                try:
                    Toolbox(Config()).call(lambda: fill(fail))
                except pytest.fail.Exception:
                    self.assertTrue(fail)
                for cache in (compare._bits, compare._byte_value, query._byte_base64):
                    self.assertEqual(cache.cache_info().currsize, 0)


class CaptureTests(unittest.TestCase):
    def test_a_capture_runs_once_and_its_directory_is_kept(self):
        toolbox, calls = Toolbox(Config()), []
        for _ in range(2):
            self.assertEqual(toolbox.capture("x", lambda: calls.append(1) or "/tmp"), Path("/tmp"))
        self.assertEqual(len(calls), 1)

    def test_a_failed_capture_is_remembered_as_text(self):
        toolbox, calls = Toolbox(Config()), []

        def produce():
            calls.append(1)
            raise RuntimeError("the capture broke")

        messages = []
        for _ in range(2):
            with self.assertRaises(pytest.fail.Exception) as raised:
                toolbox.capture("x", produce)
            messages.append(raised.exception.msg)
        self.assertEqual(len(calls), 1)
        self.assertEqual(messages[0], messages[1])
        self.assertTrue(messages[0].startswith("the capture for x failed: "))
        self.assertTrue(messages[0].endswith("RuntimeError: the capture broke"))
        self.assertIsInstance(toolbox._captures["x"], str)


class VerdictTests(unittest.TestCase):
    def report(self, semantic, bitwise):
        return {"semantic_pass": semantic, "bitwise_pass": bitwise}

    def test_ids_that_explain_the_report(self):
        self.assertEqual(Verdict.from_report(self.report(True, True), [], [], cases=3), Verdict(cases=3))
        verdict = Verdict.from_report(self.report(True, False), [], ["b", "b"], cases=3)
        self.assertEqual((verdict.failing, verdict.bits), ((), ("b",)))
        verdict = Verdict.from_report(self.report(False, False), ["a", "a", "c"], [], cases=3)
        self.assertEqual(verdict.failing, ("a", "c"))

    def test_ids_that_do_not_explain_the_report_are_refused(self):
        for report, ids, bits in ((self.report(False, False), [], []), (self.report(True, True), ["a"], []),
                                  (self.report(True, False), [], []), (self.report(True, True), [], ["b"]),
                                  (self.report(False, True), ["a"], [])):
            with self.subTest(report=report, ids=ids, bits=bits), self.assertRaises(ValueError):
                Verdict.from_report(report, ids, bits, cases=1)


class RunTests(unittest.TestCase):
    def test_a_check_reads_only_what_its_group_declares(self):
        group = Group("x", check=lambda run: None, uses=("histogram",), needs=("helpers",))
        run = Run(Toolbox(Config()), group, None, "group-x")
        for read in (lambda: run.modcache, lambda: run.upstream, lambda: run.oracle, lambda: run.page,
                     lambda: run.captured(), lambda: run.captured("classic")):
            with self.subTest(read), self.assertRaises(LookupError):
                read()


class FamilyTests(unittest.TestCase):
    def test_groups_that_share_a_capture_share_a_family(self):
        expected = {"upstream_lexer": "upstream_evaluation", "upstream_parser": "upstream_evaluation",
                    "numerical": "histogram", "numerical_bits": "histogram", "generated_histogram_bounds": "histogram",
                    "classic_mutation": "classic", "classic_replay": "classic"}
        self.assertEqual({group.name: family(group) for group in GROUPS},
                         {group.name: expected.get(group.name, group.name) for group in GROUPS})

    def test_case_rows_with_inputs_follow_their_input(self):
        rows = {row.name: family(BY_NAME[row.inputs[0]]) for row in test_conformance.case_lists.ROWS if row.inputs}
        self.assertEqual(rows, {"limit": "ratio_sampler", "default_profile": "upstream_evaluation"})
