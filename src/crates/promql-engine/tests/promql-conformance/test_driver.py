# SPDX-License-Identifier: GPL-3.0-or-later
"""The driver's in-process path: Toolbox.call and Toolbox.capture, Verdict, Run, run_group and the group table."""
import ast
import gc
import os
from pathlib import Path
import shutil
import tempfile
import time
import unittest
from unittest.mock import patch
import weakref

import pytest

import build
import compare
import conftest
from conftest import Broken, Missing, Toolbox
import layout
import query
from reference_json import MissingTestdata
import test_conformance
from test_conformance import BY_NAME, GROUPS, Group, Run, check_table, family, kernel, run_group
from verdict import Verdict

# Functions of the human tools that no test reaches, by file; only their subprocess calls may run without a time limit.
UNREACHED = {"sre_inventory.py": {"read"}}


class Config:
    def __init__(self, pdb=False, keep=False, **options):
        self.options = {"usepdb": pdb, "--promql-keep": keep} | {"--" + name.replace("_", "-"): value
                                                                for name, value in options.items()}
        self.promql_required = set()

    def getoption(self, name, *default):
        return self.options.get(name, *default) if default else self.options[name]


class Data:
    """Stands for what a check loads; a weak reference shows whether a failure keeps it alive."""


def toolbox_in_scratch(case, keep=False):
    """A toolbox whose run directory is a fresh directory the test removes."""
    toolbox = Toolbox(Config(keep=keep))
    toolbox._scratch = Path(tempfile.mkdtemp(prefix="driver-test-", dir=build.scratch_root()))
    case.addCleanup(shutil.rmtree, toolbox._scratch, True)
    return toolbox


def raising(error):
    def function(*_):
        raise error

    return function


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
        failure = pytest.fail.Exception("a recorded failure")
        with self.assertRaises(pytest.fail.Exception) as raised:
            Toolbox(Config()).call(raising(failure))
        self.assertIs(raised.exception, failure)

    def test_harness_code_cannot_skip_or_xfail_a_test(self):
        # F2: a skip or an expected failure raised inside harness code becomes a plain failure that says so.
        def skip():
            pytest.skip("not today")

        def xfail():
            pytest.xfail("not today")

        for function, attempt in ((skip, "skip the test (pytest.skip)"),
                                  (xfail, "mark the test as an expected failure (pytest.xfail)"),
                                  (raising(unittest.SkipTest("no")), "skip the test (unittest.SkipTest)"),
                                  (raising(SystemExit(0)), "exit the process (SystemExit)"),
                                  (raising(GeneratorExit()), "raise GeneratorExit")):
            with self.subTest(attempt), self.assertRaises(pytest.fail.Exception) as raised:
                Toolbox(Config()).call(function)
            self.assertIs(type(raised.exception), pytest.fail.Exception)
            self.assertTrue(raised.exception.msg.startswith(f"harness code tried to {attempt}, "), raised.exception.msg)

    def test_interrupts_and_exits_pass_through(self):
        # F2: the person or pytest ending the run is not a failure of the check.
        for error in (KeyboardInterrupt(), pytest.exit.Exception("stop")):
            with self.subTest(type(error).__name__), self.assertRaises(type(error)) as raised:
                Toolbox(Config()).call(raising(error))
            self.assertIs(raised.exception, error)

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

    def test_paths_the_run_removes_are_shown_only_when_it_keeps_them(self):
        # F9: an evidence path in a harness fault names a directory the run deletes.
        for keep in (False, True):
            with self.subTest(keep=keep):
                toolbox = toolbox_in_scratch(self, keep=keep)
                evidence = toolbox.run_root() / "group-x" / "task"
                with self.assertRaises(pytest.fail.Exception) as raised:
                    toolbox.call(raising(RuntimeError(f"helper failed; evidence: {evidence}")))
                self.assertEqual(str(evidence) in raised.exception.msg, keep)
                self.assertEqual("keep it with --promql-keep" in raised.exception.msg, not keep)


class CaptureTests(unittest.TestCase):
    def test_a_capture_runs_once_and_its_directory_is_kept(self):
        toolbox, calls = toolbox_in_scratch(self), []
        made = toolbox.scratch("capture-x")
        for _ in range(2):
            self.assertEqual(toolbox.capture("x", lambda: calls.append(1) or str(made)), made)
        self.assertEqual(len(calls), 1)

    def test_a_failed_capture_is_remembered_as_text(self):
        toolbox, calls = toolbox_in_scratch(self), []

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

    def test_a_wrong_result_or_a_skip_is_remembered_as_a_failed_capture(self):
        # F2 and F3: only an existing directory below the run's directory is a capture.
        toolbox = toolbox_in_scratch(self)
        outside = Path(tempfile.mkdtemp(prefix="driver-test-outside-", dir=build.scratch_root()))
        self.addCleanup(shutil.rmtree, outside, True)

        def skip():
            pytest.skip("no capture today")

        for name, produce, said in (("none", lambda: None, "not a directory below"),
                                    ("missing", lambda: toolbox.run_root() / "missing", "not a directory below"),
                                    ("outside", lambda: outside, "not a directory below"),
                                    ("skip", skip, "tried to skip the test")):
            with self.subTest(name):
                calls = []
                for _ in range(2):
                    with self.assertRaises(pytest.fail.Exception) as raised:
                        toolbox.capture(name, lambda: calls.append(1) or produce())
                    self.assertIn(said, raised.exception.msg)
                self.assertEqual(len(calls), 1)

    def test_every_scratch_directory_is_new(self):
        # F3: a capture that runs again after a failure must not meet the first attempt's directory.
        toolbox = toolbox_in_scratch(self)
        first, second = toolbox.scratch("capture-x"), toolbox.scratch("capture-x")
        self.assertNotEqual(first, second)
        self.assertTrue(first.name.startswith("capture-x-") and second.name.startswith("capture-x-"))


class TimeLimitTests(unittest.TestCase):
    def test_a_command_that_runs_too_long_is_stopped(self):
        # F1: build.run is the Go build and test of every capture.
        started = time.monotonic()
        with self.assertRaisesRegex(RuntimeError, r"did not finish in 0.5 seconds: \S*sleep 30"):
            build.run(["sleep", "30"], layout.ROOT, dict(os.environ), timeout=0.5)
        self.assertLess(time.monotonic() - started, 10)

    def test_every_subprocess_call_a_test_can_reach_has_a_timeout(self):
        # F1 and L1: code run in the test process, a human tool's functions included, has no other time limit.
        missing, exempt = [], set()
        for path in layout.python_files():
            tree = ast.parse(path.read_text())
            skipped = set()
            for function in ast.walk(tree):
                if isinstance(function, ast.FunctionDef) and function.name in UNREACHED.get(path.name, ()):
                    exempt.add((path.name, function.name))
                    skipped.update(id(node) for node in ast.walk(function))
            for node in ast.walk(tree):
                if isinstance(node, ast.Call) and id(node) not in skipped:
                    name = ast.unparse(node.func)
                    if ((name.startswith("subprocess.") and name.split(".")[1] in ("run", "call", "check_call",
                                                                                 "check_output"))
                            or name.endswith((".communicate", ".wait"))) and not any(k.arg == "timeout"
                                                                                       for k in node.keywords):
                        missing.append(f"{path.name}:{node.lineno} {name}")
        self.assertEqual(missing, [])
        # Every exemption names a function that exists.
        self.assertEqual(exempt, {(name, function) for name, functions in UNREACHED.items() for function in functions})


class VerdictTests(unittest.TestCase):
    def report(self, semantic, bitwise):
        return {"semantic_pass": semantic, "bitwise_pass": bitwise}

    def test_ids_that_explain_the_report(self):
        self.assertEqual(Verdict.from_report(self.report(True, True), [], [], cases=3),
                         Verdict(cases=3, bits_checked=True))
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

    def test_a_verdict_names_its_cases(self):
        # F4: a check that read nothing must not pass; ids are strings in tuples.
        verdict = Verdict(cases=2, failing=["a"], bits=["b"])
        self.assertEqual((verdict.failing, verdict.bits), (("a",), ("b",)))
        for arguments, error in (({"cases": 0}, ValueError), ({"cases": 1, "failing": ["a", "b"]}, ValueError),
                                 ({"cases": True}, ValueError), ({"cases": 1.0}, ValueError),
                                 ({"cases": 1, "failing": [1]}, TypeError), ({"cases": 1, "bits": [None]}, TypeError)):
            with self.subTest(arguments), self.assertRaises(error):
                Verdict(**arguments)


class EnvironmentTests(unittest.TestCase):
    def test_a_failure_while_locating_go_breaks_only_go(self):
        # F5: the export runs before every test; an exception there must not stop the tests that need no Go.
        toolbox = Toolbox(Config())
        with (patch.dict(os.environ), patch.object(Toolbox, "_find_go", raising(OSError("no lock here"))),
              patch.object(Toolbox, "_find_testdata", lambda self: {"directory": layout.ROOT})):
            toolbox.export_environment()
        found = toolbox.find("go")
        self.assertIsInstance(found, Broken)
        self.assertIn("OSError: no lock here", found.reason)
        self.assertEqual(toolbox.find("testdata"), {"directory": layout.ROOT})


class PlatformTests(unittest.TestCase):
    def test_another_platform_lacks_the_reference_instead_of_breaking(self):
        # The references are amd64 arithmetic: elsewhere the Go input is missing, so its tests skip, or fail when
        # required, with the reason.
        for system, machine in (("linux", "aarch64"), ("darwin", "x86_64"), ("linux", "riscv64")):
            with (self.subTest(system=system, machine=machine), patch.object(conftest.sys, "platform", system),
                  patch.object(conftest.platform, "machine", lambda machine=machine: machine)):
                found = Toolbox(Config())._find_go()
                self.assertIsInstance(found, Missing)
                self.assertIn("made on linux/amd64 only", found.reason)
                for required, outcome in ((set(), pytest.skip.Exception), ({"go"}, pytest.fail.Exception)):
                    toolbox = Toolbox(Config())
                    toolbox.config.promql_required = required
                    toolbox._found["go"] = found
                    with self.assertRaises(outcome) as raised:
                        toolbox.need("go")
                    self.assertIn("made on linux/amd64 only", str(raised.exception.msg))

    def test_a_missing_tool_skips_or_fails_as_its_input_does(self):
        # The C program tests use compilers beyond the one `cc` finds; --promql-require must cover them too.
        for required, outcome in ((set(), pytest.skip.Exception), ({"cc"}, pytest.fail.Exception)):
            toolbox = Toolbox(Config())
            toolbox.config.promql_required = required
            with (self.subTest(required=required), patch.object(conftest.shutil, "which", lambda name: None),
                  self.assertRaises(outcome) as raised):
                toolbox.need_tool("clang++", "cc")
            self.assertEqual(str(raised.exception.msg), "cc: clang++ is not installed")
        with patch.object(conftest.shutil, "which", lambda name: "/usr/bin/" + name):
            self.assertIsNone(Toolbox(Config()).need_tool("clang++", "cc"))

    def test_linux_amd64_goes_on_to_look_for_go(self):
        with (patch.object(conftest.sys, "platform", "linux"),
              patch.object(conftest.platform, "machine", lambda: "x86_64"),
              patch.object(conftest.shutil, "which", lambda name: None)):
            self.assertEqual(Toolbox(Config())._find_go().reason, "go is not installed")


class RunTests(unittest.TestCase):
    def test_a_check_reads_only_what_its_group_declares(self):
        group = Group("x", check=lambda run: None, uses=("histogram",), needs=("helpers",), cases=None)
        run = Run(Toolbox(Config()), group, None, "group-x")
        for read in (lambda: run.modcache, lambda: run.upstream, lambda: run.oracle, lambda: run.page,
                     lambda: run.captured(), lambda: run.captured("classic")):
            with self.subTest(read), self.assertRaises(LookupError):
                read()


class RunGroupTests(unittest.TestCase):
    def run_group(self, group, keep=False):
        properties = []
        run_group(toolbox_in_scratch(self, keep=keep), group, None, properties)
        return properties

    def test_the_counts_of_a_check_go_to_the_test_properties(self):
        # F7: parity between runs is read from the JUnit file.
        verdict = Verdict(cases=3, bits=("b",))
        properties = self.run_group(Group("x", check=lambda run: verdict, needs=(), cases=3))
        self.assertEqual(properties, [("cases", 3), ("failing", 0), ("bit_differences", 1)])

    def test_a_changed_case_count_fails(self):
        # I2: a generator that produces fewer cases must not pass with less.
        with self.assertRaises(pytest.fail.Exception) as raised:
            self.run_group(Group("x", check=lambda run: Verdict(cases=3), needs=(), cases=4))
        self.assertTrue(raised.exception.msg.startswith("x: expected 4 cases, compared 3\n"), raised.exception.msg)
        self.assertIn("-k 'test_group[x]' --promql-keep", raised.exception.msg)
        with self.assertRaises(pytest.fail.Exception) as raised:
            self.run_group(Group("x", check=lambda run: Verdict(cases=1), needs=(), cases=2, unit="files"))
        self.assertTrue(raised.exception.msg.startswith("x: expected 2 files, compared 1\n"), raised.exception.msg)
        self.run_group(Group("x", check=lambda run: Verdict(cases=3), needs=(), cases=None))

    def test_a_strict_group_needs_a_check_that_compared_bits(self):
        # F8: a Verdict built by hand has no bits even where there were bit differences.
        with self.assertRaises(pytest.fail.Exception) as raised:
            self.run_group(Group("x", check=lambda run: Verdict(cases=1), strict_bits=True, needs=(), cases=1))
        self.assertIn("did not compare bit patterns", raised.exception.msg)
        report = {"semantic_pass": True, "bitwise_pass": True}
        self.run_group(Group("x", check=lambda run: Verdict.from_report(report, [], [], cases=1), strict_bits=True,
                             needs=(), cases=1))

    def test_every_failure_says_how_to_run_it_again(self):
        # F9: a harness fault carries the same rerun line as a failed check.
        failed = Verdict(cases=1, failing=("a",))
        for check in (raising(RuntimeError("helper crashed")), lambda run: None, lambda run: failed):
            with self.subTest(check), self.assertRaises(pytest.fail.Exception) as raised:
                self.run_group(Group("x", check=check, needs=(), cases=1))
            self.assertIn("-k 'test_group[x]' --promql-keep", raised.exception.msg)

    def test_a_failing_id_with_a_bit_difference_counts_once(self):
        # "12 of 6 cases fail": an id with a semantic failure and a bit difference was listed twice.
        report = {"semantic_pass": False, "bitwise_pass": False}
        verdict = Verdict.from_report(report, ["a", "b"], ["a", "c"], cases=3)
        with self.assertRaises(pytest.fail.Exception) as raised:
            self.run_group(Group("x", check=lambda run: verdict, strict_bits=True, needs=(), cases=3))
        self.assertTrue(raised.exception.msg.startswith("x: 3 of 3 cases fail: a, b, c\n"), raised.exception.msg)

    def test_a_rerun_hint_repeats_the_options_that_change_the_run(self):
        # Following the hint must reproduce the failure: without --promql-helpers it would test other programs.
        # A relative path becomes absolute: the hint is run from the crate directory, this run maybe not.
        config = Config(promql_helpers="/my helpers", promql_library="lib.a", promql_link_libraries="-lm -ldl",
                        promql_scratch="/s", promql_pages="17")
        library = f"--promql-library={Path('lib.a').resolve()}"
        self.assertEqual(conftest.rerun_options(config),
                         ["--promql-helpers='/my helpers'", library,
                          "--promql-link-libraries='-lm -ldl'", "--promql-scratch=/s"])
        self.assertEqual(conftest.rerun_options(Config()), [])
        toolbox = toolbox_in_scratch(self)
        toolbox.config = config
        paged = "-k 'test_group_by_page_size[page17-x]' --promql-pages 17"
        for page_size, test in ((None, "-k 'test_group[x]'"), (17, paged)):
            with self.subTest(page_size=page_size), self.assertRaises(pytest.fail.Exception) as raised:
                run_group(toolbox, Group("x", check=lambda run: Verdict(cases=1, failing=("a",)), needs=(),
                                         cases=1), None, [], page_size)
            self.assertIn(f"{test} --promql-helpers='/my helpers' {library} "
                          "--promql-link-libraries='-lm -ldl' --promql-scratch=/s --promql-keep",
                          raised.exception.msg)

    def test_a_failed_check_shows_its_evidence_only_when_the_run_keeps_it(self):
        # F9
        for keep in (False, True):
            with self.subTest(keep=keep):
                toolbox = toolbox_in_scratch(self, keep=keep)
                evidence = toolbox.scratch("group-x")
                group = Group("x", check=lambda run: Verdict(cases=1, failing=("a",), evidence=evidence), needs=(),
                              cases=1)
                with self.assertRaises(pytest.fail.Exception) as raised:
                    run_group(toolbox, group, None, [])
                self.assertEqual(str(evidence) in raised.exception.msg, keep)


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


class TableTests(unittest.TestCase):
    def test_a_group_name_survives_the_parallel_plugin(self):
        # pytest-xdist drops a group whose name holds "]" (its id parsing): bracketed rows then ran in every worker.
        self.assertEqual(conftest.together("matrix_reader[float]").args, ("matrix_reader(float)",))
        parameters = test_conformance.case_list_parameters([17]) + [
            parameter for test in (test_conformance.test_group, test_conformance.test_group_by_page_size)
            for mark in test.pytestmark if mark.name == "parametrize" for parameter in mark.args[1]]
        self.assertGreater(len(parameters), len(test_conformance.case_lists.ROWS))
        for parameter in parameters:
            for group in parameter.marks:
                with self.subTest(id=parameter.id):
                    self.assertNotRegex(group.args[0], r"[\]@]")

    def test_a_row_runs_only_at_its_own_page_sizes(self):
        def ids(pages):
            return {parameter.id for parameter in test_conformance.case_list_parameters(pages)}

        self.assertIn("page17-generated", ids([1, 17]))
        self.assertNotIn("page1-generated", ids([1, 17]))
        self.assertLessEqual({"page1-frame", "page17-frame"}, ids([1, 17]))

    def test_a_group_uses_captures_of_one_family(self):
        # F9: a family is what a parallel run keeps in one worker.
        def nothing(run):
            return None

        groups = [Group("a", check=nothing, capture=nothing, cases=1), Group("b", check=nothing, capture=nothing, cases=1),
                  Group("c", check=nothing, uses=("a", "b"), cases=1)]
        with self.assertRaisesRegex(AssertionError, "several families"):
            check_table(groups)
        check_table(groups[:2] + [Group("c", check=nothing, uses=("a",), cases=1)])

    def test_rows_made_in_a_loop_must_bind_their_values_early(self):
        # F9: every lambda of the first table reads the loop's last name.
        late = [Group(name, check=lambda run: name, cases=1) for name in ("a", "b")]
        with self.assertRaisesRegex(AssertionError, "share a variable"):
            check_table(late)
        check_table([Group(name, check=lambda run, name=name: name, cases=1) for name in ("a", "b")])
        check_table([kernel(name, "producer", cases=1) for name in ("a", "b")])

    def test_kernel_passes_its_helper_source_and_other_fields(self):
        # F9
        class Module:
            def check(self, capture, helper, *, output):
                return (capture, helper, output)

            def capture(self, source, *, output):
                return (source, output)

        class FakeRun:
            output = "out"

            def captured(self):
                return "captured"

            def helper(self, name):
                return f"helper:{name}"

        group = kernel("x", "y", helper="frontend", source=lambda run: "histogram capture", uses=("histogram",),
                       strict_bits=True, cases=1)
        self.assertEqual((group.uses, group.strict_bits, group.needs),
                         (("histogram",), True, test_conformance.REFERENCES))
        with patch.object(test_conformance, "module", lambda name: Module()):
            self.assertEqual(group.check(FakeRun()), ("captured", "helper:frontend", "out"))
            self.assertEqual(group.capture(FakeRun()), ("histogram capture", "out"))
