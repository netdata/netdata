"""Typed scalar trim execution errors and arithmetic/vector controls: 32 queries. Trims that reject every element."""
from info_cases import series


def cases():
    expressions = (
        "1 >/ 2",
        "1 </ 2",
        "(1+2) >/ (3+4)",
        "(1+2) </ (3+4)",
        "1+2",
        "1 > bool 2",
        "vector(1) >/ vector(2)",
        "vector(1) </ vector(2)",
    )
    return [
        {
            "request": {
                "id": f"scalar-trim:{profile}:{mode}:{index}",
                "query": expression,
                "profile": profile,
                "mode": mode,
                "time_ms": 0,
                "start_ms": 0,
                "end_ms": 2000,
                "step_ms": 1000,
            },
            "dataset": {"schema_version": 1, "series": []},
            "faults": {},
        }
        for profile in ("server-default", "upstream-tests")
        for mode in ("instant", "range")
        for index, expression in enumerate(expressions)
    ]


def rejected_element_cases():
    """A trim with the scalar on its left rejects floats and histograms, with two texts. Each step reports its last
    rejected element, and the answer has the texts of all steps.
    """
    def records(name, native):
        return [series({"__name__": name, "id": str(index)},
                       [(time * 1000, float(time), "float_histogram" if native(time, index) else "float")
                        for time in range(9)]) for index in range(2)]

    dataset = {"schema_version": 1, "series": [
        *records("blend", lambda time, index: time % (index + 2) == 0),
        *records("floats", lambda time, index: False),
        *records("mixed", lambda time, index: index == 0),
    ]}
    expressions = (
        "1 </ blend",
        "1 >/ blend",
        '1 </ blend{id="0"}',
        "1 </ mixed",
        "scalar(floats{id='0'}) </ blend",
        "1 </ last_over_time(blend[2s])",
        '1 </ last_over_time(blend{id="0"}[1s])',
        "1 </ (blend or on(id) floats)",
        "sum(1 </ blend)",
        "absent(1 </ blend)",
        "max_over_time((1 </ blend)[3s:1s])",
        "(1 </ blend @ 4) or (1 </ blend)",
        # The scalar moves and the vector is fixed.
        "time() </ blend @ 4",
        "time() </ last_over_time(blend[1s] @ 4)",
        "scalar(floats{id='0'}) >/ last_over_time(blend[1s] @ 5)",
        "sum(time() </ last_over_time(blend[1s] @ 4))",
    )
    return [
        {
            "request": {
                "id": f"scalar-trim-rejected:{profile}:{mode}:{index}",
                "query": expression,
                "profile": profile,
                "mode": mode,
                "time_ms": 6000,
                "start_ms": 3000,
                "end_ms": 7000,
                "step_ms": 1000,
                "lookback_ms": 1000,
                "subquery_step_ms": 1000,
            },
            "dataset": dataset,
            "faults": {},
        }
        for profile in ("server-default", "upstream-tests")
        for mode in ("instant", "range")
        for index, expression in enumerate(expressions)
    ]


def fault_cases():
    """A selector that fails after a trim has rejected an element: the answer is the fault."""
    dataset = {"schema_version": 1, "series": [
        series({"__name__": "m", "id": str(index)}, [(time * 1000, float(time), "float") for time in times])
        for index, times in enumerate(((0, 1, 2, 3, 5, 6), (2, 3, 5, 6), range(7)))]}
    return [
        {
            "request": {
                "id": f"scalar-trim-fault:{profile}:{index}",
                "query": expression,
                "profile": profile,
                "mode": "range",
                "start_ms": 2000,
                "end_ms": 6000,
                "step_ms": 500,
                "lookback_ms": 1000,
                "subquery_step_ms": 1000,
            },
            "dataset": dataset,
            "faults": {"m": {"next_times": [4000], "message": "m fault"}},
        }
        for profile in ("server-default", "upstream-tests")
        for index, expression in enumerate(("1 >/ sum_over_time(m[2s])", "sum(1 </ sum_over_time(m[2s]))"))
    ]
