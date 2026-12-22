# SPDX-License-Identifier: GPL-3.0-or-later
"""The generated queries: the cases do not depend on the process, their types are right, a wrong answer is found."""
import base64
from copy import deepcopy
import dataclasses
import json
import os
import re
import subprocess
import sys
from unittest.mock import patch

import pytest

import case_lists
from difference import request_text
import generated
import generated_cases
from generated_data import DATASETS
import generated_findings_cases
import layout
import shrink

# What Prometheus says of the few generated queries that are not meant to parse.
WRONG_ON_PURPOSE = re.compile(r"error parsing regexp|unexpected colon before duration|in offset, expected number|"
                              r"for range query, must be Scalar or instant Vector")


@pytest.fixture
def engines(toolbox):
    toolbox.need("prometheus", "helpers")
    return generated.Engines(toolbox.find("prometheus")["oracle"], toolbox.find("helpers")["query"],
                             toolbox.scratch("generated"))


def test_a_case_depends_on_its_seed_and_number_only():
    code = ("import sys; sys.path[:0] = sys.argv[1:]; import generated_cases as g; "
            "print(g.digest([g.case(9, n) for n in range(300)]))")
    found = {subprocess.run([sys.executable, "-c", code, *map(str, layout.PYTHON)], capture_output=True, text=True,
                            check=True, timeout=60, env=dict(os.environ, PYTHONHASHSEED=seed)).stdout.strip()
             for seed in ("1", "2")}
    backwards = [generated_cases.case(9, number) for number in reversed(range(300))]
    assert found == {generated_cases.digest(backwards[::-1])}


def test_a_changed_generator_or_dataset_is_noticed():
    with patch.object(generated_cases, "CASES", 50):
        pinned = generated_cases.digest([generated_cases.case(generated_cases.SEED, number) for number in range(50)])
        with patch.object(generated_cases, "SHA256", pinned):
            assert len(generated_cases.cases()) == 50
            with patch.object(generated_cases, "STEPS", [250, 500]), pytest.raises(ValueError, match="other cases"):
                generated_cases.cases()
            with patch.dict(DATASETS["gauges"].wire, series=[]), pytest.raises(ValueError, match="other cases"):
                generated_cases.cases()


def test_the_datasets_are_as_a_tsdb_stores_them():
    for dataset in DATASETS.values():
        labels = [json.dumps(one["labels"]) for one in dataset.wire["series"]]
        assert len(set(labels)) == len(labels), dataset.name
        for one in dataset.wire["series"]:
            times = [point["time_ms"] for point in one["points"]]
            assert times == sorted(set(times)), dataset.name
            assert all(label["value"] for label in one["labels"]), dataset.name


def test_the_generated_queries_have_the_right_types(engines, tmp_path):
    rows = [generated_cases.case(3, number) for number in range(3000)]
    answers = case_lists.ask_oracle(engines.oracle, rows, tmp_path)
    refused, empty = {}, 0
    for row in rows:
        answer = answers[row["request"]["id"]]
        empty += answer["kind"] == "error" or not answer["rows"]
        if answer["kind"] == "error" and answer["error"]["phase"] == "construction":
            message = base64.b64decode(answer["error"]["message"]).decode()
            if not WRONG_ON_PURPOSE.search(message):
                refused[row["request"]["query"]] = message
    assert not refused
    assert empty < 0.3 * len(rows), "too few generated queries have an answer that is not empty"


def test_a_planted_wrong_answer_is_found(engines):
    ident, run_helper = "subquery-row-order-sort", case_lists.run_helper
    rows = [case for case in generated_findings_cases.cases()
            if case["request"]["id"] in (ident, "empty-subquery-timestamp")]

    def found(change):
        def changed(*arguments):
            outcomes = deepcopy(run_helper(*arguments))
            return [change(outcome) if outcome["id"] == ident else outcome for outcome in outcomes]

        with patch.object(case_lists, "run_helper", changed):
            return {name: result.parts for name, result in generated.compared(rows, engines).items() if result.parts}

    def result(outcome, **change):
        return outcome | {"result": outcome["result"] | change}

    def other_value(outcome):
        first = outcome["result"]["rows"][0]
        point = first["points"][0]
        return result(outcome, rows=[first | {"points": [point | {"float": "4059000000000000"}]},
                                     *outcome["result"]["rows"][1:]])

    def counted(outcome, *figures):
        statistics = outcome["observations"]["statistics"]
        return outcome | {"observations": outcome["observations"] | {
            "statistics": statistics | {figure: statistics[figure] + 1 for figure in figures}}}

    assert found(lambda outcome: outcome) == {}
    for change, parts in (
            (other_value, ["value: float"]),
            (lambda outcome: result(outcome, rows=outcome["result"]["rows"][:1]), ["labels of the rows"]),
            (lambda outcome: result(outcome, rows=outcome["result"]["rows"][::-1]), ["order of the rows"]),
            (lambda outcome: result(outcome, warnings=["PromQL warning: x (1:1)".encode().hex()]),
             ["extra warnings: PromQL warning: x"]),
            (lambda outcome: {"id": ident, "unsupported": b"no".hex(), "observations": outcome["observations"]},
             ["refused: no"]),
            (lambda outcome: {"id": ident, "stopped": "panicked at x.rs:1:2:\nbound"},
             ["stopped: panicked at x.rs:#:#: bound"]),
            (lambda outcome: counted(outcome, "total_queryable_samples"), ["total samples"]),
            (lambda outcome: counted(outcome, "samples_read"), ["samples read"]),
            (lambda outcome: counted(outcome, "total_queryable_samples", "samples_read", "peak_samples"),
             ["total samples", "samples read"]),
            (lambda outcome: counted(outcome, "peak_samples"), [])):
        assert found(change) == ({ident: parts} if parts else {})


def test_a_case_that_prometheus_never_answers_is_left_out(engines):
    rows = generated_findings_cases.cases()[:5]
    ids, ask = [case["request"]["id"] for case in rows], case_lists.ask_oracle

    def looping(oracle, asked, *arguments):
        if any(case["request"]["id"] == ids[3] for case in asked):
            raise subprocess.TimeoutExpired("oracle", 0)
        return ask(oracle, asked, *arguments)

    with patch.object(case_lists, "ask_oracle", looping):
        assert set(generated.compared(rows, engines)) == set(ids) - {ids[3]}


def test_the_shrinker_keeps_the_failure():
    tree, request, dataset = generated_cases.parts(2, 5510)
    request = {key: value for key, value in request.items() if key not in ("id", "query")}
    start = (tree, request, DATASETS[dataset].wire["series"])

    def wrong(state):
        """As if the engine failed for a subquery beside its own metric when 15 s has a sample."""
        query, _, series = state
        return "[" in str(query) and str(query).count("blend") == 2 and any(
            point["time_ms"] == 15000 for one in series for point in one["points"])

    assert wrong(start)
    query, asked, series = shrink.shrink(start, lambda states: [at for at, state in enumerate(states) if wrong(state)])
    assert wrong((query, asked, series))
    assert str(query) == "blend and last_over_time(blend[1s])"
    assert asked == {"profile": "server-default", "mode": "instant", "time_ms": 18000, "subquery_step_ms": 1000}
    assert [[point["time_ms"] for point in one["points"]] for one in series] == [[15000]]


def test_a_class_matches_the_requests_of_its_cases():
    made = {"generated": [generated_cases.case(generated_cases.SEED, number)
                          for number in range(generated_cases.CASES)],
            "generated_findings": generated_findings_cases.cases()}
    requests = {name: {case["request"]["id"]: request_text(case["request"], case["request"]["query"]) for case in cases}
                for name, cases in made.items()}
    for record, classes in ((case_lists.known_differences(), case_lists.descriptions()),
                            (case_lists.statistics_differences(), case_lists.descriptions(statistics=True))):
        for name in requests:
            for of, idents in record.get(name, {}).items():
                for ident in idents:
                    assert re.search(classes[of].get("request", ""), requests[name][ident]), (of, ident)


# The query helper, but it refuses every query with time().
REFUSES_TIME = """#!{python}
import json, subprocess, sys
packets = sys.stdin.read()
queries = [bytes.fromhex(json.loads(line).get("expression", "")) for line in packets.splitlines()]
done = subprocess.run([{helper!r}], input=packets, stdout=subprocess.PIPE, text=True)
for query, line in zip(queries, done.stdout.splitlines()):
    answer = json.loads(line)
    if b"time()" in query:
        answer = {{"id": answer["id"], "unsupported": b"planted".hex(), "observations": answer["observations"]}}
    print(json.dumps(answer))
sys.exit(done.returncode)
"""


def test_a_long_run_finds_and_shrinks_a_planted_defect(engines, tmp_path, capsys):
    program = tmp_path / "helper"
    program.write_text(REFUSES_TIME.format(python=sys.executable, helper=str(engines.helper)))
    program.chmod(0o755)
    planted = dataclasses.replace(engines, helper=program)
    with patch.object(case_lists, "descriptions", return_value={}):
        assert not generated.search(planted, 2, range(100), workers=2)
    shown = capsys.readouterr().out
    assert re.search(r"NO CLASS, \d+ failures \(\d shrunk\): refused: planted\n\n--- 2:\d+\n.*time\(\).*\nprofile=server-"
                     r"default, mode=instant.*\ndata:\n(  .*\n)*Prometheus:\n", shown), shown
    for request, known, shown in (("^upstream-tests ", False, "NO CLASS, "), ("^server-default ", True, "class T: ")):
        with patch.object(case_lists, "descriptions", return_value={"T": {"difference": "", "request": request}}):
            assert generated.search(planted, 2, range(100), workers=2) is known
        assert re.search(rf"^{shown}\d+ failures", capsys.readouterr().out, re.MULTILINE)
