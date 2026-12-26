"""Falsify cursor capture owners, fault context and complete result packets."""
import json
import shutil
import subprocess
import tempfile
import unittest
from copy import deepcopy
from pathlib import Path
from unittest.mock import patch

from build import directory, scratch_root
from case_capture import (
    ARTIFACTS,
    CASES_PROFILE,
    COMMIT,
    PROFILE,
    capture,
    checked_original,
    load_reference,
    manifest_digest,
    read_answers,
    read_inputs,
    sha,
    wire_request,
    write_input,
)
from case_lists import helper_packets
from query import checked_candidate_packets


def empty_result(ident):
    return {"id": ident, "kind": "vector", "rows": [], "warnings": [], "infos": []}


STATS = {"total_queryable_samples": 3, "samples_read": 2, "peak_samples": 1}


def answer(row):
    """An answer row of the line format: a query that ran has Prometheus's sample statistics."""
    return {"request": wire_request(row["request"]), "result": empty_result(row["request"]["id"]), "stats": STATS}


def stored_answer(row):
    """An answer of the former one-document format, which only stored files still use: it has no statistics."""
    return {"request": wire_request(row["request"]), "result": empty_result(row["request"]["id"]),
            "header": {}, "raw_ast": [], "prepared_ast": [], "executed_ast": []}


def output_text(answers, cases=None, profile=CASES_PROFILE):
    """An --cases output: the header row, the answer rows and an end row counting `cases` (default: the answers)."""
    rows = [profile | {"op": "header"}, *answers, {"op": "end", "cases": len(answers) if cases is None else cases}]
    return "".join(json.dumps(row) + "\n" for row in rows)


class CursorCaptureTests(unittest.TestCase):
    def setUp(self):
        # These are decoder falsifiers, never numerical expectations for an engine.
        self.inputs = [
            {
                "request": {
                    "id": f"case-{index}",
                    "query": "m",
                    "profile": "server-default",
                    "mode": "instant",
                    "time_ms": 1000,
                },
                "dataset": {"schema_version": 1, "series": []},
                "faults": {"m": {"message": f"fault-{index}", "next_eof": bool(index)}},
            }
            for index in range(2)
        ]
        self.source = {"promql/engine.go": "0" * 64}
        self.task = directory(tempfile.mkdtemp(prefix="cursor-capture-falsification-", dir=scratch_root()))
        self.addCleanup(shutil.rmtree, self.task, True)
        # The former one-document format, which only stored files still use.
        self.original = PROFILE | {"cases": [stored_answer(row) for row in self.inputs]}
        self.answers = [answer(row) for row in self.inputs]
        write_input(self.task / "inputs.jsonl", self.inputs)
        for name, value in (("source.json", self.source), ("order.json", ["case-0", "case-1"])):
            self.write(name, value)
        (self.task / "original.jsonl").write_text(output_text(self.answers))
        (self.task / "original.stderr").write_bytes(b"")
        self.oracle = self.task / "oracle"
        self.oracle.write_bytes(b"decoder-only binary fixture")
        self.binding = {"commit": COMMIT, "cases": 2, "source_manifest_sha256": manifest_digest(self.source),
                        "oracle_sha256": sha(self.oracle),
                        "files": {name: sha(self.task / name) for name in ARTIFACTS}}
        self.flush()
        for mock in (patch("case_capture.cases", return_value=self.inputs),
                     patch("case_capture.input_ledger", return_value={
                         "source_manifest_sha256": manifest_digest(self.source)})):
            mock.start()
            self.addCleanup(mock.stop)

    def write(self, name, value):
        (self.task / name).write_text(json.dumps(value) + "\n")

    def flush(self):
        self.write("binding.json", self.binding)

    def rebind(self, name, value):
        if name == "inputs.jsonl":
            (self.task / name).unlink()
            write_input(self.task / name, value)
        elif name == "original.jsonl":
            (self.task / name).write_text(value)
        else:
            self.write(name, value)
        self.binding["files"][name] = sha(self.task / name)
        self.flush()

    def test_complete_capture_and_explicit_wire_defaults_pass(self):
        inputs, results = load_reference(self.task)
        self.assertEqual(inputs, self.inputs)
        self.assertEqual(results, {"schema_version": 1, "results": [empty_result("case-0"), empty_result("case-1")]})
        changed = deepcopy(self.original)
        changed["cases"][0]["request"].pop("subquery_step_ms")
        with self.assertRaises(ValueError):
            checked_original(changed, self.inputs)

    def test_explicit_expression_cases_bind_inputs_without_loading_the_legacy_roster(self):
        with patch("case_capture.cases", side_effect=AssertionError("legacy cases loaded")):
            inputs, results = load_reference(self.task, self.inputs)
            self.assertEqual(inputs, self.inputs)
            self.assertEqual(len(results["results"]), 2)
            changed = deepcopy(self.inputs)
            changed[0]["request"]["query"] = 'count_values("v",m)'
            with self.assertRaises(ValueError):
                load_reference(self.task, changed)

    def test_missing_extra_and_unsafe_capture_rosters_fail(self):
        original = deepcopy(self.binding)
        for name in ARTIFACTS:
            with self.subTest(missing=name):
                self.binding = deepcopy(original)
                self.binding["files"].pop(name)
                self.flush()
                with self.assertRaises(ValueError):
                    load_reference(self.task)
        for name in ("unexpected.json", "../original.jsonl", "/original.jsonl"):
            with self.subTest(extra=name):
                self.binding = deepcopy(original)
                self.binding["files"][name] = "0" * 64
                self.flush()
                with self.assertRaises(ValueError):
                    load_reference(self.task)

    def test_swapped_or_stripped_faults_cannot_alias_equal_datasets(self):
        for change in ("swap", "strip", "request"):
            altered = deepcopy(self.inputs)
            if change == "swap":
                altered[0]["faults"], altered[1]["faults"] = altered[1]["faults"], altered[0]["faults"]
            elif change == "strip":
                altered[1]["faults"]["m"].pop("next_eof")
            else:
                altered[0]["request"]["time_ms"] += 1
            with self.subTest(change=change):
                self.rebind("inputs.jsonl", altered)
                with self.assertRaises(ValueError):
                    load_reference(self.task)
        self.rebind("order.json", ["case-1", "case-0"])
        with self.assertRaises(ValueError):
            load_reference(self.task)

    def test_answers_bind_the_oracle_that_gave_them(self):
        load_reference(self.task, oracle=self.oracle)
        other = self.task / "other-oracle"
        other.write_bytes(b"another build")
        with self.assertRaisesRegex(ValueError, "not the one that made this capture"):
            load_reference(self.task, oracle=other)
        self.binding.pop("oracle_sha256")
        self.flush()
        with self.assertRaisesRegex(ValueError, "artifact roster"):
            load_reference(self.task)

    def test_construction_errors_count_only_where_the_list_declares_them(self):
        failed = deepcopy(self.answers)
        failed[1]["result"] = empty_result("case-1") | {
            "kind": "error", "error": {"phase": "construction", "type": "parse", "message": "YmFk"}}
        del failed[1]["stats"]
        self.rebind("original.jsonl", output_text(failed))
        with self.assertRaisesRegex(ValueError, "case-1 failed to construct"):
            load_reference(self.task)
        statistics = {}
        _, results = load_reference(self.task, construction_errors=True, statistics=statistics)
        self.assertEqual(results["results"][1]["error"]["phase"], "construction")
        self.assertEqual(statistics, {"case-0": (3, 2, 1), "case-1": None})

    def test_statistics_belong_to_every_query_that_ran_and_to_no_construction_error(self):
        statistics = {}
        _, results = load_reference(self.task, statistics=statistics)
        # The statistics never reach the results, which compare.py checks field by field.
        self.assertEqual(results["results"], [empty_result("case-0"), empty_result("case-1")])
        self.assertEqual(statistics, {"case-0": (3, 2, 1), "case-1": (3, 2, 1)})
        executed = deepcopy(self.answers)
        executed[1]["result"] |= {"kind": "error", "error": {"phase": "execution", "type": "x", "message": "ZQ=="}}
        self.rebind("original.jsonl", output_text(executed))
        self.assertEqual(load_reference(self.task)[1]["results"][1]["kind"], "error")
        construction = deepcopy(executed)
        construction[1]["result"]["error"]["phase"] = "construction"
        for name, value in (("missing", None), ("not an object", [3, 2, 1]), ("a field short", {"samples_read": 2}),
                            ("an extra field", STATS | {"samples": 1}), ("negative", STATS | {"samples_read": -1}),
                            ("a float", STATS | {"peak_samples": 1.0}), ("a boolean", STATS | {"peak_samples": True}),
                            ("on a construction error", STATS)):
            changed = deepcopy(construction if name == "on a construction error" else self.answers)
            if value is None:
                del changed[0]["stats"]
            else:
                changed[-1 if name == "on a construction error" else 0]["stats"] = value
            self.rebind("original.jsonl", output_text(changed))
            with self.subTest(name), self.assertRaises(ValueError):
                load_reference(self.task, construction_errors=True)

    def test_capture_asks_the_cases_mode_and_binds_its_output(self):
        upstream = directory(Path(tempfile.mkdtemp(prefix="upstream-", dir=self.task)))
        calls = []

        def oracle(command, stdout, stderr, **options):
            calls.append(command)
            stdout.write(output_text(self.answers).encode())
            return subprocess.CompletedProcess(command, 0)

        with patch("case_capture.verify_facade", return_value=self.source):
            task = capture(upstream, self.oracle, self.inputs, process_runner=oracle, parent=self.task)
        self.assertEqual(calls, [[str(self.oracle.resolve()), "--cases", str(task / "inputs.jsonl")]])
        self.assertEqual(sorted(path.name for path in task.iterdir()), sorted({*ARTIFACTS, "binding.json"}))
        self.assertEqual(load_reference(task, self.inputs, oracle=self.oracle)[0], self.inputs)
        # One dataset row per distinct dataset and faults, each followed by the requests that use it.
        rows = [json.loads(line) for line in (task / "inputs.jsonl").read_text().splitlines()]
        self.assertEqual([(row["op"], row["dataset_id"]) for row in rows],
                         [("dataset", "dataset-0"), ("request", "dataset-0"),
                          ("dataset", "dataset-1"), ("request", "dataset-1")])
        repeated = deepcopy(self.inputs) + [deepcopy(self.inputs[0])]
        with patch("case_capture.verify_facade", return_value=self.source), \
                self.assertRaisesRegex(ValueError, "same request id"):
            capture(upstream, self.oracle, repeated, process_runner=oracle, parent=self.task)

    def test_rebound_source_profile_counts_and_request_identity_fail(self):
        original = deepcopy(self.binding)
        for key, value in (("commit", "changed"), ("cases", True), ("cases", 2.0), ("cases", 1),
                           ("source_manifest_sha256", "0" * 64)):
            with self.subTest(key=key):
                self.binding = original | {key: value}
                self.flush()
                with self.assertRaises(ValueError):
                    load_reference(self.task)
        self.binding = original
        self.rebind("source.json", {"promql/engine.go": "1" * 64})
        with self.assertRaises(ValueError):
            load_reference(self.task)
        self.rebind("source.json", self.source)
        load_reference(self.task)
        for key in PROFILE:
            changed = deepcopy(self.original)
            changed[key] = "changed"
            with self.subTest(profile=key), self.assertRaises(ValueError):
                checked_original(changed, self.inputs)
            self.rebind("original.jsonl", output_text(self.answers, profile=CASES_PROFILE | {key: "x"}))
            with self.subTest(header=key), self.assertRaisesRegex(ValueError, "profile"):
                load_reference(self.task)
        # The other modes' version is not the line format's, and neither is version 2, whose answers had more fields,
        # or version 3, whose answers had no statistics: an old capture is refused, not read as one without them.
        for profile in (PROFILE, CASES_PROFILE | {"schema_version": 2}, CASES_PROFILE | {"schema_version": 3}):
            self.rebind("original.jsonl", output_text(self.answers, profile=profile))
            with self.subTest(version=profile["schema_version"]), self.assertRaisesRegex(ValueError, "profile"):
                load_reference(self.task)
        for field in ("id", "query", "time_ms", "subquery_step_ms"):
            changed = deepcopy(self.original)
            changed["cases"][0]["request"][field] = "changed"
            with self.subTest(request=field), self.assertRaises(ValueError):
                checked_original(changed, self.inputs)

    def test_answer_rows_hold_request_and_result_while_stored_answers_keep_their_shape(self):
        # The line format has no syntax trees or header; the former format of the stored files keeps all of them.
        self.rebind("original.jsonl", output_text([stored_answer(row) | {"stats": STATS} for row in self.inputs]))
        with self.assertRaisesRegex(ValueError, "identity"):
            load_reference(self.task)
        self.assertEqual(checked_original(self.original, self.inputs)["results"],
                         [empty_result("case-0"), empty_result("case-1")])
        for key, value in (("raw_ast", {}), ("prepared_ast", None), ("executed_ast", "x"), ("header", [])):
            for change in ("missing", "type"):
                changed = deepcopy(self.original)
                if change == "missing":
                    changed["cases"][0].pop(key)
                else:
                    changed["cases"][0][key] = value
                with self.subTest(key=key, change=change), self.assertRaisesRegex(ValueError, "identity"):
                    checked_original(changed, self.inputs)

    def test_lost_moved_and_incomplete_original_outcomes_fail(self):
        for rows in (self.original["cases"][:-1], self.original["cases"][::-1],
                     [self.original["cases"][0]] * 2):
            with self.subTest(rows=rows), self.assertRaises(ValueError):
                checked_original(self.original | {"cases": rows}, self.inputs)
        for field in ("rows", "warnings", "infos"):
            changed = deepcopy(self.original)
            changed["cases"][0]["result"].pop(field)
            with self.subTest(field=field), self.assertRaises(ValueError):
                checked_original(changed, self.inputs)
        changed = deepcopy(self.original)
        changed["cases"][0]["result"].update(kind="error", error={"phase": "execution", "message": "ZQ=="})
        with self.assertRaises(ValueError):
            checked_original(changed, self.inputs)


class CursorPacketTests(unittest.TestCase):
    def setUp(self):
        self.groups = [{"id": f"dataset-{i}", "requests": [{"id": f"case-{i}"}]} for i in range(2)]
        self.responses = [{"dataset_id": "dataset-0"}, {"id": "case-0", "result": empty_result("case-0")},
                          {"dataset_id": "dataset-1"}, {"id": "case-1", "result": empty_result("case-1")}]

    def test_complete_interleaved_packets_pass(self):
        self.assertEqual(checked_candidate_packets(self.responses, self.groups, "cursor"),
                         {"schema_version": 1, "results": [empty_result("case-0"), empty_result("case-1")]})

    def test_fault_strings_and_operations_keep_their_independent_context(self):
        dataset = {"schema_version": 1, "series": []}
        inputs = [{"request": {"id": "next", "query": "m"}, "dataset": dataset,
                   "faults": {"m": {"message": "Ω next\n", "next_times": [100], "next_eof": True}}},
                  {"request": {"id": "seek", "query": "m"}, "dataset": dataset,
                   "faults": {"m": {"message": "seek \"failure\"", "seek_targets": [900], "seek_eof": True}}}]
        before = deepcopy(inputs)
        # One dataset with two different faults is two helper datasets.
        groups, rows = helper_packets(inputs, 17)
        self.assertEqual(groups, [{"id": "dataset-0", "requests": [inputs[0]["request"]]},
                                  {"id": "dataset-1", "requests": [inputs[1]["request"]]}])
        self.assertEqual(
            rows[0],
            {"op": "dataset", "dataset_id": "dataset-0", "page_size": 17, "dataset": dataset,
             "faults": inputs[0]["faults"]},
        )
        self.assertEqual(
            rows[2],
            {"op": "dataset", "dataset_id": "dataset-1", "page_size": 17, "dataset": dataset,
             "faults": inputs[1]["faults"]},
        )
        self.assertEqual(rows[1], {"id": "next", "expression": "6d", "dataset_id": "dataset-0"})
        self.assertEqual(rows[3], {"id": "seek", "expression": "6d", "dataset_id": "dataset-1"})
        self.assertEqual(inputs, before)

    def test_lost_reordered_misidentified_and_unsupported_packets_fail(self):
        for rows in (self.responses[:-1], self.responses[::-1],
                     [self.responses[0], self.responses[2], self.responses[1], self.responses[3]],
                     [self.responses[0], {"id": "case-0", "unsupported": "selector"}, *self.responses[2:]],
                     [self.responses[0], {"id": "case-0", "result": empty_result("case-1")}, *self.responses[2:]]):
            with self.subTest(rows=rows), self.assertRaises(ValueError):
                checked_candidate_packets(rows, self.groups, "cursor")


class AnswerStreamTests(unittest.TestCase):
    """read_answers: the --cases output is complete only with its end row, and answers return in the caller's order."""

    def setUp(self):
        self.task = directory(tempfile.mkdtemp(prefix="cases-output-falsification-", dir=scratch_root()))
        self.addCleanup(shutil.rmtree, self.task, True)
        one, two = {"schema_version": 1, "series": []}, {"schema_version": 1, "series": [{"labels": [], "points": []}]}
        # Two datasets alternate; the second "one" is an equal copy, so it shares the first one's dataset row.
        self.inputs = [{"request": {"id": ident, "query": "m", "profile": "server-default", "mode": "instant"},
                        "dataset": dataset, "faults": {}}
                       for ident, dataset in (("a", one), ("b", two), ("c", deepcopy(one)), ("d", two))]
        self.order = write_input(self.task / "inputs.jsonl", self.inputs)

    def read(self, text, **options):
        (self.task / "original.jsonl").write_text(text)
        return read_answers(self.task / "original.jsonl", self.inputs, self.order, **options)

    def test_answers_return_in_the_callers_order_although_the_file_groups_them(self):
        self.assertEqual(self.order, [0, 2, 1, 3])
        rows = [json.loads(line) for line in (self.task / "inputs.jsonl").read_text().splitlines()]
        self.assertEqual([row.get("request", {}).get("id", row["op"]) for row in rows],
                         ["dataset", "a", "c", "dataset", "b", "d"])
        answers = [answer(self.inputs[index]) for index in self.order]
        results = self.read(output_text(answers))["results"]
        self.assertEqual([result["id"] for result in results], ["a", "b", "c", "d"])
        with self.assertRaisesRegex(ValueError, "identity"):
            # Answers in the caller's order do not match a file that asked in groups.
            self.read(output_text([answer(row) for row in self.inputs]))

    def test_an_output_without_its_end_row_or_with_another_count_is_incomplete(self):
        answers = [answer(self.inputs[index]) for index in self.order]
        text = output_text(answers)
        for name, changed in (("no end row", text[:text.rindex('{"op": "end"')]),
                              ("cut in a line", text[:-3]),
                              ("one answer short", output_text(answers[:-1])),
                              ("one answer short, counted", output_text(answers[:-1], cases=3)),
                              ("end counts more", output_text(answers, cases=5)),
                              ("end counts fewer", output_text(answers, cases=3)),
                              ("count is not an integer", output_text(answers, cases=4.0)),
                              ("rows after the end", text + text.splitlines(keepends=True)[1]),
                              ("empty", ""),
                              ("header only", text.splitlines(keepends=True)[0])):
            with self.subTest(name), self.assertRaises(ValueError):
                self.read(changed)

    def test_the_header_row_is_the_header(self):
        answers = [answer(self.inputs[index]) for index in self.order]
        rows = output_text(answers).splitlines(keepends=True)
        for op in ("end", "xyz", None):
            header = CASES_PROFILE | {"op": op}
            with self.subTest(op=op), self.assertRaisesRegex(ValueError, "profile"):
                self.read(json.dumps(header) + "\n" + "".join(rows[1:]))

    def test_nothing_follows_the_end_row_and_every_row_is_an_object(self):
        answers = [answer(self.inputs[index]) for index in self.order]
        rows = output_text(answers).splitlines(keepends=True)
        for value in ("null", "0", '"end"', "[]"):
            for name, changed in (("after the end row", [*rows, value + "\n"]),
                                  ("as the header", [value + "\n", *rows[1:]]),
                                  ("as an answer", [*rows[:2], value + "\n", *rows[3:]]),
                                  ("as the end row", [*rows[:-1], value + "\n"])):
                with self.subTest(value=value, where=name), self.assertRaises(ValueError):
                    self.read("".join(changed))

    def test_zero_cases(self):
        self.inputs, self.order = [], write_input(self.task / "empty.jsonl", [])
        self.assertEqual((self.task / "empty.jsonl").read_bytes(), b"")
        self.assertEqual(self.read(output_text([]))["results"], [])
        with self.assertRaises(ValueError):
            self.read(output_text([], cases=1))

    def test_a_capture_reads_back_its_cases_in_the_given_order_with_shared_datasets(self):
        (self.task / "order.json").write_text(json.dumps([row["request"]["id"] for row in self.inputs]))
        cases = read_inputs(self.task)
        self.assertEqual(cases, self.inputs)
        self.assertIs(cases[0]["dataset"], cases[2]["dataset"])
        self.assertIs(cases[1]["dataset"], cases[3]["dataset"])
        (self.task / "order.json").write_text(json.dumps(["a", "b", "c"]))
        with self.assertRaises(ValueError):
            read_inputs(self.task)
