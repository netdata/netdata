# SPDX-License-Identifier: GPL-3.0-or-later
"""Random typed PromQL queries with their requests: case(seed, number) depends on nothing but its arguments.

The generator builds a query as a tree of typed parts (query_tree.Node) over one of the datasets of generated_data.
Beside each vector it carries what it expects of the values (Vec), to choose arguments that give an answer: join keys
that both sides have, buckets under histogram_quantile, thresholds near the samples. Some choices ignore this on
purpose. About three of four cases have an answer that is not empty.

A case must be the same with every Python version: Dice uses only random.Random(int).random(), whose sequence Python
guarantees, and nothing may follow the order of a set.
"""
import functools
import hashlib
import json
import random
import re

from generated_data import DATASETS
import layout
from query_tree import Node

# The permanent case list `generated` is the first CASES cases of SEED; the digest binds the ids to their meaning.
SEED, CASES = 2, 20000
SHA256 = "88ea08081b4b74eb4448e6fa8bc338d2c895329e633a6dac6a996b9995b7c0fe"

MATH = ("abs acos acosh asin asinh atan atanh ceil cos cosh deg exp floor ln log10 log2 rad sgn sin sinh sqrt tan "
        "tanh").split()
CALENDAR = "day_of_month day_of_week day_of_year days_in_month hour minute month year".split()
COUNTER = "rate increase irate delta idelta resets changes".split()
OVER_TIME = ("avg_over_time count_over_time last_over_time first_over_time max_over_time min_over_time "
             "present_over_time stddev_over_time stdvar_over_time sum_over_time deriv mad_over_time "
             "ts_of_first_over_time ts_of_last_over_time ts_of_max_over_time ts_of_min_over_time quantile_over_time "
             "predict_linear double_exponential_smoothing absent_over_time").split()
HISTOGRAM = "histogram_avg histogram_count histogram_stddev histogram_stdvar histogram_sum".split()
BUCKETS = "histogram_quantile histogram_fraction histogram_quantiles".split()
SORT = "sort sort_desc sort_by_label sort_by_label_desc".split()
LABEL = "label_replace label_join".split()
OTHER = "absent clamp clamp_max clamp_min round timestamp start_timestamp vector info".split()
CLOCK = "time pi start end step range".split()
TO_SCALAR = "scalar max_of min_of".split()
FUNCTIONS = {*MATH, *CALENDAR, *COUNTER, *OVER_TIME, *HISTOGRAM, *BUCKETS, *SORT, *LABEL, *OTHER, *CLOCK, *TO_SCALAR}
# The range functions that answer histograms for histograms.
KEEP_HISTOGRAMS = ("rate increase irate delta idelta last_over_time first_over_time sum_over_time "
                   "avg_over_time").split()
# The range functions whose values are near the samples.
LIKE_SAMPLES = "last_over_time first_over_time avg_over_time min_over_time max_over_time quantile_over_time".split()

FOLDS = "sum avg min max count group stddev stdvar".split()
AGGREGATIONS = [*FOLDS, *"topk bottomk quantile count_values".split()]
LIMITS = "limitk limit_ratio".split()
ARITHMETIC = "+ - * / % ^ atan2".split()
COMPARE = "== != < > <= >=".split()
TRIMS = [">/", "</"]
SETS = "and or unless".split()

RANGES = [500, 1000, 1500, 2000, 3000, 4000, 5000, 7000, 10000, 15000, 30000]
STEPS = [250, 500, 1000, 1000, 1700, 3000, 5000, 7000]
# The largest number of evaluations of one selector: steps times the steps of the subqueries around it.
EVALUATIONS = 1500
# A query stops growing at this many vectors and scalars.
PARTS = 14


@functools.cache
def experimental():
    """The functions that only the profile upstream-tests has; checks that the generator knows every function."""
    source = (layout.CRATE / "src/frontend/functions.rs").read_text()
    table = dict(re.findall(r'name: "(\w+)",[^}]*?experimental: (true|false)', source))
    if table.keys() != FUNCTIONS:
        raise ValueError(f"src/frontend/functions.rs and generated_cases.py have different functions: "
                         f"{sorted(table.keys() ^ FUNCTIONS)}")
    return {name for name, flag in table.items() if flag == "true"}


class Dice:
    def __init__(self, seed, number):
        digest = hashlib.sha256(f"{seed}:{number}".encode()).digest()
        self.roll = random.Random(int.from_bytes(digest, "big")).random

    def chance(self, probability):
        return self.roll() < probability

    def pick(self, items):
        return items[int(self.roll() * len(items))]

    def weighted(self, pairs):
        # No sum(): from Python 3.12 it rounds a sum of floats in another way.
        total = 0
        for _, weight in pairs:
            total += weight
        left = self.roll() * total
        for item, weight in pairs:
            left -= weight
            if left < 0:
                return item
        return pairs[-1][0]

    def subset(self, items, probability=0.5):
        return [item for item in items if self.roll() < probability]


class Vec:
    """A vector expression (node) with what the generator expects of it: label names, kind and typical values."""
    __slots__ = ("kind", "labels", "node", "typical")

    def __init__(self, node, labels, kind, typical=()):
        self.node, self.labels, self.kind, self.typical = node, list(labels), kind, typical

    @property
    def nameless(self):
        return [name for name in self.labels if name != "__name__"]


def num(value):
    return Node("num", "S", text=str(value))


def call(name, *arguments):
    return Node("call", "S" if name in CLOCK or name in TO_SCALAR else "V", arguments, f=name)


def binary(left, op, right, **attributes):
    return Node("bin", "S" if left.t == right.t == "S" else "V", [left, right], op=op, **attributes)


def fold(op, *arguments, by=None):
    return Node("agg", "V", arguments, op=op, **({"by": by} if by else {}))


def millis(time):
    return f"{time // 1000}s" if time % 1000 == 0 else f"{time}ms"


class Maker:
    """Makes one query. Every method draws from the dice; the order of the draws is part of a case's identity."""

    def __init__(self, dice, dataset, upstream, ranged, steps):
        self.d, self.data, self.upstream, self.ranged, self.steps = dice, dataset, upstream, ranged, steps
        self.metrics = dataset.metrics
        self.labels = sorted({name for metric in self.metrics for name in metric.labels})
        self.histograms = [m for m in self.metrics if m.kind in ("hist", "mixed")]
        self.floats = [m for m in self.metrics if m.kind != "hist"]
        self.classics = [m for m in self.metrics if m.kind == "classic"]
        self.parts = 0

    # -- modifiers --------------------------------------------------------------------------------------------------

    def duration(self, time, offset=False):
        d = self.d
        if d.chance(0.04):
            half = time // 2
            text = d.pick([f"{millis(half)} + {millis(time - half)}", f"{millis(half)} * 2",
                           f"{millis(time * 2)} / 2", f"{time / 1000}"])
            return f"({text})" if offset and " " in text else text
        if self.ranged and not offset and d.chance(0.015):
            return d.pick(["step()", "range() + 1s", "step() * 2", "step() + 1s"])
        return f"{time / 1000:g}" if d.chance(0.05) else millis(time)

    def when(self, scale=1.0):
        """offset and @, as attributes."""
        d, a = self.d, {}
        if d.chance(0.12 * scale):
            time = d.pick([300, 500, 1000, 1000, 2000, 3000, 5000, 10000])
            a["offset"] = ("-" if d.chance(0.4) else "") + self.duration(time, offset=True)
        if d.chance(0.13 * scale):
            if d.chance(0.35):
                a["at"] = d.pick(["start()", "end()"])
            else:
                whole, half, beyond = d.pick(range(1, 42)), d.pick(range(1, 80)) / 2, d.pick([0, 45, 100])
                second = d.weighted([(whole, 6), (half, 3), (beyond, 1)])
                a["at"] = f"{self.data.base // 1000 + second:.12g}"
            a["late"] = d.chance(0.5)
        return a

    def matchers(self, metric):
        d = self.d
        if not d.chance(0.25):
            return []
        name = d.pick(metric.labels)
        value = d.pick(sorted({one.labels[name] for one in self.data.series
                               if one.name == metric.name and name in one.labels}))
        return [d.weighted([((name, "=", value), 5), ((name, "!=", value), 4), ((name, "=~", value + "|zz"), 2),
                            ((name, "!~", value[0] + ".*"), 2), ((name, "=~", ".+"), 1), ((name, "=", ""), 1),
                            ((name, "!=", ""), 1), (("nope", "=", ""), 0.5)])]

    # -- selectors --------------------------------------------------------------------------------------------------

    def source(self, want):
        """What a selector selects: (attributes, labels, kind, typical values)."""
        d = self.d
        likely = {"hist": self.histograms, "classic": self.classics, "float": self.floats}.get(want)
        m = d.pick(self.metrics if d.chance(0.08) else likely or self.metrics)
        if len(self.metrics) > 1 and d.chance(0.05):
            other = d.pick([one for one in self.metrics if one is not m])
            labels = ["__name__", *m.labels, *(name for name in other.labels if name not in m.labels)]
            return ({"match": [("__name__", "=~", f"{m.name}|{other.name}")]}, labels,
                    m.kind if m.kind == other.kind else "mixed", m.typical)
        if d.chance(0.01):
            return {"name": "nonexistent"}, [], "float", [1]
        return {"name": m.name, "match": self.matchers(m)}, m.labels, m.kind, m.typical

    def selector(self, want="any", source=None):
        a, labels, kind, typical = source or self.source(want)
        a = a | self.when()
        if self.upstream and self.d.chance(0.04):
            a["ext"] = "smoothed" if self.d.chance(0.75) else "anchored"
        return Vec(Node("sel", "V", **a), labels, kind, typical)

    def matrix(self, depth, want="any", source=None, ext=()):
        """A range vector; `ext` are the modifiers its function accepts."""
        d = self.d
        if source is None and depth > 0 and d.chance(0.33 if self.steps < 40 else 0.15):
            return self.subquery(depth - 1, want)
        a, labels, kind, typical = source or self.source(want)
        a = a | self.when() | {"range": self.duration(d.pick(RANGES))}
        if ext and self.upstream and d.chance(0.35):
            a["ext"] = d.pick(ext)
        node = Node("mat", "M", **a)
        return Vec(Node("par", "M", [node]) if d.chance(0.03) else node, labels, kind, typical)

    def subquery(self, depth, want):
        d = self.d
        length = d.pick([1000, 2000, 3000, 5000, 5000, 8000, 10000, 20000])
        step = d.pick([None, None, 500, 1000, 1000, 1500, 2000, 3000, 7000])
        # A subquery without a step has the one of the request, which is 1 s or more.
        while self.steps * (length / (step or 1000)) > EVALUATIONS:
            length //= 2
            if length < 1000:
                length = step = 1000
                break
        outer, self.steps = self.steps, self.steps * max(1, length // (step or 1000))
        if d.chance(0.12):      # often a subquery directly inside this one
            inner = self.v_range(max(depth, 1), "float" if want == "any" else want)
        else:
            inner = self.vector(depth, want)
        self.steps = outer
        a = {"range": self.duration(length), "step": step and self.duration(step)} | self.when(1.5)
        return Vec(Node("sub", "M", [inner.node], **a), inner.labels, inner.kind, inner.typical)

    # -- scalars and strings ----------------------------------------------------------------------------------------

    def number(self, typical=()):
        d = self.d
        if typical and d.chance(0.7):
            return num(d.pick(typical))
        return num(d.weighted([("0", 2), ("1", 3), ("2", 3), ("0.5", 3), ("5", 2), ("10", 2), ("-1", 2), ("100", 1),
                               ("-0.25", 1), ("1e3", 0.5), ("NaN", 0.4), ("Inf", 0.4), ("-Inf", 0.3), ("0x10", 0.2)]))

    def scalar(self, depth, typical=()):
        d = self.d
        self.parts += 1
        if depth <= 0 or self.parts > PARTS or d.chance(0.45):
            return self.number(typical)
        plan = d.weighted([("clock", 9 if self.upstream else 3), ("scalar", 6), ("binary", 3), ("neg", 0.5),
                           ("par", 0.5), ("two", 3 if self.upstream else 0)])
        if plan == "clock":
            return call(d.pick(CLOCK if self.upstream else CLOCK[:2]))
        if plan == "two":
            return call(d.pick(["max_of", "min_of"]), self.scalar(depth - 1), self.scalar(depth - 1))
        if plan == "scalar":
            return self.one_value(depth - 1)
        if plan == "binary":
            a = {"op": d.pick(COMPARE), "bool": True} if d.chance(0.25) else {"op": d.pick(ARITHMETIC)}
            return binary(self.scalar(depth - 1), right=self.scalar(depth - 1), **a)
        return Node(plan, "S", [self.scalar(depth - 1)], **({"op": d.pick("-+")} if plan == "neg" else {}))

    def one_value(self, depth):
        """scalar(V) with a V that is likely to hold one series."""
        d = self.d
        if d.chance(0.45):
            a, *_ = self.source("float")
            if "name" in a and a["name"] != "nonexistent":
                one = d.pick([one for one in self.data.series if one.name == a["name"]])
                a["match"] = [(name, "=", value) for name, value in sorted(one.labels.items())]
            a = a | self.when(1.5)
            if d.chance(0.35):
                a["range"] = self.duration(d.pick(RANGES))
                stable = [f for f in [*COUNTER, *OVER_TIME[:10]] if f not in experimental()]
                return call("scalar", call(d.pick(stable), Node("mat", "M", **a)))
            return call("scalar", Node("sel", "V", **a))
        if d.chance(0.75):
            inner = self.vector(depth - 1, "float").node
            return call("scalar", fold(d.pick(FOLDS), inner))
        return call("scalar", self.vector(depth, "float").node)

    def string(self, options):
        node = Node("str", "T", text=self.d.pick(options))
        return Node("par", "T", [node]) if self.d.chance(0.02) else node

    def quantile(self, depth):
        if self.d.chance(0.3):
            return self.scalar(depth, [0.5, 0.9])
        return num(self.d.pick(["0", "0.1", "0.5", "0.5", "0.9", "0.99", "1", "-1", "1.5", "NaN"]))

    def factor(self, depth):
        """A smoothing or trend factor; 0 and 1 are errors."""
        if self.d.chance(0.93):
            return num(self.d.pick(["0.1", "0.3", "0.5", "0.9"] * 4 + ["0", "1"]))
        return self.scalar(depth, [0.5])

    # -- vectors ----------------------------------------------------------------------------------------------------

    def vector(self, depth, want="any"):
        """A vector that likely holds what is wanted: any, float, hist or classic."""
        d = self.d
        self.parts += 1
        if depth <= 0 or self.parts > PARTS or d.chance(0.1):
            return self.selector(want)
        if want == "any" and self.histograms and d.chance(0.35):
            want = "hist"
        if want == "classic":
            return self.classic(depth)
        upstream = self.upstream
        plans = [("range", 24), ("aggregate", 22), ("scalar_operand", 11), ("two_vectors", 14), ("set", 6),
                 ("label", 6), ("sign", 1.5), ("parentheses", 2.5), ("sort", 4.5 if upstream else 2.5),
                 ("limit", 2 if upstream else 0),
                 ("info", (6 if self.data.name == "info" else 0.7) if upstream else 0)]
        if want != "hist":
            plans += [("math", 8), ("clamp", 4), ("calendar", 3), ("timestamp", 3), ("absent", 2), ("vector", 2.5),
                      ("histogram", 16 if self.histograms or self.classics else 0.8)]
        return getattr(self, "v_" + d.weighted(plans))(depth - 1, want)

    def v_range(self, depth, want):
        d, upstream = self.d, self.upstream
        if want == "hist":
            f = d.pick([*KEEP_HISTOGRAMS, "rate", "increase"])
        else:
            new = [f for f in OVER_TIME if f in experimental()]
            f = d.weighted([(d.pick(COUNTER), 5), (d.pick(OVER_TIME), 8), (d.pick(new), 5 if upstream else 0)])
        if f in experimental() and not upstream:
            f = d.pick(["rate", "max_over_time", "quantile_over_time"])
        ext = {"rate": ("anchored", "smoothed"), "increase": ("anchored", "smoothed"),
               "delta": ("anchored", "smoothed"), "resets": ("anchored",), "changes": ("anchored",)}
        # The other functions refuse both modifiers; now and then they get one.
        ext = ext.get(f, ("anchored",) if d.chance(0.05) else ())
        m = self.matrix(depth, "hist" if want == "hist" else
                        "any" if f in COUNTER or f == "count_over_time" else "float", ext=ext)
        if f == "absent_over_time":
            return Vec(call(f, m.node), [], "float")
        arguments = [m.node]
        if f == "quantile_over_time":
            arguments.insert(0, self.quantile(depth))
        elif f == "predict_linear":
            arguments.append(self.scalar(depth, [1, 5, -3]))
        elif f == "double_exponential_smoothing":
            arguments += [self.factor(depth), self.factor(depth)]
        return Vec(call(f, *arguments), m.labels if f in ("last_over_time", "first_over_time") else m.nameless,
                   m.kind if f in KEEP_HISTOGRAMS else "float", m.typical if f in LIKE_SAMPLES else ())

    def grouping(self, labels):
        """A by or without clause, or None, and the labels that it leaves."""
        d = self.d
        if d.chance(0.3):
            return None, []
        mine = d.subset(labels, 0.45)
        if d.chance(0.06):
            mine.append("nope")
        if d.chance(0.06) and "__name__" not in mine:
            mine.append("__name__")
        if d.chance(0.65):
            return ("by", mine), [name for name in mine if name in labels]
        return ("without", mine), [name for name in labels if name not in mine and name != "__name__"]

    def grouped(self, op, inner, depth, grouping=None):
        d = self.d
        by, labels = grouping or self.grouping(inner.labels)
        kind, arguments = inner.kind if op in ("sum", "avg") else "float", [inner.node]
        if op == "count_values":
            name = d.pick(["value", "value", "v", *(inner.labels or ["x"]), "__name__"])
            arguments.insert(0, self.string([name]))
            labels = [*labels, name]
        elif op == "quantile":
            arguments.insert(0, self.quantile(0) if d.chance(0.65) else self.parameter(depth, [0.5, 0.9]))
        elif op in ("topk", "bottomk", *LIMITS):
            fixed, typical = ("0.3 0.5 0.8 -0.5 1 -1 0 1.5", [0.5, -0.4]) if op == "limit_ratio" else (
                "0 1 1 2 2 3 5", [1, 2, 3])
            arguments.insert(0, num(d.pick(fixed.split())) if d.chance(0.65) else self.parameter(depth, typical))
            labels, kind = inner.labels, inner.kind if op in LIMITS else "float"
        return Vec(fold(op, *arguments, by=by), labels, kind, inner.typical)

    def parameter(self, depth, typical):
        """A scalar expression as an aggregation's parameter; it often varies over the steps."""
        d = self.d
        plan = d.weighted([("scalar", 4), ("count", 2), ("clock", 2), ("any", 2)])
        if plan == "scalar":
            if d.chance(0.6):
                return binary(self.one_value(min(depth, 1)), "%", num(d.pick([2, 3, 5])))
            return self.one_value(min(depth, 1))
        if plan == "count":
            inner = self.selector().node
            return call("scalar", fold(d.pick(["count", "group"]), inner))
        if plan == "clock":
            return binary(call("time"), "%", num(d.pick([2, 3, 4])))
        return self.scalar(2, typical)

    def v_aggregate(self, depth, want):
        if want == "hist":
            op = self.d.pick(["sum", "sum", "avg"])
        else:
            op = self.d.pick([*AGGREGATIONS, *(LIMITS if self.upstream else [])])
            want = "any" if op in ("sum", "avg", "count", "group", "count_values", *LIMITS) else "float"
        return self.grouped(op, self.vector(depth, want), depth)

    def v_limit(self, depth, want):
        return self.grouped(self.d.pick(LIMITS), self.vector(depth, want), depth)

    def v_scalar_operand(self, depth, want):
        d, v = self.d, self.vector(depth, want)
        if v.kind == "hist" and not d.chance(0.12):
            op = d.pick(["*", "*", "/", *TRIMS])
            s = self.scalar(depth, [2, 0.5])
            left, right = (s, v.node) if op == "*" and d.chance(0.4) else (v.node, s)
            return Vec(binary(left, op, right), v.nameless, "hist")
        a = {"op": d.pick([*ARITHMETIC, *(TRIMS if d.chance(0.05) else [])])}
        s = self.scalar(depth, v.typical)
        filters = False
        if d.chance(0.45):
            a = {"op": d.pick(COMPARE)}
            filters = not d.chance(0.45)
            if not filters:
                a["bool"] = True
        left, right = (v.node, s) if d.chance(0.7) else (s, v.node)
        return Vec(binary(left, right=right, **a), v.labels if filters else v.nameless, "float",
                   v.typical if filters else ())

    def operator(self, left, right):
        """An operator for two vectors with its bool, and the kind of its result."""
        d, kinds = self.d, (left.kind == "hist", right.kind == "hist")
        if any(kinds) and not d.chance(0.12):
            op = d.pick({(True, True): ["+", "+", "-", "==", "!="], (True, False): ["*", "/", *TRIMS],
                         (False, True): ["*"]}[kinds])
        else:
            op = d.pick([*ARITHMETIC, *COMPARE])
        return ({"op": op} | ({"bool": True} if op in COMPARE and d.chance(0.5) else {}),
                "hist" if any(kinds) and op not in COMPARE else "float")

    def variation(self, source, depth):
        """A vector that keeps the labels of one source."""
        d = self.d
        plan = d.weighted([("plain", 4), ("range", 4), ("math", 1), ("scale", 1), ("sub", 1 if depth > 0 else 0)])
        if plan in ("plain", "math", "scale"):
            v = self.selector(source=source)
            if plan == "math":
                return Vec(call(d.pick(["abs", "ceil", "sgn", "floor"]), v.node), v.labels, "float")
            if plan == "scale":
                return Vec(binary(v.node, "*", num(d.pick([2, 0.5, -1]))), v.labels, v.kind)
            return v
        _, labels, kind, _ = source
        f = d.pick(["rate", "increase", "last_over_time", "sum_over_time", "avg_over_time",
                    *([] if kind in ("hist", "mixed") else ["max_over_time", "min_over_time", "count_over_time"])])
        if plan == "sub":
            inner = self.selector(source=source).node
            step = d.pick([None, "1s", "2s"])
            m = Node("sub", "M", [inner], range=self.duration(d.pick([2000, 5000])), step=step, **self.when())
        else:
            m = self.matrix(0, source=source, ext=("anchored", "smoothed") if f in ("rate", "increase") else ()).node
        return Vec(call(f, m), labels, kind if f in KEEP_HISTOGRAMS else "float")

    def v_two_vectors(self, depth, want):
        d = self.d
        plan = d.weighted([("same", 4), ("keys", 3), ("many", 4), ("wild", 1)])
        a, group = {}, None
        if plan == "same":          # one source on both sides
            source = self.source(want)
            left, right = self.variation(source, depth), self.variation(source, depth)
            if d.chance(0.35):
                grouping = self.grouping(left.labels)
                left = self.grouped(d.pick(["sum", "avg"]), left, 0, grouping)
                right = self.grouped(d.pick(["sum", "avg"]), right, 0, grouping)
            labels = left.nameless
            on = d.weighted([(None, 5), (("on", labels), 3), (("ignoring", d.subset(["nope", "__name__"])), 2)])
        elif plan == "keys":        # both sides aggregated to the same labels
            labels = d.subset(self.labels, 0.4)
            left, right = (
                self.grouped(d.pick(["sum", "avg", "max", "min", "count"]) if want != "hist" else "sum",
                             self.vector(depth - 1, want), 0,
                             (("by", labels) if labels or d.chance(0.5) else None, labels)) for _ in range(2))
            on = d.weighted([(None, 4), (("on", labels), 4), (("ignoring", []), 1), (("on", [*labels, "nope"]), 1)])
        elif plan == "many":        # many series on one side, one for each key on the other
            left = self.vector(depth - 1, want)
            labels = left.nameless
            small = [m for m in self.metrics
                     if set(m.labels) < set(labels) or m.name.endswith(("_meta", "_info"))]
            extra = []
            if small and d.chance(0.45):
                m = d.pick(small)
                key = [name for name in m.labels if name in labels]
                extra = [name for name in m.labels if name not in labels]
                right = self.variation(({"name": m.name}, m.labels, m.kind, m.typical), 0)
            else:
                key = d.subset(labels)
                right = self.grouped(d.pick(["sum", "max", "count", "avg"]), self.vector(depth - 1, "float"), 0,
                                     (("by", key) if key else None, key))
            on = ("on", key) if d.chance(0.8) else ("ignoring", [name for name in labels if name not in key])
            include = extra if d.chance(0.6) else d.subset([*self.labels, "nope"], 0.15)
            group, labels = ("group_left", include), [*labels, *include]
        else:                       # no plan
            left, right = self.vector(depth, want), self.vector(depth, want)
            labels = left.nameless
            on = d.weighted([(None, 2), (("on", d.subset(self.labels)), 2), (("ignoring", d.subset(self.labels)), 2)])
            if on and d.chance(0.4):
                group = (d.pick(["group_left", "group_right"]), d.subset(self.labels, 0.2))
        operator, kind = self.operator(left, right)
        if on:
            a["on"] = on
        if group:
            if plan == "many" and d.chance(0.4) and kind == "float":
                left, right, group = right, left, ("group_right", group[1])
            if on[0] == "on":
                group = (group[0], [name for name in group[1] if name not in on[1]])
            a["group"] = group
        if self.upstream and d.chance(0.25):
            value = d.pick(["0", "1", "-2.5", "NaN", "5"])
            a["fill"] = d.pick([[("fill", value)], [("fill_left", value)], [("fill_right", value)],
                                [("fill_left", value), ("fill_right", "7")]])
        return Vec(binary(left.node, right=right.node, **operator, **a), dict.fromkeys(labels), kind)

    def v_set(self, depth, want):
        d = self.d
        if d.chance(0.5):
            source = self.source(want)
            left, right = self.variation(source, depth), self.variation(source, depth)
            if d.chance(0.4):
                value = self.number(right.typical)
                right = Vec(binary(right.node, d.pick(COMPARE), value), right.labels, right.kind)
        else:
            left, right = self.vector(depth, want), self.vector(depth, "any")
        a = {"op": d.pick(SETS)}
        if d.chance(0.45):
            shared = [name for name in left.labels if name in right.labels]
            a["on"] = d.weighted([(("on", d.subset(shared, 0.6)), 4), (("ignoring", d.subset(self.labels, 0.4)), 2),
                                  (("on", []), 0.6)])
        kind = left.kind if left.kind == right.kind or a["op"] != "or" else "mixed"
        return Vec(binary(left.node, right=right.node, **a), left.labels, kind, left.typical)

    def v_label(self, depth, want):
        d, v = self.d, self.vector(depth, want)
        names = v.labels or self.labels
        target = d.weighted([(d.pick(names), 3), ("new", 4), ("__name__", 3), ("__type__", 0.3)])
        source = d.pick([*names, "__name__", "nope"])
        if d.chance(0.7):
            node = call("label_replace", v.node, self.string([target]),
                        self.string(["$1", "x-$1", "fixed", "", "$1$1", "${1}_y"]), self.string([source]),
                        self.string(["(.*)", "(.+)", "(.).*", "", "([a-z]).*", "nomatch"]))
        else:
            node = call("label_join", v.node, self.string([target]), self.string(["-", "", "/"]),
                        *(self.string([name]) for name in [source, *d.subset(names, 0.4)]))
        return Vec(node, dict.fromkeys([*v.labels, target]), v.kind, v.typical)

    def v_math(self, depth, want):
        v = self.vector(depth, "float")
        return Vec(call(self.d.pick(MATH), v.node), v.nameless, "float")

    def v_clamp(self, depth, want):
        d, v = self.d, self.vector(depth, "float")
        f = d.pick(["clamp", "clamp_min", "clamp_max", "round"])
        limits = [self.scalar(depth, v.typical) for _ in range(2 if f == "clamp" else 1)]
        if f == "round" and d.chance(0.4):
            limits = []
        return Vec(call(f, v.node, *limits), v.nameless, "float", v.typical)

    def v_calendar(self, depth, want):
        if self.d.chance(0.2):
            return Vec(call(self.d.pick(CALENDAR)), [], "float")
        v = self.vector(depth, "float")
        return Vec(call(self.d.pick(CALENDAR), v.node), v.nameless, "float")

    def v_timestamp(self, depth, want):
        d = self.d
        f = d.pick(["timestamp", "start_timestamp"]) if self.upstream else "timestamp"
        v = self.selector() if d.chance(0.6) else self.vector(depth)
        return Vec(call(f, v.node), v.nameless, "float", [self.data.base / 1000 + 20])

    def v_absent(self, depth, want):
        v = self.vector(depth).node
        if self.d.chance(0.6):
            v = Node("sel", "V", name="nonexistent",
                     match=self.d.subset([("job", "=", "x"), ("a", "=~", "b"), ("z", "=", "9")]))
        return Vec(call("absent", v), [], "float", [1])

    def v_vector(self, depth, want):
        return Vec(call("vector", self.scalar(depth + 1)), [], "float", [1])

    def v_sign(self, depth, want):
        v = self.vector(depth, want)
        return Vec(Node("neg", "V", [v.node], op=self.d.pick("--+")), v.nameless, v.kind)

    def v_parentheses(self, depth, want):
        v = self.vector(depth, want)
        return Vec(Node("par", "V", [v.node]), v.labels, v.kind, v.typical)

    def v_sort(self, depth, want):
        d = self.d
        f = d.pick(SORT if self.upstream else SORT[:2])
        v = self.vector(depth, "any" if "label" in f else "float")
        names = (d.subset([*v.labels, "nope"]) or ["job"]) if "label" in f else []
        return Vec(call(f, v.node, *(self.string([name]) for name in names)), v.labels, v.kind, v.typical)

    def v_info(self, depth, want):
        d, v = self.d, self.vector(depth, want)
        arguments = [v.node]
        if d.chance(0.6):
            match = d.subset([("version", "=~", ".+"), ("os", "=", "linux"), ("rev", "=~", ".*")], 0.35)
            if d.chance(0.4) or not match:
                match.append(d.pick([("__name__", "=", "build_info"), ("__name__", "=~", ".+_info"),
                                     ("__name__", "!=", "target_info")]))
            arguments.append(Node("sel", "V", match=match))
        return Vec(call("info", *arguments), [*v.labels, "version", "os"], v.kind)

    def v_histogram(self, depth, want):
        d, buckets = self.d, [*BUCKETS, BUCKETS[2]] if self.upstream else BUCKETS[:2]
        f = d.weighted([(d.pick(HISTOGRAM), 5), (d.pick(buckets), 6)])
        classic = self.classics and f in BUCKETS and d.chance(0.8 if self.histograms else 0.95)
        v = self.classic(depth) if classic else self.vector(depth, "hist")
        labels = [name for name in v.nameless if name != "le"]
        if f == "histogram_quantile":
            return Vec(call(f, self.quantile(depth), v.node), labels, "float", [0.5, 1])
        if f == "histogram_quantiles":
            quantiles = [self.quantile(depth) for _ in range(1 + int(d.roll() * 3))]
            return Vec(call(f, v.node, self.string(["q", "q", "job", ""]), *quantiles), [*labels, "q"], "float",
                       [0.5, 1])
        if f == "histogram_fraction":
            low, high = d.pick([("0", "1"), ("0.2", "3"), ("-Inf", "0.5"), ("1", "Inf"), ("-1", "2"), ("2", "1")])
            return Vec(call(f, num(low), num(high) if d.chance(0.85) else self.scalar(depth), v.node), labels, "float",
                       [0.5])
        return Vec(call(f, v.node), labels, "float", [2, 10])

    def classic(self, depth):
        """Classic buckets as people query them: a rate, then a sum that keeps le."""
        d = self.d
        if not self.classics:
            return self.selector()
        m = d.pick(self.classics)
        match = [] if d.chance(0.8) else self.matchers(m)
        v = self.variation(({"name": m.name, "match": match}, m.labels, m.kind, m.typical), depth)
        if depth > 0 and d.chance(0.5):
            keep = ["le", *d.subset([name for name in m.labels if name != "le"], 0.6)]
            v = self.grouped(d.pick(["sum", "sum", "avg", "max"]), v, 0, (("by", keep), keep))
        return v

    def query(self):
        d = self.d
        depth = d.weighted([(1, 2), (2, 4), (3, 5), (4, 4), (5, 2)])
        # A range query refuses strings and range vectors.
        other = not self.ranged or d.chance(0.02)
        plan = d.weighted([("V", 94), ("S", 4), ("M", 2.5 if other else 0), ("T", 0.8 if other else 0)])
        if plan == "V":
            return self.vector(depth).node
        if plan == "S":
            return self.scalar(depth)
        if plan == "M":
            return self.matrix(depth).node
        return self.string(["text", "", 'a"b\\c\n'])


def request(dice, base, upstream):
    """A request without its id and query, and its number of steps."""
    d, out = dice, {"profile": "upstream-tests" if upstream else "server-default"}
    begin = 1000 * d.pick(range(1, 40)) + (d.pick([300, 500, 1, 999]) if d.chance(0.3) else 0)
    steps = 1
    if d.chance(0.45):
        out |= {"mode": "instant", "time_ms": base + begin}
    else:
        steps, step = 1 + int(d.roll() * 12), d.pick(STEPS)
        length = step * (steps - 1)
        start = max(0, min(begin, 44000 - length)) if d.chance(0.9) else begin
        # Now and then the end is not a multiple of the step after the start.
        end = start + length + (step // 3 if d.chance(0.15) else 0)
        out |= {"mode": "range", "start_ms": base + start, "end_ms": base + end, "step_ms": step}
    if d.chance(0.75):          # short, so that series come and go on the grid
        out["lookback_ms"] = d.pick([300, 1000, 1500, 2000, 3000, 5000])
    out["subquery_step_ms"] = d.pick([1000, 1000, 1000, 2000, 5000])
    if upstream and d.chance(0.1):
        out["delayed_name_removal"] = False
    return out, steps


def parts(seed, number):
    """One case as the shrinker takes it: (the query's tree, the request, the dataset's name)."""
    dice = Dice(seed, number)
    upstream = dice.chance(0.25)
    dataset = DATASETS[dice.pick(list(DATASETS))]
    asked, steps = request(dice, dataset.base, upstream)
    tree = Maker(dice, dataset, upstream, asked["mode"] == "range", steps).query()
    return tree, {"id": f"{seed}:{number}", "query": str(tree)} | asked, dataset.name


def case(seed, number):
    _, asked, dataset = parts(seed, number)
    return {"request": asked, "dataset": DATASETS[dataset].wire, "faults": {}}


def digest(made):
    """The digest of cases: their requests, and every dataset."""
    state = hashlib.sha256(json.dumps([one.wire for one in DATASETS.values()], sort_keys=True).encode())
    for one in made:
        state.update(json.dumps(one["request"], sort_keys=True).encode())
    return state.hexdigest()


def cases():
    """The case list `generated`."""
    made = [case(SEED, number) for number in range(CASES)]
    found = digest(made)
    if found != SHA256:
        raise ValueError(f"the generator makes other cases than before (sha256 {found}, pinned {SHA256}), so the ids "
                         f"in known_differences.json name other cases; see README.md, \"Generated queries\"")
    return made
