"""Original expressions for single-selector clocks, projections and retained replay."""

from copy import deepcopy

from info_cases import series


def cases():
    output = []

    def add(ident, records, bodies, lookback=1500, faults=None):
        for profile in ("server-default", "upstream-tests"):
            for index, body in enumerate(bodies):
                for route, query, mode, start in (
                    ("instant", body, "instant", 4000),
                    ("range", body, "range", 1000),
                    ("matrix", f"({body})[4s:1s]", "instant", 4000),
                    ("fold", f"count_over_time(({body})[4s:1s])", "instant", 4000),
                ):
                    output.append(
                        {
                            "request": {
                                "id": f"scheduled:{ident}:{profile}:{index}:{route}",
                                "query": query,
                                "profile": profile,
                                "mode": mode,
                                "time_ms": 4000,
                                "start_ms": start,
                                "end_ms": 4000,
                                "step_ms": 1000,
                                "lookback_ms": lookback,
                                "subquery_step_ms": 1000,
                            },
                            "dataset": {
                                "schema_version": 1,
                                "series": deepcopy(records),
                            },
                            "faults": deepcopy(faults or {}),
                        }
                    )

    clock = series(
        {"__name__": "m", "instance": "one"},
        [(1000, 2.0, "float"), (3000, 2.0, "float")],
    )
    for point, start in zip(clock["points"], (100, 2500), strict=True):
        point["start_time_ms"] = start
    add(
        "clocks",
        [clock],
        (
            "timestamp(m)",
            "start_timestamp(m)",
            "start_timestamp(m offset 500ms)",
            "time()*(m@1)",
            "(m@1)*time()",
            "3>((m@1)*time())",
            "3>bool((m@1)*time())",
            "timestamp(abs(m))",
            "timestamp(start_timestamp(m@1))",
        ),
    )
    add(
        "projection",
        [
            series(
                {"__name__": "m", "instance": "1"},
                [(i * 1000, -3.0 * i, "float") for i in range(1, 5)],
            ),
            series(
                {"__name__": "m", "instance": "0"},
                [(i * 1000, -2.0 * i, "float") for i in range(1, 5)],
            ),
        ],
        (
            'label_join(round(abs(m),0.5),"row","-","instance")',
            'label_replace(round(abs(m),0.5),"row","$1","instance","(.+)")',
            'label_join(abs(m),"__name__","-","instance")*time()',
            "round(clamp(abs(m),2,time()*4),0.5)",
        ),
    )
    # Without delayed name removal Go drops a name at every name-dropping step, also one that a
    # label call wrote after an earlier drop; a comparison keeps it.
    add(
        "written-name",
        [
            series(
                {"__name__": "m", "instance": "1"},
                [(i * 1000, -3.0 * i, "float") for i in range(1, 5)],
            ),
            series(
                {"__name__": "m", "instance": "0"},
                [(i * 1000, -2.0 * i, "float") for i in range(1, 5)],
            ),
        ],
        (
            'topk(5,label_join(abs(m),"__name__","-","instance")*time())',
            'sum by(__name__)(label_replace(abs(m),"__name__","x$1","instance","(.+)")*2)',
            '-label_join(abs(m),"__name__","-","instance")',
            'abs(label_join(abs(m),"__name__","-","instance"))',
            'label_join(abs(m),"__name__","-","instance") > 1',
        ),
    )
    # Go's label calls drop no reserved label: without delayed removal a name or type that one call
    # wrote stays through later calls, until a name-dropping step.
    written = 'label_replace(abs(m),"__name__","x$1","instance","(.+)")'
    add(
        "written-chain",
        [
            series(
                {"__name__": "m", "instance": "1"},
                [(i * 1000, -3.0 * i, "float") for i in range(1, 5)],
            ),
            series(
                {"__name__": "m", "instance": "0"},
                [(i * 1000, -2.0 * i, "float") for i in range(1, 5)],
            ),
            series(
                {"__name__": "n", "instance": "0"},
                [(i * 1000, 1.0 * i, "float") for i in range(1, 5)],
            ),
        ],
        (
            f'sum by(__name__)(label_replace({written},"instance","","instance",".*"))',
            f'label_replace({written},"instance","","instance",".*") + on(instance) n',
            'count by(__name__)(label_join(label_join(abs(m),"__name__","-","instance"),'
            '"other","-","instance"))',
            'count by(__type__,__unit__)(label_replace(label_replace(abs(m),"__type__","gauge","",""),'
            '"__unit__","u","",""))',
            f'sum by(__name__)(label_replace({written},"a","b","","")*2)',
            'sum by(__name__)(label_replace(label_replace(label_replace(abs(m),"a","b","",""),'
            '"__name__","x$1","instance","(.+)"),"c","d","",""))',
        ),
    )
    # Go's histogram_count, _sum and _avg drop only the name (functions.go 2044-2048): without delayed
    # removal a type or unit that a label call wrote after an earlier drop stays for their consumers.
    written_type = 'label_replace(h*2,"__type__","gauge","","")'
    add(
        "written-type",
        [
            series(
                {"__name__": "h", "__type__": "histogram", "instance": "0"},
                [(i * 1000, 1.0 * i, "float_histogram") for i in range(1, 5)],
            ),
            series(
                {"__name__": "h", "__type__": "histogram", "instance": "1"},
                [(i * 1000, 2.0 * i, "float_histogram") for i in range(1, 5)],
            ),
        ],
        (
            f"count by(__type__)(histogram_count({written_type}))",
            'topk(5,histogram_sum(label_replace(-h,"__type__","gauge","","")))',
            'count by(__unit__)(histogram_avg(label_join(rate(h[2s]),"__unit__","-","instance")))',
            f'count by(__type__)(label_replace(histogram_count({written_type}),"a","b","",""))',
        ),
    )
    add(
        "mixed",
        [
            series(
                {"__name__": "m", "instance": "one"},
                [
                    (1000, 1.0, "float"),
                    (2000, 7.0, "float_histogram"),
                    (3000, 2.0, "float"),
                ],
            )
        ],
        (
            "m == bool 1",
            "abs(m)",
            "histogram_count(m*2)",
            "histogram_sum(m/2)",
            "histogram_avg(m)",
            "histogram_stdvar(m)",
            "histogram_stddev(m)",
        ),
        lookback=1,
    )
    add(
        "disjoint-projection",
        [
            series({"__name__": "a", "instance": "one"}, [(1000, -0.0, "float")]),
            series({"__name__": "b", "instance": "one"}, [(3000, 2.0, "float")]),
        ],
        (
            '-{__name__=~"a|b"}',
            'abs({__name__=~"a|b"})',
            'label_replace({__name__=~"a|b"},"__name__","same","__name__",".*")*1',
        ),
        lookback=1,
    )
    # Two series that end with the same labels at different steps are one series (engine.go rangeEval).
    merged = '{__name__=~"a|b"}'
    add(
        "disjoint-merge",
        [
            series({"__name__": "a", "instance": "one"}, [(1000, -1.5, "float")]),
            series({"__name__": "b", "instance": "one"}, [(3000, 2.5, "float")]),
            series({"__name__": "c", "instance": "two"}, [(i * 1000, 0.5 * i, "float") for i in range(1, 5)]),
        ],
        (
            f"ceil({merged})",
            f"{merged}+0",
            f"{merged}>bool 0",
            f"topk(1,abs({merged}))",
            f"sort(-{merged})",
            f"abs(sum by(__name__)({merged}))",
        ),
    )
    stale = "7ff0000000000002"
    add(
        "stale-merge",
        [
            series({"__name__": "a", "instance": "one"},
                   [(1000, 1.0, "float"), (2000, stale, "float"), (3000, 3.0, "float"), (4000, stale, "float")]),
            series({"__name__": "b", "instance": "one"},
                   [(2000, -2.0, "float"), (3000, stale, "float"), (4000, -4.0, "float")]),
        ],
        (
            f"ceil({merged})",
            f"topk(1,abs({merged}))",
            f"abs(sum by(__name__)({merged}))",
        ),
    )
    # last_over_time and first_over_time keep the labels (engine.go:2314), the maps above check and join them
    # per step (rangeEval); a filter above cannot hide a duplicate, nor the matrix check of max_over_time (2512).
    add(
        "window-merge",
        [
            series({"__name__": "a", "instance": "one"}, [(1000, -1.5, "float"), (3000, 3.5, "float")]),
            series({"__name__": "b", "instance": "one"}, [(2000, 2.5, "float"), (4000, -4.5, "float")]),
        ],
        (
            f"abs(last_over_time({merged}[1s]))",
            f"last_over_time({merged}[1s])*2",
            f"abs(first_over_time({merged}[1s]))>1",
            f"sgn(last_over_time({merged}[1s])) or vector(7)",
            f"max_over_time({merged}[1s])>100",
        ),
    )
    add(
        "window-touch",
        [
            series({"__name__": "a", "instance": "one"},
                   [(1000, 1.0, "float"), (2000, 2.0, "float"), (3000, 3.0, "float")]),
            series({"__name__": "b", "instance": "one"}, [(3000, -4.0, "float"), (4000, -5.0, "float")]),
        ],
        (
            f"abs(last_over_time({merged}[1s]))",
            f"abs(last_over_time({merged}[1s]))>3.5",
        ),
    )
    # Go reads the window's whole range (engine.go:1450-1480) before a map checks its steps (1597-1601): a storage
    # error after the duplicate's step (3s) wins. Without the name the series differ only in __type__, which the
    # immediate maps drop too.
    typed = [
        series({"__name__": "m", "__type__": "gauge", "instance": "one"},
               [(1000, 1.0, "float"), (2000, 2.0, "float"), (3000, 3.0, "float")]),
        series({"__name__": "m", "__type__": "counter", "instance": "one"},
               [(3000, -4.0, "float"), (4000, -5.0, "float")]),
    ]
    window_bodies = ("abs(last_over_time(m[1s]))", "last_over_time(m[1s])*2", "abs(last_over_time(m[1s]))>3.5")
    add("window-fault-late", typed, window_bodies,
        faults={"m": {"next_times": [4000], "message": "late fault"}})
    add("window-fault-eof", typed, window_bodies,
        faults={"m": {"next_eof": True, "seek_eof": True, "message": "eof fault"}})
    # A name-dropping function over a subquery window checks its matrix at any steps (engine.go:2512), also below a
    # map, an aggregation or another subquery.
    add(
        "subquery-window",
        [
            series({"__name__": "a", "instance": "one"}, [(1000, 1.5, "float"), (3000, 3.5, "float")]),
            series({"__name__": "b", "instance": "one"}, [(2000, -2.5, "float"), (4000, -4.5, "float")]),
        ],
        (
            f"max_over_time({merged}[1s:1s])",
            f"max_over_time({merged}[1s:1s])>0",
            f"sum by(instance)(count_over_time({merged}[2s:1s]))",
            f"abs(rate({merged}[2s:500ms]))",
        ),
    )
    # A float and a histogram with the same final labels at one step: delayed removal keeps them in their
    # lanes at the end of the range (engine.go:4345-4398); rangeEval fails on the step (1599-1601).
    add(
        "lane-merge",
        [
            series({"__name__": "a", "instance": "one"},
                   [(1000, 1.0, "float"), (2000, 2.0, "float"), (3000, 3.0, "float")]),
            series({"__name__": "b", "instance": "one"},
                   [(3000, -5.0, "float_histogram"), (4000, -6.0, "float_histogram")]),
        ],
        (f"{merged}*2", f"{merged}/2", f"2*{merged}"),
    )
    selector = '{__name__=~"a|b"}'
    duplicate = [
        series(
            {"__name__": name, "instance": "one"},
            [(1000, 1.0, "float"), (3000, 2.0, "float")],
        )
        for name in ("a", "b")
    ]
    add(
        "duplicates",
        duplicate,
        (f"abs({selector})>3", f"-({selector}*1)", f"round({selector},0.5)"),
    )
    return output
