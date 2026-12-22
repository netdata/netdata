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
