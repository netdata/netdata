"""Typed scalar trim execution errors and arithmetic/vector controls: 32 queries."""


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
