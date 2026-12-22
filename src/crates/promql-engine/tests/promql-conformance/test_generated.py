# SPDX-License-Identifier: GPL-3.0-or-later
"""The generated queries: the cases do not depend on the process, and their types are right."""
import base64
import json
import os
import re
import subprocess
import sys
from unittest.mock import patch

import pytest

import case_lists
import generated_cases
from generated_data import DATASETS
import generated_findings_cases
import layout

# What Prometheus says of the few generated queries that are not meant to parse.
WRONG_ON_PURPOSE = re.compile(r"error parsing regexp|unexpected colon before duration|in offset, expected number|"
                              r"for range query, must be Scalar or instant Vector")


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


def test_the_generated_queries_have_the_right_types(toolbox, tmp_path):
    rows = [generated_cases.case(3, number) for number in range(3000)]
    toolbox.need("prometheus")
    answers = case_lists.ask_oracle(toolbox.find("prometheus")["oracle"], rows, tmp_path)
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


def test_a_class_matches_the_queries_of_its_cases():
    queries = {name: {case["request"]["id"]: case["request"]["query"] for case in made} for name, made in (
        ("generated", map(lambda number: generated_cases.case(generated_cases.SEED, number),
                          range(generated_cases.CASES))),
        ("generated_findings", generated_findings_cases.cases()))}
    for record, classes in ((case_lists.known_differences(), case_lists.descriptions()),
                            (case_lists.statistics_differences(), case_lists.descriptions(statistics=True))):
        for name in queries:
            for of, idents in record.get(name, {}).items():
                for ident in idents:
                    assert re.search(classes[of].get("query", ""), queries[name][ident]), (of, ident)
