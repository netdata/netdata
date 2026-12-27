# SPDX-License-Identifier: GPL-3.0-or-later
"""How a failing answer is described: enough to tell causes apart, nothing that depends on the data."""
import base64
from copy import deepcopy

import pytest

from compare import difference
from difference import covers, described, request_text
from query import result_base64


def b64(text):
    return base64.b64encode(text.encode()).decode()


def result(*names, value="3ff0000000000000", time=0, warnings=(), error=None, encode=b64):
    out = {"id": "a", "kind": "vector", "warnings": [encode(text) for text in warnings], "infos": [],
           "rows": [{"labels": [{"name": encode("z"), "value": encode(name)}],
                     "points": [{"time_ms": time, "kind": "float", "float": value}]} for name in names]}
    if error:
        out |= {"kind": "error", "rows": [], "error": {"kind": "execution", "phase": "execution",
                                                       "message": encode(error)}}
    return out


@pytest.mark.parametrize(("theirs", "ours", "parts"), [
    (dict(names="xy"), dict(names="x"), ["labels of the rows"]),
    (dict(names="xy"), dict(names="yx"), ["order of the rows"]),
    (dict(names="x"), dict(names="x", value="4000000000000000"), ["value: float"]),
    (dict(names="x"), dict(names="x", time=5), ["points"]),
    (dict(names="x"), dict(names="", error='no "a" at 5 (1:7)'), ["an error for the answer: no _ at #"]),
    (dict(names="", error="no"), dict(names="x"), ["an answer for the error: no"]),
    (dict(names="", error="no"), dict(names="", error="never"), ["another error: never | Prometheus: no"]),
    (dict(names="", error="no (1:2)"), dict(names="", error="no (1:3)"), ["details of the error: no"]),
    (dict(names="x", warnings=['of "m" (1:1)']), dict(names="x", warnings=['of "m" (1:9)']),
     ["place of the warnings: of _"]),
    (dict(names="x", warnings=['of "m", 1 sample from 2020-01-01T00:00:01Z (1:1)']),
     dict(names="x", warnings=['of "m", 2 sample from 2020-01-01T00:00:02Z (1:1)']),
     ["details of the warnings: of _, # sample from #"]),
    (dict(names="x", warnings=["one (1:1)"]), dict(names="x", warnings=["two (1:1)"]),
     ["extra warnings: two", "missing warnings: one"]),
    (dict(names="", error="no", warnings=["one (1:1)"]), dict(names="", error="no"),
     ["missing warnings beside the error: one"]),
])
def test_each_kind_of_difference_has_its_words(theirs, ours, parts):
    def built(of, encode):
        return result(*of["names"], **{key: item for key, item in of.items() if key != "names"}, encode=encode)

    reference, outcome = built(theirs, b64), {"id": "a", "result": built(ours, lambda text: text.encode().hex())}
    paths, _ = difference(reference, deepcopy(result_base64(outcome["result"])), exact_numeric=True, ordered=True)
    assert paths, "the comparison itself finds no difference"
    assert described(reference, outcome, paths) == parts


def test_a_start_time_is_a_value_not_a_point_in_time():
    reference, paths = result("x"), ["row[0].point[0].start_time_ms", "row[0].point[0].time_ms"]
    assert described(reference, {"id": "a", "result": result("x", encode=lambda text: text.encode().hex())},
                     paths) == ["points", "value: start_time_ms"]


def test_a_class_covers_a_failure_only_when_every_part_matches():
    entry = {"difference": "^place of the ", "request": r"^server-default .*\["}
    assert covers(entry, ["place of the infos: a", "place of the warnings: b"])
    assert not covers(entry, ["place of the infos: a", "value: float"])
    assert not covers(entry, [])
    assert not covers({}, ["value: float"])
    for profile, query, covered in (("server-default", "m[5s]", True), ("server-default", "m", False),
                                    ("upstream-tests", "m[5s]", False)):
        request = request_text({"profile": profile, "mode": "range"}, query)
        assert covers(entry, ["place of the infos: a"], request) is covered
