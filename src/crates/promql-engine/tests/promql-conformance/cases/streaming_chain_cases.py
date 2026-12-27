"""Streaming chains, maps, folds and windows: 96 range queries on one dataset, with hand-checked answers."""
import struct
import sys

from compare import checked_results
from info_cases import series


FLOAT_MAPS = (
    "abs ceil floor exp sqrt ln log2 log10 sin cos tan asin acos atan sinh cosh tanh asinh acosh atanh "
    "rad deg sgn round days_in_month day_of_month day_of_week day_of_year hour minute month year"
).split()
NUMERIC_FOLDS = ("sum_over_time", "avg_over_time", "stdvar_over_time", "stddev_over_time")


# Window membership is (tick - 2s, tick]. The gauge has a zero tie, a valued NaN,
# a missing tick, and a late decrease. The counter resets between its second and third levels.
STALE = "7ff0000000000002"
QUIET_NAN = "7ff8000000000042"
GAUGE_GRID = {
    "min_over_time": [-0., -0., QUIET_NAN, None, -4., -4., None],
    "max_over_time": [-0., -0., QUIET_NAN, None, 3., 3., None],
    "count_over_time": [2., 3., 1., None, 2., 2., None],
    "present_over_time": [1., 1., 1., None, 1., 1., None],
    "last_over_time": [0., QUIET_NAN, QUIET_NAN, None, -4., -4., None],
    "first_over_time": [-0., -0., QUIET_NAN, None, 3., 3., None],
    "idelta": [0., QUIET_NAN, None, None, -7., -7., None],
    "changes": [0., 1., 0., None, 1., 1., None],
    "resets": [0., 0., 0., None, 1., 1., None],
}
COUNTER_GRID = {
    "increase": [6., 12., 8., None, None, 7.5, None],
    "delta": [6., -16., 8., None, None, 7.5, None],
    "irate": [8., 4., 4., None, None, 6., None],
}

MEDIAN_CASES = [
    ("quantile_over_time(0.5,median_g[4s])", 4000, 12000, 4000, [2.5, 6.5, 10.5]),
    ("quantile_over_time(0.5,median_g[4s])", 4000, 12000, 2000, [2.5, 4.5, 6.5, 8.5, 10.5]),
    ("abs(quantile_over_time(0.5,median_g[4s]))", -2000, 3000, 1000, [1., 1.5, 2.]),
    ("quantile_over_time(0.5,median_edge[13s])", 13000, 13000, 1000, ["7ff80000000fc009"]),
]


def window_inputs():
    definitions = [
        ("window_g", "a", [(-1000, 99.), (500, -0.), (1000, 0.), (1500, QUIET_NAN),
                           (2000, STALE), (4500, 3.), (5000, -4.), (5500, STALE)]),
        ("window_g", "b", [(5000, 6.)]),
        ("window_total", "a", [(500, 10.), (1000, 14.), (1500, 2.), (2000, STALE),
                               (2500, 6.), (5000, 12.), (5500, 15.)]),
        ("window_total", "b", [(5000, 10.), (5500, 14.)]),
        ("zero_probe", "a", [(2000, 0.), (3000, 4.)]),
        ("uneven_total", "a", [(1000, 100.), (2500, 12.), (3000, STALE), (4000, 3.)]),
        ("transition", "a", [(1000, QUIET_NAN), (2000, "7ff8000000000035"), (3000, float("inf")),
                             (4000, float("-inf")), (5000, -0.), (6000, 0.), (7000, STALE), (8000, 3.)]),
    ]
    return [series({"__name__": metric, "__type__": "counter" if metric.endswith("_total") else "gauge",
                    "__unit__": "seconds", "instance": instance, "job": "worker"},
                   [(time, value, "float") for time, value in samples])
            for metric, instance, samples in definitions] + [
        series({"__name__": "window_units", "__unit__": unit}, [(1000, v, "float")])
        for unit, v in (("bytes", 1.), ("seconds", 2.))]


def window_cases():
    # Each row binds the expected number of outputs.
    grid = (1000, 7000, 1000)
    cases = []
    for metric, functions in [("window_g", GAUGE_GRID), ("window_total", COUNTER_GRID)]:
        for name, points in functions.items():
            n = sum(value is not None for value in points)
            cases.append((f'{name}({metric}{{instance="a"}}[2s])', *grid, n))
            cases.append((f"sum by (job) ({name}({metric}[2s]))", *grid, n))
    return cases + [
        ('abs(abs(last_over_time(window_g{instance="a"}[2s])))', *grid, 5),
        ('abs(abs(delta(window_total{instance="a"}[2s])))', *grid, 4),
        ("sum by (__name__,job) (last_over_time(window_g[2s]))", *grid, 5),
        ("sum by (__name__,job) (abs(last_over_time(window_g[2s])))", *grid, 5),
        ("avg_over_time((sum by (__name__,job) (last_over_time(window_g[2s])))[2s:1s])", *grid, 7),
        ("increase(m[4s])", 4000, 5000, 1000, 2),
        ("delta(m[4s])", 4000, 5000, 1000, 2),
        ("irate(m[4s])", 4000, 5000, 1000, 2),
        ("sum by (__unit__) (last_over_time(window_units[2s]))", 1000, 1000, 1000, 2),
        ("delta(zero_probe[4s])", 4000, 4000, 1000, 1),
        ("irate(uneven_total[4s])", 4500, 9500, 2500, 1),
        ("changes(transition[3s])", 2000, 8000, 1000, 7),
        ("resets(transition[3s])", 2000, 8000, 1000, 7),
        ('abs(first_over_time(window_g{instance="a"}[2s]))', *grid, 5),
        ("sum by (__name__,job) (first_over_time(window_g[2s]))", *grid, 5),
    ]


def check_window_results(by_query):
    for metric, functions in [("window_g", GAUGE_GRID), ("window_total", COUNTER_GRID)]:
        for name, points in functions.items():
            expression = f'{name}({metric}{{instance="a"}}[2s])'
            row, = by_query[expression]["rows"]
            wanted = [(t * 1000, v if isinstance(v, str) else struct.pack(">d", v).hex())
                      for t, v in enumerate(points, 1) if v is not None]
            if [(p["time_ms"], p["float"]) for p in row["points"]] != wanted:
                raise ValueError(f"{expression} disagrees with the hand-checked window")
    for name in COUNTER_GRID:
        infos = by_query[f"{name}(m[4s])"]["infos"]
        if len(infos) != int(name == "increase"):
            raise ValueError(f"unexpected counter-name diagnostic for {name}")
    for name, changes in (("changes", [0, 1, 2, 2, 1, 0, 1]), ("resets", [0, 0, 1, 1, 0, 0, 0])):
        row, = by_query[f"{name}(transition[3s])"]["rows"]
        if [p["float"] for p in row["points"]] != [struct.pack(">d", v).hex() for v in changes]:
            raise ValueError(f"{name} counted a transition outside its window or across equal values")


def cases():
    rows = []
    for metric in ("counter_total", "gauge"):
        for instance, scale in (("a", 1), ("b", 2)):
            labels = {"__name__": metric, "instance": instance, "job": "worker"}
            points = []
            for sec in range(1, 1211):
                value = sec if metric == "counter_total" else sec % 37 - 18
                points.append((sec * 1000, value * scale, "float"))
            rows.append(series(labels, points))
    sparse = [(0, 99), (1000, 2**54), (2000, 0), (2500, "7ff0000000000002"),
              (3000, 1), (4000, 0), (8500, 4)]
    rows.append(series({"__name__": "m", "instance": "a"},
                       [(time, value, "float") for time, value in sparse]))
    rows.append(series({"__name__": "single", "instance": "a"}, [(8500, 17, "float")]))
    # Reordering these providers by instance changes the low bit of each aggregate.
    rates = ("3ed8000000000000", "4190000000000001", "3e3fffffffffffff")
    extremes = (sys.float_info.max, sys.float_info.max / 2, -sys.float_info.max)
    for i, instance in enumerate(("m", "z", "a")):
        rate, = struct.unpack(">d", bytes.fromhex(rates[i]))
        labels = {"instance": instance, "job": b"\xff\0"}
        extra = [(2000, rate, "float"), (2500, 0, "float"), (3000, 1, "float")] if i == 0 else []
        rows.append(series(labels | {"__name__": "order_total"},
                           [(500, rate / 2, "float"), (1000, rate, "float"), *extra]))
        rows.append(series(labels | {"__name__": "order_value"},
                           [(1000, extremes[i], "float")]))
    rows.append(series({"__name__": "order_total", "instance": "b", "job": "second"},
                       [(1500, 1, "float"), (2000, 2, "float")]))
    # Each productive two-second rate uses two levels a second apart. The inner tick at six seconds is empty.
    clock = [(1000, 2), (2000, 4), (3000, 4), (4000, 8), (6000, 7),
             (7000, 8), (8000, 16), (9000, 14), (10000, 28), (11000, 100), (12000, 200)]
    for name, instance, data in [
        ("clock_total", "a", clock),
        ("clock_total", "b", [(3000, 2), (4000, 4), (6000, "7ff0000000000002"), (7000, 2), (8000, 4)]),
        ("clock", "a", clock[:2]),
    ]:
        rows.append(series({"__name__": name, "job": "worker", "instance": instance},
                           [(time, value, "float") for time, value in data]))
    numeric = [(1, 1e16), (2, 1.), (3, -1e16),
               (5, 1e9 + .125), (6, 1e9 + .25), (7, 1e9 + .375),
               (9, float("inf")), (10, "7ff8000000000035"), (11, float("-inf")),
               (12, "7ff0000000000002"), (13, -0.)]
    rows.append(series({"__name__": "numeric", "job": "worker"},
                       [(t * 1000, v, "float") for t, v in numeric]))
    map_values = [-1.5, -.5, -0., .5, 1.5, float("inf"), float("-inf"), "7ff8000000000042", 951782400.]
    rows.append(series({"__name__": "map_probe"},
                       [(i * 1000, v, "float") for i, v in enumerate(map_values, 1)]))
    rows.extend(window_inputs())
    rows.append(series({"__name__": "median_g"}, [(i * 1000, i, "float") for i in range(1, 13)]))
    rows.append(series({"__name__": "median_edge"},
                       [(i * 1000, f"{0x7ff80000000fc000 + i:016x}" if i % 2 else i, "float")
                        for i in range(1, 14)]))
    nested = "avg_over_time((sum by (job) (rate(%s[2s])))[4s:2s])"
    requests = []
    for expression, first, last, step in [
        ("rate(counter_total[5m])", 600_000, 1_200_000, 15_000),
        ("abs(rate(counter_total[5m]))", 600_000, 1_200_000, 15_000),
        ("avg_over_time(gauge[5m])", 600_000, 1_200_000, 15_000),
        ("abs(abs(avg_over_time(gauge[5m])))", 600_000, 1_200_000, 15_000),
        ("abs(rate(m[4s]))", 4000, 12_000, 2000),
        ("abs(rate(missing_total[4s]))", 4000, 12_000, 2000),
        ("abs(rate(single[4s]))", 4000, 12_000, 2000),
        ("sum by (job) (rate(counter_total[5m]))", 600_000, 1_200_000, 15_000),
        ("avg by (job) (avg_over_time(gauge[5m]))", 600_000, 1_200_000, 15_000),
        ("sum by (job) (rate(order_total[1s]))", 1000, 3000, 1000),
        ("avg by (job) (avg_over_time(order_value[1s]))", 1000, 3000, 1000),
        ("sum by (job) (rate(m[4s]))", 4000, 12_000, 2000),
        (nested % "clock_total", 5000, 12_000, 3000),
        (nested % "clock_total", 8000, 12_000, 3000),
        (nested % "clock", 5000, 12_000, 3000),
        (nested % "clock", 8000, 12_000, 3000),
        *((f"{name}(numeric[3s])", 3000, 15_000, 2000) for name in NUMERIC_FOLDS),
        *((f"{name}(avg_over_time(map_probe[1s]))", 1000, 9000, 1000) for name in FLOAT_MAPS),
        ("sum by (job) (ceil(sqrt(abs(sum_over_time(numeric[3s])))))", 3000, 15_000, 2000),
        *((q, start, end, step) for q, start, end, step, _ in window_cases()),
        *((q, start, end, step) for q, start, end, step, _ in MEDIAN_CASES),
    ]:
        requests.append({"id": f"stream-{len(requests)}", "query": expression,
                         "profile": "server-default", "mode": "range", "start_ms": first,
                         "end_ms": last, "step_ms": step, "lookback_ms": 300_000,
                         "subquery_step_ms": 60_000})
    return [{"id": "streaming", "dataset": {"schema_version": 1, "series": rows}, "requests": requests}]


def checked_answers(document):
    """Prometheus's answers must be the ones this list was built around: counts, bits and hand-checked windows."""
    checked_results(document)
    requests = cases()[0]["requests"]
    results = {result["id"]: result for result in document["results"]}
    if list(results) != [request["id"] for request in requests]:
        raise ValueError("streaming chain answer roster changed")
    ordered = [results[request["id"]] for request in requests]
    point_counts = [sum(len(row["points"]) for row in result["rows"]) for result in ordered]
    chain_counts = [82, 82, 82, 82, 2, 0, 0, 41, 41, 3, 1, 2, 3, 2, 1, 0]
    function_counts = [7] * len(NUMERIC_FOLDS) + [9] * len(FLOAT_MAPS) + [7]
    window_counts = [outputs for *_, outputs in window_cases()]
    if point_counts != chain_counts + function_counts + window_counts + [len(case[-1]) for case in MEDIAN_CASES]:
        raise ValueError(f"reference output counts changed: {point_counts}")
    if ordered[6]["infos"]:
        raise ValueError("the reference reported a counter-name note for a one-sample window")
    for index, expected_bits in [(9, "4190000000000181"), (10, "7fc5555555555553")]:
        values = [p["float"] for row in ordered[index]["rows"] for p in row["points"] if p["time_ms"] == 1000]
        if values != [expected_bits]:
            raise ValueError(f"group contributor order at tick 1000 changed: {values}")
    for index, values in ((12, [4., 10., 12.]), (13, [10., 12.])):
        row, = ordered[index]["rows"]
        if [p["float"] for p in row["points"]] != [struct.pack(">d", v).hex() for v in values]:
            raise ValueError(f"subquery membership changed at {index}")
    if len(ordered[14]["infos"]) != 1 or ordered[15]["infos"]:
        raise ValueError("the cropped subquery must exclude the only productive non-counter rate")
    by_query = {request["query"]: result for request, result in zip(requests, ordered, strict=True)}
    check_window_results(by_query)
    for result, case in zip(ordered[-len(MEDIAN_CASES):], MEDIAN_CASES, strict=True):
        row, = result["rows"]
        bits = [value if isinstance(value, str) else struct.pack(">d", value).hex() for value in case[-1]]
        if [p["float"] for p in row["points"]] != bits:
            raise ValueError(f"{case[:4]} differs from its fixture median")
    for expression, tick, wanted in [
        ("increase(m[4s])", 4000, 4. / 3.),
        ("increase(m[4s])", 5000, 1.5),
        ("delta(zero_probe[4s])", 4000, 10.),
        ("irate(uneven_total[4s])", 4500, 2.),
        ("sum by (__name__,job) (last_over_time(window_g[2s]))", 5000, 2.),
        ("sum by (__name__,job) (abs(last_over_time(window_g[2s])))", 5000, 10.),
        ("sum_over_time(numeric[3s])", 3000, 1.),
        ("stdvar_over_time(numeric[3s])", 7000, 1. / 96.),
        ("round(avg_over_time(map_probe[1s]))", 1000, -1.),
        ("round(avg_over_time(map_probe[1s]))", 2000, 0.),
        ("round(avg_over_time(map_probe[1s]))", 4000, 1.),
    ]:
        row, = by_query[expression]["rows"]
        point, = (p for p in row["points"] if p["time_ms"] == tick)
        if point["float"] != struct.pack(">d", wanted).hex():
            raise ValueError(f"{expression} at {tick} disagrees with the fixture arithmetic")
