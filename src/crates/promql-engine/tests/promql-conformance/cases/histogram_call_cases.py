"""Original-query inputs exercise call-map aliases, silent steps and integer wrapping."""
import base64
import struct


def cases():
    def encoded(value):
        return base64.b64encode(value.encode()).decode()

    def number(value):
        return struct.pack(">d", value).hex()

    dataset = {"schema_version": 1, "series": []}
    for bound, values in [("1", [3, 3, 3, 3]), ("2", [2, 3, 2, 3]), ("+Inf", [3, 3, 3, 3])]:
        dataset["series"].append({"labels": [
            {"name": encoded("__name__"), "value": encoded("m")},
            {"name": encoded("le"), "value": encoded(bound)},
        ], "points": [{"time_ms": index * 1000, "kind": "float", "float": number(value)}
                      for index, value in enumerate(values)]})
    queries = [
        "histogram_quantile(0.1,m)",
        "histogram_quantile(scalar(histogram_quantile(0.1,m)),m)",
        "histogram_quantile(0.1,histogram_quantile(0.1,m))",
        "min(histogram_quantile(0.1,m))",
        "sum(histogram_quantile(0.1,m))",
        "histogram_fraction(0,1,histogram_quantile(0.1,m))",
    ]
    windows = [(0, 2000, 1000), (1000, 3000, 1000), (1000, 2000, 1000),
               (0, 3000, 1000), (2000, 2000, 1000), (0, 100000, 1000)]
    requests = []
    for profile in ["server-default", "upstream-tests"]:
        for query_index, query in enumerate(queries):
            for window_index, (start, end, step) in enumerate(windows):
                requests.append({"id": f"histogram-call:{profile}:{query_index}:{window_index}",
                                 "query": query, "profile": profile, "mode": "range", "time_ms": 0,
                                 "start_ms": start, "end_ms": end, "step_ms": step,
                                 "lookback_ms": 300000, "subquery_step_ms": 60000})
    return dataset, requests


def provider_cases():
    dataset, requests = cases()
    requests = [dict(row, id=row["id"].replace("histogram-call", "histogram-provider"))
                for row in requests if row["query"] == "histogram_quantile(0.1,m)"]
    return dataset, requests


def provider_messages():
    raw = ("PromQL info: input to histogram_quantile needed to be fixed for monotonicity "
           "(see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile)")
    return {"server-default": raw, "upstream-tests": raw + ' for metric name "m"'}


def provider_fault_cases():
    """The provider requests, each with a storage warning whose text equals the info its profile adds."""
    dataset, requests = provider_cases()
    messages = provider_messages()
    return [{"request": request, "dataset": dataset, "faults": {"m": {"warning": messages[request["profile"]]}}}
            for request in requests]


def fixed_window_cases():
    """Histogram calls with a moving parameter over a bucket rate fixed with @, under and over sorts.

    One histogram only: Prometheus orders the rows of an instant histogram call from a Go map.
    """
    def encoded(value):
        return base64.b64encode(value.encode()).decode()

    def number(value):
        return struct.pack(">d", value).hex()

    def record(labels, points):
        return {"labels": [{"name": encoded(name), "value": encoded(value)} for name, value in labels.items()],
                "points": [{"time_ms": time, "kind": "float", "float": number(value)} for time, value in points]}

    dataset = {"schema_version": 1, "series": []}
    for job, step in (("a", 600),):
        for rank, bound in enumerate(("0.5", "1", "2", "+Inf")):
            points, value = [], 0.0
            for time in range(0, 10001, step):
                value += (rank + 1) * (2 if job == "a" else 1) + time // 1000 % 3
                points.append((time, value))
            dataset["series"].append(record({"__name__": "b_bucket", "job": job, "le": bound}, points))
    dataset["series"].append(record({"__name__": "p"}, list(zip(range(0, 10001, 1000),
                                                                [2, 5, 1, 7, 3, 8, 4, 6, 9, 2, 5]))))
    queries = [
        ("histogram_quantile(scalar(p) / 20, rate(b_bucket[2s] @ 4))", False),
        ("sort(histogram_quantile(scalar(p) / 20, rate(b_bucket[2s] @ 4)))", False),
        ("histogram_quantile(0.5, rate(b_bucket[2s] @ start()))", False),
        ("sort(histogram_quantile(scalar(p) / 20, rate(b_bucket[2s] @ 4)) * 2)", False),
        ("histogram_fraction(0, scalar(p) / 5, rate(b_bucket[2s] @ 4 offset 1s))", False),
        ("sort_desc(histogram_fraction(0, scalar(p) / 5, rate(b_bucket[2s] @ end())))", False),
        ("histogram_quantile(scalar(p) / 20, b_bucket @ 4)", False),
        ('clamp(histogram_quantiles(rate(b_bucket[2s] @ 4), "q", scalar(p) / 20, 0.9), 0, scalar(p))', True),
    ]
    requests = []
    for profile in ["server-default", "upstream-tests"]:
        for query_index, (query, experimental) in enumerate(queries):
            if experimental and profile == "server-default":
                continue
            for mode in ("range", "instant"):
                requests.append({"id": f"histogram-fixed:{profile}:{query_index}:{mode}",
                                 "query": query, "profile": profile, "mode": mode,
                                 "time_ms": 6000 if mode == "instant" else 0,
                                 "start_ms": 0 if mode == "instant" else 1000,
                                 "end_ms": 0 if mode == "instant" else 9000, "step_ms": 1000,
                                 "lookback_ms": 300000, "subquery_step_ms": 60000})
    return dataset, requests


def fixed_annotation_cases():
    """The annotations of a call over a window fixed with @: the call runs once, so its info counts one sample.

    `b` has buckets that are not monotonic, `h` has a float and histograms and no `le` label."""
    from info_cases import series

    dataset = {"schema_version": 1, "series": [
        *(series({"__name__": "b", "a": "x", "le": bound}, [(time * 1000, value, "float") for time in range(5, 12)])
          for bound, value in (("0.1", 5.0), ("1", 3.0), ("+Inf", 9.0))),
        series({"__name__": "h", "a": "x"}, [(time * 1000, 1.0, "float_histogram") for time in range(5, 12)]),
        series({"__name__": "h", "a": "y"}, [(time * 1000, 1.0, "float") for time in range(5, 12)]),
    ]}
    calls = [template.format(window) for template in (
        'histogram_quantiles({}, "q", 1)', 'histogram_quantiles({}, "q", 0, 0)', 'histogram_quantile(0.5, {})',
        "histogram_fraction(0, 1, {})", 'sum(histogram_quantiles({}, "q", 0.5, 0.9))',
        'sort(histogram_quantiles({}, "q", 1))', "histogram_quantile(scalar(h) / 2, {})")
        for window in ("last_over_time(b[1s] @ 9)", "last_over_time(b[1s])", "b @ 9", "last_over_time(h[1s] @ 9)",
                       "h @ 9")]
    return dataset, [
        {"id": f"histogram-call:fixed-annotation:{index}:{mode}:{int(delayed)}", "query": query,
         "profile": "upstream-tests", "mode": mode, "time_ms": 10000, "start_ms": 8000, "end_ms": 10000,
         "step_ms": 1000, "lookback_ms": 1000, "subquery_step_ms": 1000, "delayed_name_removal": delayed}
        for index, query in enumerate(calls) for mode in ("instant", "range") for delayed in (False, True)]
