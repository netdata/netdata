"""Source duplicate projected rows and their operation-specific cleanup: 200 queries."""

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
