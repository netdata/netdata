# SPDX-License-Identifier: GPL-3.0-or-later
"""The case table: its shape adapters, its id rule, its record of known differences and its verdict."""
import base64
import json
import shutil
import struct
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
        for record in ({"lists": {"no-such-row": {"U": []}}, "classes": described},
                       {"lists": {"topk": {"Z9": ["x"]}}, "classes": described},
                       {"lists": {"topk": {"U": ["x"]}}, "classes": described | {"F": described["U"]}},
                       {"lists": {"topk": {"U": ["x"]}}, "classes": {"U": {"description": "", "example": None}}},
                       {"lists": {"topk": {"U": ["x"], "F": ["x"]}}, "classes": described | {"F": described["U"]}},
                       {"topk": {"U": ["x"]}}):
            with self.subTest(record=record), patch("pathlib.Path.read_text", return_value=json.dumps(record)), \
                    self.assertRaises(ValueError):
                case_lists.known_differences()
        with patch("pathlib.Path.read_text", return_value=json.dumps({"lists": {"topk": {"U": ["x"]}},
                                                                      "classes": described})):
            self.assertEqual(case_lists.known_differences(), {"topk": {"U": ["x"]}})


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

    def verdict(self, stored, outcomes, recorded, asks=(), row=None):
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
                                                      {o["id"]: o for o in outcomes}, recorded)
        return new, set(fixed), varying

    def test_a_new_failure_fails(self):
        new, fixed, varying = self.verdict({"a": answer("a", 1)}, [helper("a", 2)], {})
        self.assertEqual((new, fixed, varying), ({"a"}, set(), set()))
        self.assertEqual(len(self.asked), case_lists.RECHECKS)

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
            case_lists.decide(row, judge, recheck, stored, {"a": helper("a", 2)}, {})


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
                self.assertTrue(message.startswith("frame at page size 17: 2 cases fail that known_differences.json "
                                                   "does not list: ['a', 'b']; 1 listed cases now pass: {'c': 'E1'}."),
                                message)
                self.assertEqual("Evidence: /run/page17 " in message, keep)
                self.assertTrue(message.endswith("-k 'test_case_list[page17-frame]' --promql-pages 17 "
                                                 "--promql-helpers=/h --promql-keep"), message)


class SampleTests(unittest.TestCase):
    def test_a_moved_scalar_argument_sample_fails_and_says_how_to_accept_it(self):
        import netdata_scalar_arguments as scalar

        self.assertEqual(len(scalar.sample()), 4087)
        swapped = list(scalar.positions())
        swapped[0], swapped[1] = swapped[1], swapped[0]
        with patch.object(scalar, "positions", lambda: iter(swapped)):
            with self.assertRaisesRegex(ValueError, "sample moved.*SAMPLE_SHA256 = \"[0-9a-f]{64}\""):
                scalar.sample()
