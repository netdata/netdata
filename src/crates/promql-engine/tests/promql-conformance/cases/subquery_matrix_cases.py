"""The matrix that a subquery hands to a range function: which grids hold no step or no data, and the order of its rows."""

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
        series({"__name__": "h"}, [(t * 1000, 4 * t + 4, "histogram") for t in range(21)]),
    ]
    inputs = [
        "m", "last_over_time(m[1s])", "abs(last_over_time(m[1s]))", "-rate(m[2s])", "rate(m[2s] smoothed)",
        "delta(m[2s] anchored)", "quantile_over_time(0.5, m[1s])", "deriv(m[2s])", "absent_over_time(m[1s])",
        "sum by (a) (last_over_time(m[1s]))", "last_over_time(m[2s:1s])", "m + last_over_time(m[1s])",
        "topk(1, last_over_time(m[1s]))", "last_over_time(m[1s] offset 1s)", "h", "count(h)", "sum(h)", "group(h)",
        "histogram_count(h)",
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


def order_cases():
    """A range function answers in the order of the matrix, not in the order in which series got their first point."""
    def line(first, value):
        return [(t * 1000, value, "float") for t in range(first, 21)]

    # In storage order the first points come at 8s, 3s, 5s, 0s, 12s; a5 has no point before the last window.
    starts = {"a1": (8, "g1"), "a2": (3, "g2"), "a3": (5, "g1"), "a4": (0, "g2"), "a5": (12, "g3"), "a6": (19, "g2")}
    records = [series({"__name__": "m", "a": a, "g": g}, line(first, 1)) for a, (first, g) in starts.items()]
    records += [series({"__name__": "n", "a": a, "g": g}, line(0, 1)) for a, (_, g) in starts.items()]
    # Each input keeps the order of stored series, or is evaluated on one step. Go's maps have no part in it.
    inputs = [
        "m", "-m", "last_over_time(m[1s])", "rate(m[2s])", "-count_over_time(m[2s])", "m smoothed", "m offset 1s",
        "sum by (g) (m)", "-sum by (g) (m)", "max by (g) (sum by (a, g) (m))", "count by (g) (last_over_time(m[2s]))",
        "quantile by (g) (0.5, m)", "count by (g) (max_over_time(m[2s:1s]))", "last_over_time(m[2s:1s])",
        "-last_over_time(m[2s:1s])", "last_over_time((sum by (g) (m))[2s:1s])",
        "count_over_time(last_over_time(m[2s:1s])[2s:1s])", 'label_replace(m, "b", "$1", "a", "(.*)")',
        'label_join(last_over_time(m[1s]), "b", "-", "a", "g")', "sort_desc(m @ 12)", "topk(3, m @ 12)",
    ]
    calls = ["last_over_time({}[15s:1s])", "count_over_time({}[15s:1s])", "deriv({}[15s:1s])",
             "quantile_over_time(scalar(vector(0.5)), {}[15s:1s])", "last_over_time({}[9s:3s] offset 1s)",
             "last_over_time({}[15s:1s] @ 14)", "last_over_time({}[4s:4s])"]
    owners = ["{}", "limitk(1, {})", "sort(0 * {})", "-{}", "topk(1, 0 * {})", "topk(1, group by (g) ({}))",
              "n * on (g) {}", "last_over_time({}[1s:1s])"]
    output = []
    for text in inputs:
        for call in calls:
            for owner in owners:
                query = owner.format(call.format(f"({text})"))
                _case("order", output, query, "upstream-tests", (14_000, None), records)
                # A range answer is sorted by its labels, and a map collects the products of a range.
                in_range = owner != "{}" and owner != "-{}" and "0 *" not in owner
                if "group by" in owner:     # class N11: the engine learns late where a group belongs
                    in_range = text in ("m", "sum by (g) (m)") and call == calls[0]
                if in_range:
                    _case("order", output, query, "server-default", (6000, 16_000), records)
    return output


def nested_group_cases():
    """The place of a group of groups can fall at a step at which the inner group has no value."""
    def line(name, group, points):
        return series({"__name__": "m", "a": name, "g": group}, points)

    # X has its first stored member last of all, when the functions over its earlier points have no value any more.
    late = [line("a1", "X", [(9000, 9, "float")]), line("a2", "Y", [(t * 1000, 2 * t, "float") for t in range(1, 10)]),
            line("a3", "X", [(t * 1000, t, "float") for t in range(1, 5)])]
    # At 2s the group X mixes a float and a histogram, so it has no value there.
    mixed = [line("a1", "X", [(2000, 4, "histogram")])]
    ones = [(t * 1000, 1, "float") for t in range(1, 9)]
    mixed += [line("a2", "Y", ones), line("a3", "X", ones)]
    inputs = [
        (late, 9000, ["rate((sum by (g) (m))[2s:1s])", "count by (g) (rate((sum by (g) (m))[2s:1s]))",
                      "sum by (g) (deriv((max by (g) (m))[2s:1s]))", "max by (g) (-delta((sum by (g) (m))[2s:1s]))",
                      "quantile by (g) (0.5, delta((sum by (g) (m))[2s:1s]))",
                      # The parameter moves and the input does not: its rows keep the order of topk.
                      "quantile by (g) (0.5 * time() / time(), topk(2, m @ 9))"]),
        (mixed, 2000, ["sum by (g) (m)", "max by (g) (sum by (g) (m))", "count by (g) (max by (g) (sum by (g) (m)))",
                       "quantile by (g) (0.5, avg by (g) (m))", "max by (g) (-sum by (g) (m))",
                       "sum by (g) (last_over_time((sum by (g) (m))[1s:1s]))"]),
    ]
    output = []
    for records, time, texts in inputs:
        for text in texts:
            for call in ("last_over_time", "count_over_time"):
                for owner in ("{}", "limitk(1, {})", "sort(0 * {})", "topk(1, 0 * {})"):
                    query = owner.format(f"{call}(({text})[10s:1s])")
                    _case("nested", output, query, "upstream-tests", (time, None), records)
    return output
