# SPDX-License-Identifier: GPL-3.0-or-later
"""Make a failing generated case smaller while it fails in the same way.

A state is (tree, request, series): a query_tree.Node, a request without id and query, and the series of a dataset in
the case format. shrink() knows nothing of the engines: the caller's `fails` says which states still fail.
"""
from generated_cases import (ARITHMETIC, CALENDAR, COMPARE, COUNTER, FOLDS, HISTOGRAM, LIMITS, MATH, OVER_TIME, SETS)
from query_tree import Node

# How many states `fails` is asked about at once.
BATCH = 100
NUMBERS = ["1", "0", "2", "0.5"]
# Within a family the plainest member comes first; a member is replaced only by one before it.
FAMILIES = {name: family for family in (
    [*MATH, *CALENDAR], ["last_over_time", "sum_over_time", "rate", *OVER_TIME, *COUNTER], ["sort", "sort_desc"],
    HISTOGRAM, ["clamp_min", "clamp_max"], ["time", "pi", "start", "end", "step", "range"], FOLDS,
    ["topk", "bottomk", *LIMITS, "quantile"], ARITHMETIC, COMPARE, SETS) for name in reversed(family)}
OPTIONS = ("offset", "at", "late", "ext", "bool", "step", "fill", "group", "on", "by")


def shrink(state, fails):
    """The smallest failing state found from `state`; `fails(states)` returns the positions of those that fail."""
    def steps(size):
        yield lambda state: ((tree, *state[1:]) for tree in trees(state[0]))
        yield lambda state: ((state[0], request, state[2]) for request in requests(state[1]))
        yield lambda state: ((*state[:2], series) for series in datasets(state[2], size))

    before = None
    while before != measure(state):
        before = measure(state)
        for size in (2, 4, 16):
            for step in steps(size):
                state = _reduce(state, step, fails)
    return state


def _reduce(state, step, fails):
    while True:
        smaller = {measure(other): other for other in step(state)}
        ranked = [smaller[size] for size in sorted(smaller) if size < measure(state)]
        for at in range(0, len(ranked), BATCH):
            failing = fails(ranked[at:at + BATCH])
            if failing:
                state = ranked[at + min(failing)]
                break
        else:
            return state


def measure(state):
    """What makes a state larger, the most important first; it ends with the state's text, so states never tie."""
    tree, request, series = state
    nodes = list(tree.walk())
    options = sum(1 + (len(node.a[key][1]) if key in ("on", "group", "by") else 0)
                  for node in nodes for key in OPTIONS if node.a.get(key))
    options += sum(len(node.a.get("match", ())) for node in nodes)
    ranks = sum(_rank(node) for node in nodes)
    steps = 0 if request["mode"] == "instant" else 1 + (request["end_ms"] - request["start_ms"]) // request["step_ms"]
    # Which profile a failure needs matters as much as its query.
    settings = 2 * (request["profile"] == "upstream-tests") + 2 * ("delayed_name_removal" in request)
    text = str(tree)
    return (len(nodes) + settings, options, ranks, len(text), steps + ("lookback_ms" in request), len(series),
            sum(len(one["points"]) for one in series), text, str(sorted(request.items())),
            str([(one["labels"], [point["time_ms"] for point in one["points"]]) for one in series]))


def _rank(node):
    if node.k == "num":
        return NUMBERS.index(node.a["text"]) if node.a["text"] in NUMBERS else len(NUMBERS)
    name = node.a.get("f") or node.a.get("op")
    return FAMILIES[name].index(name) if name in FAMILIES else 0


def trees(node):
    """The query with one change at one place."""
    yield from _variants(node)
    for index, kid in enumerate(node.kids):
        for other in trees(kid):
            yield node.copy([*node.kids[:index], other, *node.kids[index + 1:]])


def _variants(node):
    a, inside = node.a, [other for other in node.walk() if other is not node]
    yield from (other for other in inside if other.t == node.t)
    # A plain part of the same type in the place of the whole.
    source = next(({key: other.a[key] for key in ("name", "match") if key in other.a}
                   for other in [node, *inside] if other.k in ("sel", "mat")), None)
    if node.t == "V":
        if source and node.k != "sel":
            yield Node("sel", "V", **source)
        yield Node("call", "V", [Node("num", "S", text="1")], f="vector")
    elif node.t == "S":
        yield from (Node("num", "S", text=text) for text in NUMBERS)
    elif node.k == "sub" and source:
        yield Node("mat", "M", **source, range=a["range"])
    # An option left out, or one label of it, or made plain.
    for key in OPTIONS:
        if a.get(key):
            yield node.copy(drop=("on", "group") if key == "on" else (key,))
    for key in ("on", "group", "by"):
        if a.get(key):
            word, names = a[key]
            yield from (node.copy(**{key: (word, names[:at] + names[at + 1:])}) for at in range(len(names)))
    for key in ("match", "fill"):
        items = a.get(key, [])
        yield from (node.copy(**{key: items[:at] + items[at + 1:]}) for at in range(len(items)))
    for key, plain in (("offset", ("1s", "-1s")), ("step", ("1s",)), ("range", ("1s", "2s", "5s"))):
        if a.get(key):
            yield from (node.copy(**{key: value}) for value in plain)
    key = "f" if node.k == "call" else "op"
    if a.get(key) in FAMILIES:
        yield from (node.copy(**{key: other}) for other in FAMILIES[a[key]][:3])
    if len(node.kids) > 1:
        if node.k == "call":
            yield node.copy(node.kids[:-1])
        if node.k == "agg":
            yield Node("agg", "V", [node.kids[1]], op="sum", by=a.get("by"))


def requests(request):
    if request["profile"] == "upstream-tests":
        yield {key: value for key, value in request.items() if key != "delayed_name_removal"} | {
            "profile": "server-default"}
    for key in ("delayed_name_removal", "lookback_ms"):
        if key in request:
            yield {name: value for name, value in request.items() if name != key}
    if request["mode"] == "range":
        times = range(request["start_ms"], request["end_ms"] + 1, request["step_ms"])
        rest = {key: value for key, value in request.items() if key not in ("start_ms", "end_ms", "step_ms")}
        yield from (rest | {"mode": "instant", "time_ms": time} for time in times)
        for size in {len(times) // 2, len(times) - 1, 2} - {0}:
            yield request | {"end_ms": times[min(size, len(times)) - 1]}
            yield request | {"start_ms": times[-min(size, len(times))], "end_ms": times[-1]}


def datasets(series, size):
    """The series without some of them, and with a part of the points of one left out: one part in `size`."""
    half = len(series) // 2
    if half:
        yield series[:half]
        yield series[half:]
        yield from (series[:at] + series[at + 1:] for at in range(len(series)))
    for at, one in enumerate(series):
        points, length = one["points"], max(1, len(one["points"]) // size)
        for first in range(0, len(points), length):
            if len(points) > length:
                left = one | {"points": points[:first] + points[first + length:]}
                yield [*series[:at], left, *series[at + 1:]]
