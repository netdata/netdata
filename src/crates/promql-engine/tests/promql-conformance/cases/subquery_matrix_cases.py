"""The matrix that a subquery hands to a range function: which grids hold no step or no data."""

from copy import deepcopy

from info_cases import series

# The first multiple of five seconds after the window's start lies beyond its end, so no step remains.
EMPTY = "[1s:5s]"


def _case(name, output, query, profile, clock, records, faults=None):
    first, last = clock
    output.append({
        "request": {
            "id": f"subquery-{name}-{len(output):04d}", "query": query, "profile": profile,
            "mode": "instant" if last is None else "range", "time_ms": first,
            "start_ms": first, "end_ms": first if last is None else last, "step_ms": 1000,
            "lookback_ms": 1000, "subquery_step_ms": 1000,
        },
        "dataset": {"schema_version": 1, "series": deepcopy(records)},
        "faults": faults or {},
    })


def empty_grid_cases():
    """Prometheus evaluates nothing below a grid without a step: no value, refusal, error, warning or sample."""
    records = [
        series({"__name__": "m", "a": "x"}, [(t * 1000, t + 1, "float") for t in range(9)]),
        series({"__name__": "m", "a": "y"}, [(t * 1000, 9 - t, "float") for t in range(9)]),
        series({"__name__": "h"}, [(t * 1000, 4 * t + 4, "histogram") for t in range(9)]),
    ]
    inputs = [
        "m", "h", "timestamp(m)", "m @ start()", "m @ 5", "m smoothed", "last_over_time(m[1s])",
        "last_over_time(m[1s] @ 5)", "last_over_time(m[1s] anchored)", "rate(m[1s] smoothed)", "rate(h[2s])",
        "sort(m)", "quantile(2, m)", "topk(1, m)", "sum by (a) (m)", "(-m)", "(m + m)", "(m and m)", "vector(time())",
        "absent(m)", "histogram_quantile(2, h)", 'label_replace(m, "b", "$1", "a", "(")',
        'label_replace(m, "a", "same", "", "")', "double_exponential_smoothing(m[3s], 5, 7)",
        "max_over_time(m[3s:1s])", f"last_over_time(last_over_time(m[1s]){EMPTY})",
    ]
    owners = [
        "last_over_time({}" + EMPTY + ")", "last_over_time({}[1s:5s] offset 1ms)", "sum(rate({}" + EMPTY + "))",
        "absent_over_time({}" + EMPTY + ")", "quantile_over_time(scalar(m{{a='x'}}), {}" + EMPTY + ")",
        "topk(scalar(last_over_time({}" + EMPTY + ")), m)", "last_over_time({}" + EMPTY + ") or m",
        "last_over_time(count_over_time({}" + EMPTY + ")[2s:1s])",
    ]
    clocks = [(3000, None), (1000, 4000), (3000, 7000)]     # the last grid holds the step at 5s
    output = []
    for text in inputs:
        for owner in owners:
            for clock in clocks:
                for profile in ("server-default", "upstream-tests"):
                    _case("empty", output, owner.format(text), profile, clock, records)
        _case("empty", output, f"({text}){EMPTY}", "upstream-tests", clocks[0], records)
    faults = [{"set_error": "selection fault"}, {"warning": "selection warning"},
              # The only step of the last clock's grid reads the point at 5s.
              {"message": "iterator fault", "next_times": [5000]}]
    for text in ("h", "rate(h[2s])", "sum(h)"):
        for owner in owners:
            for clock in clocks:
                for fault in faults:
                    _case("empty-fault", output, owner.format(text), "upstream-tests", clock, records, {"h": fault})
    return output


def fixed_grid_cases():
    """With @ on the subquery its grid runs on past the fixed time, and the windows there read no data."""
    records = [
        series({"__name__": "m", "a": "x"}, [(t * 1000, t * t, "float") for t in range(21)]),
        series({"__name__": "m", "a": "y"}, [(t * 1000, 9 - t, "float") for t in range(3, 21)]),
    ]
    inputs = [
        "m", "last_over_time(m[1s])", "abs(last_over_time(m[1s]))", "-rate(m[2s])", "rate(m[2s] smoothed)",
        "delta(m[2s] anchored)", "quantile_over_time(0.5, m[1s])", "deriv(m[2s])", "absent_over_time(m[1s])",
        "sum by (a) (last_over_time(m[1s]))", "last_over_time(m[2s:1s])", "m + last_over_time(m[1s])",
        "topk(1, last_over_time(m[1s]))", "last_over_time(m[1s] offset 1s)",
    ]
    output = []
    for text in inputs:
        for span in ("[1s:5s] @ 9", "[2s:7s] @ 9", "[6s:1s] @ 9", "[8s:3s] @ 12 offset 3s"):
            for owner in ("predict_linear(({}){}, 0.5)", "sum(predict_linear(({}){}, time()))",
                          "last_over_time(predict_linear(({}){}, 1)[2s:1s])",
                          "quantile_over_time(1 / time(), ({}){})"):
                for clock in ((6000, 18_000), (6000, 7000), (14_000, None)):
                    if clock[1] is None and text.startswith(("abs", "m +", "topk")):
                        continue        # Go collects these rows in a map: an instant answer has no fixed order
                    _case("fixed", output, owner.format(text, span), "upstream-tests", clock, records)
    return output
