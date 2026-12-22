# SPDX-License-Identifier: GPL-3.0-or-later
"""The case table: its shape adapters, its id rule, its record of known differences and its verdict."""
import base64
import dataclasses
import json
import shutil
import struct
import sys
import tempfile
import unittest
from unittest.mock import patch

import case_lists
from build import directory, scratch_root
from query import dataset_hex, request_hex

DATASET = {"schema_version": 1, "series": []}


def request(ident, query="m"):
    return {"id": ident, "query": query, "profile": "server-default", "mode": "instant", "time_ms": 0}


class AdaptTests(unittest.TestCase):
    def test_every_producer_shape_becomes_request_dataset_faults(self):
        faults = {"m": {"set_error": "boom"}}
        want = [{"request": request("a"), "dataset": DATASET, "faults": {}}]
        self.assertEqual(case_lists.adapt([{"request": request("a"), "dataset": DATASET, "shape": "x"}]), want)
        self.assertEqual(case_lists.adapt([{"requests": [request("a")], "dataset": DATASET}]), want)
        self.assertEqual(case_lists.adapt((DATASET, [request("a")], {"expected": 1})), want)
        self.assertEqual(case_lists.adapt(case for case in [{"request": request("a"), "dataset": DATASET}]), want)
        self.assertEqual(case_lists.adapt([{"request": request("a"), "dataset": DATASET, "faults": faults}]),
                         [want[0] | {"faults": faults}])
        packets = [{"op": "dataset", "dataset_id": "d", "page_size": 17, "dataset": dataset_hex(DATASET)},
                   request_hex(request("a"), "d")]
        from_packet = {key: value for key, value in request("a").items() if key != "query"} | {"query_bytes": "bQ=="}
        self.assertEqual(case_lists.adapt((packets, {"counts": 1})),
                         [{"request": from_packet, "dataset": DATASET, "faults": {}}])

    def test_values_that_are_not_case_lists_are_refused(self):
        for value in ({"a": 1}, [1], [{"labels": []}], (1, 2)):
            with self.subTest(value=value), self.assertRaises(TypeError):
                case_lists.adapt(value)


class CaseRuleTests(unittest.TestCase):
    def row(self, *values):
        module = type("producers", (), {f"p{i}": staticmethod(lambda v=v: v) for i, v in enumerate(values)})
        row = case_lists.Row("test", "test_module", tuple(f"p{i}" for i in range(len(values))), cases=None)
        return row, patch("case_lists.import_module", return_value=module)

    def test_a_repeated_identical_case_is_kept_once_and_shares_its_dataset(self):
        row, mocked = self.row([{"request": request("a"), "dataset": DATASET}],
                               [{"request": request("a"), "dataset": DATASET},
                                {"request": request("b"), "dataset": DATASET}])
        with mocked:
            cases = case_lists.cases(row, {})
        self.assertEqual([case["request"]["id"] for case in cases], ["a", "b"])
        self.assertIs(cases[0]["dataset"], cases[1]["dataset"])

    def test_equal_datasets_of_different_cases_share_one_copy(self):
        row, mocked = self.row([{"request": request("a"), "dataset": DATASET},
                                {"request": request("b"), "dataset": dict(DATASET)}])
        with mocked:
            cases = case_lists.cases(row, {})
        self.assertIs(cases[0]["dataset"], cases[1]["dataset"])

    def test_one_id_for_two_different_cases_is_refused(self):
        row, mocked = self.row([{"request": request("a"), "dataset": DATASET}],
                               [{"request": request("a", "n"), "dataset": DATASET}])
        with mocked, self.assertRaisesRegex(ValueError, "names two different cases"):
            case_lists.cases(row, {})


class HelperPacketTests(unittest.TestCase):
    def test_equal_datasets_are_sent_once_and_requests_keep_their_order_within_one(self):
        other = {"schema_version": 1, "series": [{"labels": [], "points": []}]}
        rows = [{"request": request(ident), "dataset": dataset, "faults": {}}
                for ident, dataset in (("a", DATASET), ("b", other), ("c", dict(DATASET)), ("d", other))]
        groups, packets = case_lists.helper_packets(rows, 17)
        self.assertEqual([(group["id"], [r["id"] for r in group["requests"]]) for group in groups],
                         [("dataset-0", ["a", "c"]), ("dataset-1", ["b", "d"])])
        self.assertEqual([packet.get("id", packet.get("op")) for packet in packets],
                         ["dataset", "a", "c", "dataset", "b", "d"])


# A helper program that answers every packet, but dies on the request "bad" and on a dataset with the id it is given.
DYING_HELPER = """#!{python}
import json, os, signal, sys
for line in sys.stdin:
    packet = json.loads(line)
    key = "dataset_id" if packet.get("op") == "dataset" else "id"
    if packet[key] in ("bad", {dies_on!r}):
        sys.exit("thread panicked at x.rs:1:2:\\nbound")
    if packet[key] == "killed":
        print('{{"id": "kil', end="", flush=True)
        os.kill(os.getpid(), signal.SIGKILL)
    print(json.dumps({{key: packet[key]}}), flush=True)
"""


class RunHelperTests(unittest.TestCase):
    def run_helper(self, idents, dies_on=None):
        task = directory(tempfile.mkdtemp(prefix="dying-helper-", dir=scratch_root()))
        self.addCleanup(shutil.rmtree, task, True)
        program = task / "helper"
        program.write_text(DYING_HELPER.format(python=sys.executable, dies_on=dies_on))
        program.chmod(0o755)
        rows = [{"request": request(ident), "dataset": {"schema_version": 1, "series": [number]}, "faults": {}}
                for number, group in enumerate(idents) for ident in group]
        with patch("case_lists.dataset_hex", side_effect=lambda dataset: dataset):
            return case_lists.run_helper(program, rows, 17, task)

    def test_a_case_that_stops_the_helper_fails_alone(self):
        stopped = {"id": "bad", "stopped": "thread panicked at x.rs:1:2:\nbound"}
        for idents in ([["a", "bad", "b"], ["c"]], [["bad", "a"]], [["a"], ["b", "bad"]], [["a", "bad"], ["b"]]):
            with self.subTest(idents=idents):
                self.assertEqual(self.run_helper(idents),
                                 [stopped if ident == "bad" else {"id": ident} for group in idents for ident in group])

    def test_a_helper_that_a_signal_ends_loses_its_unfinished_line(self):
        self.assertEqual(self.run_helper([["a", "killed", "b"]]),
                         [{"id": "a"}, {"id": "killed", "stopped": "exit status -9, without a message"}, {"id": "b"}])

    def test_a_helper_that_dies_on_a_dataset_or_too_often_is_an_error(self):
        with self.assertRaisesRegex(RuntimeError, "exited 1 after 2 of 4 answers.*panicked"):
            self.run_helper([["a"], ["b"]], dies_on="dataset-1")
        with patch.object(case_lists, "STOPS", 0), self.assertRaisesRegex(RuntimeError, "exited 1 after 1 of 2"):
            self.run_helper([["bad"]])

    def test_a_stopped_or_malformed_answer_fails_its_case(self):
        row = case_lists.Row("test", "test_module", (), exact_numeric=True, cases=None)
        stored = {ident: answer(ident, 1) for ident in ("a", "b", "c")}
        judge = case_lists.Judge(row, [{"request": request(ident), "dataset": DATASET, "faults": {}}
                                       for ident in stored], stored, oracle=None, task=None)
        malformed = helper("b", 1)
        malformed["result"]["rows"][0]["points"] = []
        failing, report = judge.failing(stored, {"a": {"id": "a", "stopped": "x"}, "b": malformed, "c": helper("c", 1)})
        self.assertEqual(failing, {"a", "b"})
        self.assertEqual((report["passed"], report["failed"], report["semantic_pass"]), (1, 2, False))


class KnownDifferenceTests(unittest.TestCase):
    def test_the_record_names_rows_and_classes_of_the_table(self):
        known = case_lists.known_differences()
        self.assertLessEqual(set(known), set(case_lists.BY_NAME))
        self.assertEqual(len(case_lists.BY_NAME), len(case_lists.ROWS))

    def test_every_class_is_described_and_every_description_is_used(self):
        document = json.loads(case_lists.KNOWN.read_text())
        used = {name for classes in document["lists"].values() for name in classes}
        self.assertEqual(used, set(document["classes"]))

    def test_an_unknown_row_an_undescribed_class_or_a_doubly_classed_id_is_refused(self):
        described = {"U": {"description": "unsupported", "example": None}}
        none = {"statistics": {"classes": {}, "lists": {}}}
        for record in ({"lists": {"no-such-row": {"U": []}}, "classes": described},
                       {"lists": {"topk": {"Z9": ["x"]}}, "classes": described},
                       {"lists": {"topk": {"U": ["x"]}}, "classes": described | {"F": described["U"]}},
                       {"lists": {"topk": {"U": ["x"]}}, "classes": {"U": {"description": "", "example": None}}},
                       {"lists": {"topk": {"U": ["x"], "F": ["x"]}}, "classes": described | {"F": described["U"]}},
                       {"lists": {"topk": {"U": ["x"]}}, "classes": {"U": described["U"] | {"request": "rate"}}},
                       {"topk": {"U": ["x"]}}):
            with self.subTest(record=record), patch("pathlib.Path.read_text", return_value=json.dumps(record | none)), \
                    self.assertRaises(ValueError):
                case_lists.known_differences()
        with patch("pathlib.Path.read_text", return_value=json.dumps({"lists": {"topk": {"U": ["x"]}},
                                                                      "classes": described} | none)):
            self.assertEqual(case_lists.known_differences(), {"topk": {"U": ["x"]}})
        with patch("pathlib.Path.read_text", return_value=json.dumps({"lists": {}, "classes": {}})), \
                self.assertRaisesRegex(ValueError, "statistics"):
            case_lists.known_differences()

    def test_the_statistics_record_is_checked_as_the_answer_record_and_names_the_judged_figures(self):
        described = {"S1": {"figures": ["samples_read"], "description": "d", "example": "q"}}
        answers = {"lists": {}, "classes": {}}
        for record in ({"lists": {"no-such-row": {"S1": ["x"]}}, "classes": described},
                       {"lists": {"topk": {"S2": ["x"]}}, "classes": described},
                       {"lists": {"topk": {"S1": ["x"]}}, "classes": described | {"S2": described["S1"]}},
                       {"lists": {"topk": {"S1": ["x"]}}, "classes": {"S1": described["S1"] | {"description": " "}}},
                       {"lists": {"topk": {"S1": ["x"]}},
                        "classes": {"S1": described["S1"] | {"figures": ["samples_read", "peak_samples"]}}},
                       {"lists": {"topk": {"S1": ["x"]}}, "classes": {"S1": described["S1"] | {"figures": []}}},
                       {"lists": {"topk": {"S1": ["x"]}}, "classes": {"S1": {"description": "d", "example": "q"}}},
                       {"lists": {"topk": {"S1": ["x"], "S2": ["x"]}}, "classes": described | {"S2": described["S1"]}},
                       {"lists": {"topk": {"S1": ["x"]}}}):
            with self.subTest(record=record), self.assertRaises(ValueError), patch(
                    "pathlib.Path.read_text", return_value=json.dumps(answers | {"statistics": record})):
                case_lists.statistics_differences()
        with patch("pathlib.Path.read_text", return_value=json.dumps(
                answers | {"statistics": {"lists": {"topk": {"S1": ["x"]}}, "classes": described}})):
            self.assertEqual(case_lists.statistics_differences(), {"topk": {"S1": ["x"]}})
        # A record without classes is valid: every judged figure is equal.
        with patch("pathlib.Path.read_text", return_value=json.dumps(
                answers | {"statistics": {"lists": {}, "classes": {}}})):
            self.assertEqual(case_lists.statistics_differences(), {})

    def test_the_stored_statistics_record_is_valid(self):
        self.assertLessEqual(set(case_lists.statistics_differences()), set(case_lists.BY_NAME))


def b64(text):
    return base64.b64encode(text.encode()).decode()


def answer(ident, *values, encode=b64):
    """A vector answer with one row per value, each labelled z=<value>."""
    rows = [{"labels": [{"name": encode("z"), "value": encode(str(value))}],
             "points": [{"time_ms": 0, "kind": "float", "float": struct.pack(">d", value).hex()}]} for value in values]
    return {"id": ident, "kind": "vector", "rows": rows, "warnings": [], "infos": []}


def helper(ident, *values):
    return {"id": ident, "result": answer(ident, *values, encode=lambda text: text.encode().hex())}


class VerdictTests(unittest.TestCase):
    """decide() with a stub helper (its answers) and a stub oracle (what asking Prometheus again returns)."""

    def verdict(self, stored, outcomes, recorded, asks=(), row=None, classes=()):
        row = row or case_lists.Row("test", "test_module", (), exact_numeric=True, cases=None)
        rows = [{"request": request(ident), "dataset": DATASET, "faults": {}} for ident in stored]
        judge = case_lists.Judge(row, rows, stored, oracle=None, task=None)
        replies = iter(asks)
        self.asked = []

        def ask(ids):
            self.asked.append(list(ids))
            reply = next(replies, {})
            return {ident: reply.get(ident, stored[ident]) for ident in ids}

        recheck = case_lists.Recheck(stored, ask)
        _, _, new, fixed, varying = case_lists.decide(row, judge, recheck, stored,
                                                      {o["id"]: o for o in outcomes}, recorded, dict(classes))
        return new, set(fixed), varying

    def test_a_new_failure_fails(self):
        new, fixed, varying = self.verdict({"a": answer("a", 1)}, [helper("a", 2)], {})
        self.assertEqual((new, fixed, varying), ({"a"}, set(), set()))
        self.assertEqual(len(self.asked), case_lists.RECHECKS)

    def test_a_recorded_case_that_differs_in_another_way_is_a_new_failure(self):
        classes = {"E1": {"difference": "^value: "}}
        for value, new in ((answer("a", 1), set()), (answer("a", 1, 2), {"a"})):
            with self.subTest(new=new):
                engine = helper("a", 1)
                engine["result"]["rows"][0]["points"][0]["float"] = struct.pack(">d", 5).hex()
                self.assertEqual(self.verdict({"a": value}, [engine], {"E1": ["a"]}, classes=classes),
                                 (new, set(), set()))
                self.assertEqual(self.verdict({"a": value}, [engine], {"E1": ["a"]}), (set(), set(), set()))

    def test_a_recorded_case_without_an_answer_is_a_new_failure_in_every_class(self):
        malformed = helper("a", 1)
        malformed["result"]["rows"][0]["points"] = []
        for engine in ({"id": "a", "stopped": "thread panicked at x.rs:1:2:\nbound"}, malformed):
            for name in ("F", "R"):
                with self.subTest(engine=engine, name=name):
                    self.assertEqual(self.verdict({"a": answer("a", 1)}, [engine], {name: ["a"]}, classes={name: {}}),
                                     ({"a"}, set(), set()))
            self.assertEqual(self.verdict({"a": answer("a", 1)}, [engine], {"N": ["a"]},
                                          classes={"N": {"difference": "^(stopped|malformed)"}}), (set(), set(), set()))

    def test_a_recorded_case_that_passes_fails(self):
        self.assertEqual(self.verdict({"a": answer("a", 1)}, [helper("a", 1)], {"E1": ["a"]}),
                         (set(), {"a"}, set()))

    def test_r_cases_are_ignored_both_ways(self):
        stored = {"a": answer("a", 1), "b": answer("b", 1)}
        self.assertEqual(self.verdict(stored, [helper("a", 2), helper("b", 1)], {"R": ["a", "b"]}),
                         (set(), set(), set()))
        self.assertEqual(self.asked, [])

    def test_a_failure_that_matches_another_prometheus_answer_is_varying(self):
        new, fixed, varying = self.verdict({"a": answer("a", 1)}, [helper("a", 2)], {},
                                           asks=[{}, {"a": answer("a", 2)}])
        self.assertEqual((new, fixed, varying), (set(), set(), {"a"}))
        self.assertEqual(len(self.asked), 2)

    def test_a_failure_against_every_answer_stays_although_prometheus_varies(self):
        # Prometheus's answers differ only in row order, which this instant comparison ignores; a lost row fails both.
        stored = {"a": answer("a", 1, 2)}
        new, fixed, varying = self.verdict(stored, [helper("a", 1)], {}, asks=[{"a": answer("a", 2, 1)}] * 30)
        self.assertEqual((new, fixed, varying), ({"a"}, set(), set()))

    def test_a_recorded_case_passing_against_every_answer_is_now_passing(self):
        stored = {"a": answer("a", 1, 2)}
        self.assertEqual(self.verdict(stored, [helper("a", 2, 1)], {"E1": ["a"]}, asks=[{"a": answer("a", 2, 1)}]),
                         (set(), {"a"}, set()))

    def test_a_recorded_case_that_fails_against_another_answer_is_varying(self):
        self.assertEqual(self.verdict({"a": answer("a", 1)}, [helper("a", 1)], {"E1": ["a"]},
                                      asks=[{"a": answer("a", 3)}]),
                         (set(), set(), {"a"}))

    def test_an_oracle_reply_that_leaves_a_case_out_is_an_error(self):
        stored = {"a": answer("a", 1)}
        row = case_lists.Row("test", "test_module", (), exact_numeric=True, cases=None)
        judge = case_lists.Judge(row, [{"request": request("a"), "dataset": DATASET, "faults": {}}], stored,
                                 oracle=None, task=None)
        recheck = case_lists.Recheck(stored, lambda ids: {})
        with self.assertRaisesRegex(ValueError, "did not answer every case"):
            case_lists.decide(row, judge, recheck, stored, {"a": helper("a", 2)}, {}, {})


def figures(total, read=0, peak=0):
    return {"total_queryable_samples": total, "samples_read": read, "peak_samples": peak}


class StatisticsTests(unittest.TestCase):
    """statistics_verdict(): total and read decide, the peak is counted; only passing successful answers count."""

    def setUp(self):
        self.row = case_lists.Row("test", "test_module", (), cases=None)
        self.rows = [{"request": request(ident), "dataset": DATASET, "faults": {}} for ident in "abcdef"]
        self.rows[3]["faults"] = {"m": {"set_error": "boom"}}
        self.answers = {ident: {"id": ident, "kind": "vector"} for ident in "abcdef"}
        self.prometheus = {ident: (5, 5, 5) for ident in "abcdef"}
        self.outcomes = {ident: {"id": ident, "result": {"kind": "vector"},
                                 "observations": {"statistics": figures(5, 5, 5)}} for ident in "abcdef"}

    def verdict(self, failing=(), varying=(), recorded=None, statistics=None, row=None):
        return case_lists.statistics_verdict(row or self.row, self.rows, self.answers, self.prometheus,
                                             self.outcomes, set(failing), set(varying), recorded or {},
                                             statistics or {},
                                             {"S1": {"figures": ["total_queryable_samples"]},
                                              "S2": {"figures": ["samples_read"]}})

    def error(self, ident, phase="execution"):
        """Both engines answer the same error, as a passing answer guarantees."""
        self.answers[ident]["kind"] = self.outcomes[ident]["result"]["kind"] = "error"
        if phase == "construction":
            self.prometheus[ident] = None
            del self.outcomes[ident]["observations"]

    def engine(self, ident, total, read=5, peak=5):
        self.outcomes[ident]["observations"]["statistics"] = figures(total, read, peak)

    def test_equal_figures_pass_and_faulted_cases_are_left_out(self):
        summary, differences = self.verdict()
        self.assertEqual((summary["compared"], summary["new_failures"], summary["now_passing"], differences),
                         (5, [], {}, []))
        self.assertEqual(summary["not_compared"], {"answer": 0, "fault": 1, "R": 0, "error": 0})
        self.assertEqual(summary["equal"], {"total_queryable_samples": 5, "samples_read": 5, "peak_samples": 5})

    def test_a_difference_of_a_judged_figure_fails_and_is_named(self):
        self.engine("b", 7, 1, 2)
        summary, differences = self.verdict()
        self.assertEqual(summary["new_failures"], ["b"])
        self.assertEqual(differences, [{"id": "b", "prometheus": (5, 5, 5), "engine": (7, 1, 2),
                                        "figures": ["total_queryable_samples", "samples_read"]}])
        self.assertEqual(summary["equal"], {"total_queryable_samples": 4, "samples_read": 4, "peak_samples": 4})
        for figures_, apart in (((7, 5, 5), "total_queryable_samples"), ((5, 6, 5), "samples_read")):
            self.engine("b", *figures_)
            summary, differences = self.verdict()
            self.assertEqual((summary["new_failures"], differences[0]["figures"]), (["b"], [apart]))

    def test_a_peak_difference_is_counted_not_judged(self):
        self.engine("a", 5, 5, 9)
        summary, differences = self.verdict()
        self.assertEqual((summary["new_failures"], differences), ([], []))
        self.assertEqual(summary["equal"], {"total_queryable_samples": 5, "samples_read": 5, "peak_samples": 4})

    def test_a_recorded_difference_is_expected(self):
        self.engine("b", 7)
        summary, differences = self.verdict(statistics={"S1": ["b"]})
        self.assertEqual((summary["new_failures"], summary["now_passing"], len(differences)), ([], {}, 1))

    def test_a_recorded_case_that_differs_in_another_figure_fails(self):
        for read, recorded in ((5, "S2"), (6, "S1"), (6, "S2")):
            self.engine("b", 7, read)
            self.assertEqual(self.verdict(statistics={recorded: ["b"]})[0]["new_failures"], ["b"])

    def test_a_recorded_difference_that_is_now_equal_is_reported(self):
        summary, _ = self.verdict(statistics={"S1": ["b"]})
        self.assertEqual(summary["now_passing"], {"b": "S1"})

    def test_failing_answers_class_r_and_varying_cases_are_not_compared(self):
        for ident in "abc":
            self.engine(ident, 99)
        summary, differences = self.verdict(failing={"a"}, varying={"c"}, recorded={"R": ["b"]})
        self.assertEqual((summary["new_failures"], differences), ([], []))
        self.assertEqual(summary["not_compared"], {"answer": 1, "fault": 1, "R": 2, "error": 0})
        self.assertEqual(summary["compared"], 2)

    def test_an_error_answer_is_not_compared_even_with_a_wrong_total(self):
        # Each engine counts until it stops at the error, in its own order of work (engine-D26).
        self.error("a")
        self.engine("a", 99, 99, 99)
        self.error("b", "construction")
        summary, differences = self.verdict()
        self.assertEqual((summary["new_failures"], differences), ([], []))
        self.assertEqual(summary["not_compared"], {"answer": 0, "fault": 1, "R": 0, "error": 2})
        self.assertEqual(summary["compared"], 3)

    def test_an_error_on_one_side_only_is_refused(self):
        self.answers["a"]["kind"] = "error"
        with self.assertRaisesRegex(ValueError, "only one engine answered an error"):
            self.verdict()

    def test_figures_on_one_side_only_fail(self):
        self.prometheus["b"] = None
        summary, differences = self.verdict()
        self.assertEqual(summary["new_failures"], ["b"])
        self.assertEqual([(d["prometheus"], d["engine"]) for d in differences], [(None, (5, 5, 5))])

    def test_a_list_that_compares_no_case_fails_unless_it_says_why(self):
        for ident in "abcef":
            self.error(ident)
        summary, differences = self.verdict()
        self.assertEqual((summary["compared"], summary["new_failures"], differences), (0, [], []))
        self.assertIn("compares the statistics of no case", summary["coverage"])
        text = case_lists.statistics_message(self.rows, summary, differences)
        self.assertTrue(text.startswith("statistics: the list compares the statistics of no case"), text)

    def test_an_exempt_list_compares_nothing(self):
        for ident in "abcef":
            self.error(ident)
        row = case_lists.Row("test", "test_module", (), statistics_exempt="every case is an error answer", cases=None)
        summary, differences = self.verdict(row=row)
        self.assertEqual((summary["compared"], summary["new_failures"], differences, summary["coverage"],
                          summary["exempt"]), (0, [], [], None, "every case is an error answer"))

    def test_an_exemption_that_is_no_longer_true_fails(self):
        row = case_lists.Row("test", "test_module", (), statistics_exempt="every case is an error answer", cases=None)
        self.error("a")
        summary, _ = self.verdict(row=row)
        self.assertEqual(summary["compared"], 4)
        self.assertIn("compares 4 cases now: remove statistics_exempt", summary["coverage"])
        with self.assertRaisesRegex(ValueError, "never compares"):
            self.verdict(row=row, statistics={"S1": ["b"]})

    def test_logical_bucket_compares_nothing_and_says_why(self):
        # Every case of the row is an error answer; without its exemption the row would pass with nothing compared.
        row = case_lists.BY_NAME["logical_bucket"]
        self.assertIn("error answer", row.statistics_exempt)
        for ident in "abcdef":
            self.error(ident)
        self.assertIsNone(self.verdict(row=row)[0]["coverage"])
        self.assertIn("no case", self.verdict(row=dataclasses.replace(row, statistics_exempt=""))[0]["coverage"])

    def test_a_record_the_list_can_never_check_is_refused(self):
        self.error("e")
        for statistics, recorded in (({"S1": ["zz"]}, {}), ({"S1": ["d"]}, {}), ({"S1": ["a"]}, {"E3": ["a"]}),
                                     ({"S1": ["e"]}, {})):
            with self.subTest(statistics=statistics), self.assertRaisesRegex(ValueError, "never compares"):
                self.verdict(recorded=recorded, statistics=statistics)

    def test_a_helper_without_statistics_is_refused(self):
        del self.outcomes["a"]["observations"]["statistics"]
        with self.assertRaisesRegex(ValueError, "prints no sample statistics"):
            self.verdict()

    def test_every_answer_of_a_query_that_ran_must_hold_statistics(self):
        # Also where nothing is compared: a failing answer, a fault, an execution error, "unsupported", an exempt
        # list, and a construction error found while the query ran (it has observations).
        exempt = case_lists.Row("test", "test_module", (), statistics_exempt="no case is compared", cases=None)
        old = {"id": "x", "result": {"kind": "error", "error": {"phase": "execution"}}, "observations": {}}
        cases = [
            ("a", {"failing": {"a"}}, None),
            ("d", {}, None),
            ("b", {}, old | {"id": "b"}),
            ("b", {}, {"id": "b", "result": {"kind": "error", "error": {"phase": "execution"}}}),
            ("c", {}, {"id": "c", "unsupported": "x", "observations": {}}),
            ("e", {}, {"id": "e", "result": {"kind": "error", "error": {"phase": "construction"}},
                       "observations": {}}),
            ("a", {"row": exempt}, None),
        ]
        for ident, options, outcome in cases:
            with self.subTest(ident=ident, options=options, outcome=outcome):
                self.setUp()
                if outcome is None:
                    del self.outcomes[ident]["observations"]["statistics"]
                else:
                    self.outcomes[ident] = outcome
                    self.answers[ident]["kind"] = "error"
                with self.assertRaisesRegex(ValueError, f"{ident}: the query helper prints no sample statistics"):
                    self.verdict(**options)
        # A parse or construction error before the query runs has no observations, so no statistics.
        self.setUp()
        self.outcomes["b"] = {"id": "b", "result": {"kind": "error", "error": {"phase": "parse"}}}
        self.answers["b"]["kind"] = "error"
        self.prometheus["b"] = None
        summary, _ = self.verdict()
        self.assertEqual(summary["not_compared"]["error"], 1)

    def test_the_message_shows_the_query_the_figures_and_the_dataset(self):
        self.engine("b", 7)
        self.rows[1]["request"]["query"] = "irate(m_total[4s])"
        summary, differences = self.verdict(statistics={"S1": ["c"]})
        self.engine("c", 7)
        text = case_lists.statistics_message(self.rows, summary, differences)
        self.assertIn("1 cases whose total_queryable_samples or samples_read differs", text)
        self.assertIn("['b']", text)
        self.assertIn("{'c': 'S1'}", text)
        self.assertIn("b: 'irate(m_total[4s])' (server-default, instant at 0 ms, dataset-0): "
                      "total_queryable_samples: Prometheus 5, engine 7", text)
        message = case_lists.failure_message("frame", 17, set(), {}, "/run/page17", False, (), text)
        self.assertTrue(message.startswith("frame at page size 17: statistics: 1 cases"), message)


class ReplayTests(unittest.TestCase):
    def test_a_reference_without_one_answer_per_case_is_refused(self):
        # The verdict compares the ids that have a stored answer; a lost one must not pass as compared.
        row = case_lists.Row("test", "test_module", (), exact_numeric=True, cases=None)
        rows = [{"request": request(ident), "dataset": DATASET, "faults": {}} for ident in ("a", "b")]
        output = directory(tempfile.mkdtemp(prefix="replay-roster-falsification-", dir=scratch_root()))
        self.addCleanup(shutil.rmtree, output, True)
        binary, oracle = output / "helper", output / "oracle"
        for path in (binary, oracle):
            path.write_bytes(b"")
        for results, error in (([answer("a", 1)], r"first missing: \['b'\]"),
                               ([answer("a", 1), answer("b", 1), answer("c", 1)], r"first extra: \['c'\]"),
                               ([answer("a", 1), answer("a", 1), answer("b", 1)], "3 answers, 2 cases")):
            with self.subTest(error=error), patch("case_capture.read_inputs", return_value=rows), \
                    patch("case_capture.load_reference", return_value=(rows, {"schema_version": 1,
                                                                              "results": results})), \
                    patch("case_lists.run_helper", return_value=[helper(ident, 1) for ident in ("a", "b")]), \
                    self.assertRaisesRegex(ValueError, "not one per case.*" + error):
                case_lists.replay(row, output, binary, oracle, [1], output)


class FailureMessageTests(unittest.TestCase):
    def test_the_message_names_the_evidence_only_when_the_run_keeps_it(self):
        for keep in (False, True):
            with self.subTest(keep=keep):
                message = case_lists.failure_message("frame", 17, {"b", "a"}, {"c": "E1"}, "/run/page17", keep,
                                                     ["--promql-helpers=/h"])
                self.assertTrue(message.startswith(
                    "frame at page size 17: 2 cases fail that known_differences.json does not list with this "
                    "difference: ['a', 'b']; 1 listed cases now pass: {'c': 'E1'}."), message)
                self.assertEqual("Evidence: /run/page17 " in message, keep)
                self.assertTrue(message.endswith("-k 'test_case_list[page17-frame]' --promql-pages 17 "
                                                 "--promql-helpers=/h --promql-keep"), message)

    def test_the_message_groups_the_new_failures_by_difference_and_class(self):
        classes = {"N5": {"difference": "^place of the "}, "U": {"difference": "^refused: ", "request": "^p .*@"}}
        differences = {"a": ["refused: x"], "b": ["place of the infos: y"], "c": ["refused: x"],
                       "d": ["place of the infos: y", "value: float"]}
        requests = {"a": "p range m @ 5", "b": "p range m", "c": "q range m @ 5", "d": "p range m"}
        self.assertEqual(case_lists.by_difference(set("abcd"), differences, requests, classes),
                         '[N5] place of the infos: y: ["b"]. [U] refused: x: ["a"]. '
                         '[no class] place of the infos: y; value: float: ["d"]. [no class] refused: x: ["c"]. ')


class SampleTests(unittest.TestCase):
    def test_a_moved_scalar_argument_sample_fails_and_says_how_to_accept_it(self):
        import netdata_scalar_arguments as scalar

        self.assertEqual(len(scalar.sample()), 4087)
        swapped = list(scalar.positions())
        swapped[0], swapped[1] = swapped[1], swapped[0]
        with patch.object(scalar, "positions", lambda: iter(swapped)):
            with self.assertRaisesRegex(ValueError, "sample moved.*SAMPLE_SHA256 = \"[0-9a-f]{64}\""):
                scalar.sample()
