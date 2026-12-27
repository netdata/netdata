"""Rows that lose a label or have equal label sets: their cleanup, and the error when two rows fall together."""

from copy import deepcopy

from count_values_cases import WINDOWS
from info_cases import series


def cases():
    inputs = []

    def add(ident, records, queries):
        for profile in ("server-default", "upstream-tests"):
            for qi, query in enumerate(queries):
                for wi, (mode, time, start, end, step) in enumerate(WINDOWS):
                    inputs.append(
                        {
                            "request": {
                                "id": f"{ident}:{profile}:{qi}:{wi}",
                                "query": query,
                                "profile": profile,
                                "mode": mode,
                                "time_ms": time,
                                "start_ms": start,
                                "end_ms": end,
                                "step_ms": step,
                                "lookback_ms": 1,
                                "subquery_step_ms": 1000,
                            },
                            "dataset": {
                                "schema_version": 1,
                                "series": deepcopy(records),
                            },
                            "faults": {},
                        }
                    )

    # engine.go1630-1668 hashes raw groups; stringlabels.go471-480 drops empty values.
    add(
        "duplicate-row",
        [
            series({"__name__": "m", "a": "", "z": "a"}, [(0, 1, "float")]),
            series({"__name__": "m", "z": "b"}, [(0, 2, "float")]),
        ],
        (
            "sum by(a)(m)",
            "min by(a)(m)",
            "count by(a)(m)",
            "group by(a)(m)",
            "sum without(z)(m)",
            "count without(z)(m)",
            "abs(sum by(a)(m))",
        ),
    )
    for length in (2, 12, 13, 50, 51, 129):
        names = [f"a{bit}" for bit in range((length - 1).bit_length())]
        records = [
            series(
                {"__name__": "m", "z": str(index)}
                | {name: "" for bit, name in enumerate(names) if index & (1 << bit)},
                [(0, index + 1, "float")],
            )
            for index in range(length)
        ]
        add(
            f"duplicate-row-{length}",
            records,
            tuple(
                f"{operator} by({','.join(names)})(m)"
                for operator in ("sum", "min", "count")
            ),
        )
    return inputs


def _typed_records():
    """Series that differ in a reserved label only: `m` and `n` are equal when their name and type are gone."""
    def points(factor):
        return [(time * 1000, float(factor * (time % 4 + 1)), "float") for time in range(1, 13)]

    joined = {"instance": "i", "job": "j"}
    return [
        series({"__name__": "b", "a": "x", "le": "0.5"}, points(3)),
        series({"__name__": "b", "a": "x", "le": "1"}, points(2)),
        series({"__name__": "b", "a": "x", "le": "+Inf"}, points(5)),
        series({"__name__": "m", "__type__": "counter", "a": "x"}, points(1)),
        series({"__name__": "m", "__type__": "gauge", "a": "x"}, points(2)),
        series({"__name__": "m", "__type__": "gauge", "a": "y"}, points(3)),
        series({"__name__": "n", "a": "x"}, points(4)),
        series({"__name__": "target_info", "region": "eu"} | joined, points(1)),
        series({"__name__": "v", "__type__": "gauge"} | joined, points(1)),
        series({"__name__": "w", "__type__": "gauge"} | joined, points(2)),
    ]


def _typed_cases(name, queries, profiles=("upstream-tests",)):
    dataset = {"schema_version": 1, "series": _typed_records()}
    return [
        {
            "request": {"id": f"{name}:{index}:{profile}:{mode}:{int(delayed)}", "query": query, "profile": profile,
                        "mode": mode, "time_ms": 10000, "start_ms": 8000, "end_ms": 11000, "step_ms": 1000,
                        "lookback_ms": 1000, "subquery_step_ms": 1000, "delayed_name_removal": delayed},
            "dataset": dataset,
            "faults": {},
        }
        for index, query in enumerate(queries) for profile in profiles
        for mode in ("instant", "range") for delayed in (False, True)
    ]


def equal_label_set_cases():
    """An operator with one step returns rows with equal label sets when the removal of names is delayed. They stay
    rows of their own until a label call or the end of the query merges them, and several steps make them an error."""
    pair = "m % on(__type__, a) m"
    fixed = "m @ 9 % on(__type__, a) m @ 9"
    quantiles = 'histogram_quantiles(b, "q", 1, 1)'
    fixed_quantiles = 'histogram_quantiles(b @ 9, "q", 1, 1)'
    parents = ("{}", "topk(3, {})", "bottomk(1, {})", "limitk(2, {})", "limit_ratio(1, {})", "sum({})",
               "count by(a)({})",
               'count_values("v", {})', "sort({})", "sort_desc({})", 'sort_by_label({}, "a")', "abs({})", "-({})",
               "clamp_min({}, time())", "timestamp({})", "day_of_week({})", "({}) > -1", "({}) or n", "n or ({})",
               "({}) + on(a) group_left n", "absent({})", "scalar({})", 'label_replace({}, "c", "d", "", "")',
               'label_join(abs({}), "__name__", "-", "a")', "info({})", "abs(sort({}))", "sort(abs({}))",
               "last_over_time(({})[2s:1s])", "sum(last_over_time(({})[1s:1s]))", "sum_over_time(topk(3, {})[2s:1s])",
               "histogram_quantile(0.5, {})")
    return _typed_cases("equal-label-sets", [parent.format(inner) for inner in (pair, fixed) for parent in parents]
                        + [parent.format(inner) for inner in (quantiles, fixed_quantiles)
                           for parent in parents[:1] + parents[5:7] + parents[8:18] + parents[26:29]])


def mixed_name_cases():
    """Rows that lost their name next to rows that keep it, below operators that pass rows on."""
    return _typed_cases("mixed-names", (
        "abs(m) or n", "topk(1, abs(m) or n)", "topk(5, abs(m) or n)", "bottomk(5, n or abs(m))",
        "count by(__name__)(abs(m) or n)", "sort(abs(m) or n)", "sort_desc(n or -m)", "(abs(m) or n) > 0",
        "(abs(m) or n) > bool 0",
        "topk(5, sort(abs(m) or n))", "sort(topk(5, abs(m) or n))", "max_over_time((abs(m) or n)[2s:1s])",
        "last_over_time(topk(5, abs(m) or n)[2s:1s])", "topk(5, rate(m[2s]) or n)",
        "topk(5, m unless on(a) abs(n) or n)",
    ), ("server-default", "upstream-tests"))


def late_cleanup_cases():
    """A removed name and the reserved labels are readable until the end of the query when their removal is delayed."""
    return _typed_cases("late-cleanup", (
        'label_join(sort(abs(m)), "__name__", "")', 'label_join(abs(m), "c", "-", "__name__", "__type__")',
        'label_replace(sort(abs(m)), "c", "$1", "__type__", "(.*)")',
        'label_join(topk(5, abs(m)), "c", "-", "__type__")',
        'label_join(sort(rate(m[2s])), "c", "-", "__name__", "__type__")', 'label_join(sort(-m), "c", "-", "__type__")',
        'label_join(sort(m > bool 1), "__name__", "")', 'label_join(sum without(a)(m) == bool 1, "__name__", "/")',
        'label_join(sort(abs(timestamp(m))), "c", "-", "__name__", "__type__")',
        'sum by(c)(label_join(sort(abs(m)), "c", "-", "__type__"))', 'info(abs(v))', 'info(abs(info(-v)))',
        'info(abs(info(-target_info)), {region="us", __name__!="v"})', 'info(sort(abs(v or w)))',
        'info(abs(info(-w)), {__name__!="target_info"})', 'sum by(__type__)(sort(abs(m)))',
    ))


def empty_name_cases():
    """A label with an empty name: Prometheus fails where it drops the reserved labels of a row that has a value."""
    row = 'histogram_quantiles(b, "", 1)'
    return _typed_cases("empty-name", [parent.format(row) for parent in (
        "{}", "abs({})", "-({})", "histogram_count({})", "sum({})", "sort({})", "sum(abs({}))", "abs({}) or n",
        "timestamp({})", "({}) * 2", "({}) > 100", "({}) > bool 100", "last_over_time(({})[2s:1s])",
        "sum_over_time(({})[2s:1s])", "rate(({})[2s:1s])", "deriv(({})[1s:1s])", "count(rate(({})[1s:1s]))",
        "quantile_over_time(0.5, ({})[2s:1s])", "histogram_count(({}) or n)", "absent(abs({}))",
    )])


def first_error_cases():
    """Two operands that fail: the error of the operand that Prometheus evaluates first is the answer."""
    twice = "sum_over_time({__name__=~\"m|n\"}[1s])"
    many = "(m + on(a) m)"
    names = "last_over_time(({__name__=~\"m|n\"} + 1)[2s:1s])"
    nan = "topk(scalar(nosuch), {})"
    # An error that names rows of `names` as the right operand varies: they come in the order of a Go map.
    calls = [f"{left} + on(a) {right}" for left in (twice, many, names) for right in (twice, many)]
    calls += [f"{many} + on(a) {names}"]
    calls += [nan.format(operand) for operand in (twice, many, names)]
    calls += [f"{left} + {nan.format('m')}" for left in (twice, many, names)]
    calls += [f"limit_ratio(NaN, {operand})" for operand in (twice, many, names)]
    calls += [f"{left} + on(a) last_over_time(m[1s] anchored)" for left in (twice, many, names)]
    calls += [f"last_over_time(m[1s] smoothed) + on(a) {right}" for right in (twice, many, names)]
    calls += [f"quantile(scalar(m), {operand})" for operand in (many, f"abs({many})")]
    calls += [f"{left} + on() topk(scalar({operand}), n)"
              for left, operand in ((twice, many), (many, twice), (names, many))]
    # A parameter runs before the operand of its aggregation. A range query can differ there: class N8.
    parameters = [f"topk(scalar({operand}), {many})" for operand in (twice, names, "n + on() sum by(__type__)(m)")]
    return _typed_cases("first-error", calls) + [
        case for case in _typed_cases("first-error-parameter", parameters) if case["request"]["mode"] == "instant"]
