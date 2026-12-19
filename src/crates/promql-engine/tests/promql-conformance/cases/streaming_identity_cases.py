# SPDX-License-Identifier: GPL-3.0-or-later
"""Label identities at stored, computed and pointwise node boundaries: 124 queries in 11 datasets."""

from info_cases import series

PROFILES = ("server-default", "upstream-tests")


def cases():
    groups = []

    def add_group(name, labels, kind, shapes, times):
        rows = [series(fields, [(time * 1000, (i + 1) * time, kind) for time in ticks])
                for i, (fields, ticks) in enumerate(zip(labels, times, strict=True))]
        requests = []
        for profile in PROFILES:
            for shape, expression, clock in shapes:
                ident = f"{name}/{shape}/{profile}"
                requests.append({
                    "id": ident, "query": expression, "profile": profile, "lookback_ms": 500,
                    "mode": "instant" if clock == "instant" else "range",
                    "time_ms": 4000, "start_ms": 4000, "end_ms": 6000, "step_ms": 1000,
                })
        groups.append({"id": name, "dataset": {"schema_version": 1, "series": rows}, "requests": requests})

    dense = (range(1, 7), range(1, 7))
    for shared_job in (False, True):
        labels = [{"__name__": "m_total", "__type__": "counter", "__unit__": unit,
                   "job": "one" if shared_job else unit} for unit in ("bytes", "seconds")]
        grouped = "sum by (job) (rate(m_total[2s]))"
        add_group("same-job" if shared_job else "distinct-jobs", labels, "float", [
            ("selector", "m_total", "moving"),
            ("matrix", "m_total[2s]", "instant"),
            ("map", "abs(m_total)", "instant"),
            ("scalar-filter", "m_total > 0", "instant"),
            ("scalar-arithmetic", "m_total * 2", "instant"),
            ("fixed-map", "abs(m_total @ 4)", "fixed"),
            ("stored-window", "avg_over_time(m_total[2s])", "instant"),
            ("fixed-window-map", "abs(sum_over_time(m_total[2s] @ 4))", "fixed"),
            ("moving-window", "avg_over_time(m_total[2s])", "moving"),
            ("moving-map", "abs(last_over_time(m_total[2s]))", "moving"),
            ("group", grouped, "moving"),
            ("subquery", f"avg_over_time(({grouped})[2s:1s])", "moving"),
            ("selector-subquery", "avg_over_time(m_total[2s:1s])", "moving"),
            ("map-subquery", "avg_over_time((abs(m_total))[2s:1s])", "moving"),
            ("scalar-subquery", "avg_over_time((m_total * 2)[2s:1s])", "moving"),
            ("window-subquery", "avg_over_time((last_over_time(m_total[2s]))[2s:1s])", "moving"),
        ], dense)

    # Both contributors infer the same absence labels. Only the gaps in their union produce a row.
    add_group("absence-gaps", [{"__name__": "m_total", "__unit__": unit, "job": "one"}
                               for unit in ("bytes", "seconds")], "float", [
        ("selector", 'absent(m_total{job="one"})', "moving"),
        ("window", 'absent_over_time(m_total{job="one"}[2s])', "moving"),
    ], ((1, 6), (2, 3)))

    names = '{__name__=~"a|b"}'
    for equal_after_removal in (False, True):
        labels = [{"__name__": metric, "job": "same" if equal_after_removal else metric}
                  for metric in ("a", "b")]
        add_group(
            "name-only" if equal_after_removal else "distinct-names-and-jobs",
            labels,
            "float_histogram",
            [
                ("histogram-header", f"histogram_count({names})", "instant"),
                ("nested", f"abs(histogram_count({names}))", "instant"),
                ("nested-trim", f"abs(histogram_count({names} >/ 2))", "instant"),
                ("filtered-header", f"histogram_count({names} > 0)", "instant"),
                ("fixed-nested", f"abs(histogram_count({names} @ 4))", "fixed"),
            ],
            dense,
        )

    # Aggregation keeps the requested type label. The outer range function removes it.
    for timing, ticks in [("together", dense), ("apart", ((1, 2), (5, 6))), ("one-empty", ((), range(1, 7)))]:
        for common in (False, True):
            labels = [{"__name__": "m_total", "__type__": ty, "job": "one" if common else ty}
                      for ty in ("counter", "gauge")]
            grouped = "sum by (__type__, job) (last_over_time(m_total[2s]))"
            add_group(f"outer-{timing}-{'same' if common else 'distinct'}", labels, "float", [
                ("kept-input-labels", "last_over_time(m_total[2s])", "moving"),
                ("direct-group", grouped, "moving"),
                ("computed-window", f"avg_over_time(({grouped})[2s:1s])", "moving"),
            ], ticks)
    return groups
