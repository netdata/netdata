# SPDX-License-Identifier: GPL-3.0-or-later
"""The differences that the search with generated queries found, each as the smallest query that shows it.

One entry for each cause and form, named after what it checks. known_differences.json lists those that the engine
still answers in another way. README.md, "Generated queries", tells how a new finding becomes an entry.
"""
import re

from generated_data import Series, histogram, number, wire


def floats(*lines):
    """Series of floats from text: `m{a="x"} 1@8 2.5@9` has 1 at 8 s and 2.5 at 9 s."""
    out = []
    for line in lines:
        name, labels, points = re.fullmatch(r"(\w+)\{(.*)\} (.*)", line).groups()
        out.append(Series(name, dict(re.findall(r'(\w+)="([^"]*)"', labels)),
                          [number(round(float(second) * 1000), float(value))
                           for value, second in (point.split("@") for point in points.split())]))
    return out


COUNT = floats('m{a="x"} 1@1 2@2 3@3 4@4 5@5 6@6 7@7 8@8 9@9 10@10')
ONE_AFTER_THE_OTHER = floats('m{a="x"} 1@9', 'n{a="x"} 2@10')
ONE_TYPE_AFTER_THE_OTHER = [*floats('m{__type__="gauge",a="x"} 1@9', 'm{__type__="counter",a="x"} 2@10'),
                            Series("h", {"__type__": "gauge", "a": "x"}, [histogram(9000, {0: 1})]),
                            Series("h", {"__type__": "counter", "a": "x"}, [histogram(10000, {0: 2})])]
FLOAT_AND_HISTOGRAM_TYPES = [*floats('h{__type__="gauge",a="x"} 1@8 1@9'),
                             Series("h", {"__type__": "counter", "a": "x"}, [histogram(9000, {0: 1})])]
JOINED_BY_A_LATER_SERIES = floats('m{a="x"} 1@5 1@6 1@7', 'm{a="y"} 2@2 2@3', 'm{a="z"} 4@2 4@3 4@4 4@5 4@6 4@7')
EQUAL_VALUES_WHERE_TYPES_TAKE_TURNS = [
    *floats('m{__type__="c",a="x"} 1@7 1@8', 'm{a="x"} 1@9 1@10', 'm{a="y"} 1@7 1@8 1@9 1@10'),
    Series("h", {"__type__": "c", "a": "x"}, [histogram(8000, {0: 1})]),
    Series("h", {"a": "x"}, [histogram(9000, {0: 1}), histogram(10000, {0: 1})]),
    Series("h", {"a": "y"}, [histogram(second * 1000, {0: 1}) for second in (8, 9, 10)])]
JOINED_BY_A_LATER_SERIES = floats('m{__type__="c",a="x"} 1@9', 'm{__type__="c",a="y"} 1@9 1@10', 'm{a="x"} 1@10')
JOINED_BY_AN_EARLIER_SERIES = floats('m{__type__="c",a="x"} 1@10', 'm{__type__="c",a="y"} 1@9 1@10', 'm{a="x"} 1@9')
JOINED_BY_A_SERIES_WITHOUT_A_POINT = floats('m{__type__="c",a="x"} 1@5', 'm{__type__="c",a="y"} 1@9 1@10',
                                            'm{a="x"} 1@9 1@10')
GROUPS_JOINED_BY_AN_EARLIER_GROUP = floats('m{__type__="c",a="x"} 1@9 1@10', 'm{__type__="c",a="x",b="1"} 1@8',
                                           'm{a="y",b="1"} 1@4 1@5 1@6', 'm{a="z",b="2"} 1@8 1@9')
INFO_WITH_A_TYPE = floats('m{instance="a"} 1@10', 'target_info{instance="a",__type__="gauge",v="1"} 1@10')
HISTOGRAM_WITH_INFO = [Series("h", {"instance": "a"}, [histogram(10000, {0: 1})]),
                       *floats('target_info{instance="a",v="1"} 1@10')]
TWO_SIGNS_OF_ZERO = floats('m{a="x"} 0@2 0@3 0@4', 'm{a="y"} -0@1 -0@2 -0@3 -0@4')
TWO_NAMES = floats('m{a="x"} 1@9 1@10', 'n{a="x"} 2@9 2@10')
SAME_AFTER_NAME = floats('m{a="x"} 1@10', 'm{a="y"} 1@10', 'n{a="x"} 1@10')
FIRST_SERIES_LATE = floats('m{a="x"} 1@10', 'm{a="y"} 1@8')
TYPED = floats('m{__type__="gauge",a="x"} 1@10', 'm{__type__="counter",a="x"} 1@10')
THREE_TYPES = [*TYPED, *floats('m{a="x"} 1@10')]
BUCKETS = floats('b{le="0.1"} 5@9 5@10', 'b{le="1"} 3@9 3@10', 'b{le="+Inf"} 9@9 9@10')     # not monotonic
MIXED = [Series("h", {"a": "x"}, [number(8000, 1.0), histogram(9000, {0: 1}), histogram(10000, {0: 2})]),
         *floats('h{a="y"} 1@8 2@9 3@10')]
FLOAT_THEN_MIXED = [*floats('m{a="x"} 1@9 1@10'),
                    Series("h", {"a": "x"}, [number(8000, 1.0), histogram(10000, {0: 1})])]
FLOAT_THEN_HISTOGRAM = [*floats('h{a="x"} 1@8'), Series("h", {"a": "y"}, [histogram(10000, {0: 2})])]
BUCKETS_FROM_ZERO = floats('b{le="0.1"} 0@8 4@9', 'b{le="1"} 4@8 8@9', 'b{le="+Inf"} 4@8 8@9')
HISTOGRAM_AT_THE_END = [Series("h", {}, [histogram(15000, {0: 1}), histogram(16000, {0: 2})])]
SECOND_SERIES_FAILS = floats('m{a="x"} 5@5 6@6 8@8 9@9', 'm{a="y"} 5@5 6@6 7@7 8@8 9@9')
AT_SEVEN = {"m": {"next_times": [7000], "message": "a lost block"}}
CUSTOM_BUCKETS = [Series("h", {}, [histogram(10000, {0: 1, 1: 2}, bounds=[1, 2])])]
MIXED_AT_ONE_END = [Series("g", {"a": "x"}, [histogram(8000, {0: 1}), number(9000, 1.0), number(10000, 1.0)]),
                    Series("h", {"a": "x"}, [number(8000, 1.0), number(9000, 1.0), histogram(10000, {0: 1})]),
                    *floats('g{a="y"} 1@8 1@9 1@10', 'h{a="y"} 1@8 1@9 1@10')]

INSTANT = {"mode": "instant", "time_ms": 10000}
RANGE = {"mode": "range", "start_ms": 8000, "end_ms": 10000, "step_ms": 1000}
REMOVE_NAMES_AT_ONCE = {"delayed_name_removal": False}

# Name, query, data, request, and storage faults if there are any. The profile is server-default.
STANDARD = [
    ("empty-subquery-range-function", "last_over_time(last_over_time(m[1s])[2s:7s])", COUNT, INSTANT),
    ("empty-subquery-timestamp", "last_over_time(timestamp(m)[2s:7s])", COUNT, INSTANT),
    ("empty-subquery-fixed-selector", "last_over_time(m @ start()[2s:7s])", COUNT, INSTANT),
    ("empty-subquery-fixed-window", "last_over_time(last_over_time(m[1s] @ 5)[2s:7s])", COUNT, INSTANT),
    ("empty-subquery-sort-gives-no-warning", "last_over_time(sort(m)[2s:7s])", COUNT, INSTANT),
    ("empty-subquery-quantile-gives-no-warning", "last_over_time(quantile(2, m)[2s:7s])", COUNT, INSTANT),
    ("absent-of-a-fixed-window-and-a-clock", "absent(last_over_time(m[1s] @ 5) + time())", COUNT, INSTANT),
    ("absent-of-a-calendar-function-of-a-fixed-window", "absent(day_of_week(last_over_time(m[1s] @ 5)))", COUNT,
     INSTANT),
    ("trim-a-clock-by-a-fixed-window", "time() </ last_over_time(m[1s] @ 5)", COUNT, INSTANT),
    ("trim-warns-of-each-kind-of-sample", "1 </ h", FLOAT_THEN_HISTOGRAM, RANGE),
    ("absent-over-time-of-a-subquery-over-two-names", 'absent_over_time({__name__=~"m|n"}[1s:])', TWO_NAMES, INSTANT),
    ("subquery-row-order-topk", "topk(1, last_over_time(m[5s:]))", FIRST_SERIES_LATE, INSTANT),
    ("subquery-row-order-sort", "sort(last_over_time(m[5s:]))", FIRST_SERIES_LATE, INSTANT),
    ("samples-of-a-fixed-scalar-parameter", "last_over_time(m[2s] @ 5) + scalar(m @ 3)", COUNT, RANGE),
    ("first-error-parameter-or-operand", 'topk(scalar(m), sum_over_time({__name__=~"m|n"}[1s]))', SAME_AFTER_NAME,
     INSTANT),
    ("parse-error-after-an-offset-expression-operand", "sum(m offset (1s * 2) + m)", COUNT, INSTANT),
    ("parse-error-after-an-offset-expression-parentheses", "m offset (1s * 2) / (3 atan2 5)", COUNT, INSTANT),
    ("warning-place-range-function-of-a-subquery", "sum(sum_over_time(h[5s:]))", MIXED, INSTANT),
    ("warning-place-two-operands", "sum(h) + sum(h @ 10)", MIXED, RANGE),
    ("warning-place-scalar-in-the-left-operand", "(m + scalar(sum(h))) + sum(h)", MIXED, INSTANT),
    ("warning-place-trim-in-the-right-operand", "m </ on (a) (h or (1 </ h))", FLOAT_THEN_MIXED, INSTANT),
    ("warning-place-operation-in-a-subquery", "rate((m and rate(m[2s]))[3s:])",
     floats('m{a="x"} 1@1 2@2 3@3 4@4 9@9 10@10'), RANGE | {"start_ms": 4000, "step_ms": 6000}),
    ("warning-place-argument-of-a-window", "predict_linear(h[3s:], scalar(sum(predict_linear(h[2s], 1))))",
     [Series("h", {"a": "x"}, [histogram(9000, {0: 1}), number(10000, 1.0)])], INSTANT),
    ("warning-place-argument-after-its-window", "sum_over_time(h[2s]) * scalar(sum(sum_over_time(h[3s])))", MIXED,
     RANGE),
    ("warning-place-argument-below-an-aggregation", "sum(h * scalar(sum(h)))", MIXED, INSTANT),
    ("warning-place-aggregation-of-an-aggregation", 'sum(sum by (__name__) ({__name__=~"h|m"}))',
     [Series("h", {"a": "x"}, [histogram(8000, {0: 1}), number(9000, 1.0)]),
      Series("h", {"a": "y"}, [histogram(8000, {0: 1})]), *floats('m{a="x"} 1@8')], RANGE),
    ("zero-count-of-custom-buckets-divided-by-zero", "(h / 0)[2s:]", CUSTOM_BUCKETS, INSTANT),
    ("fixed-parameter-beside-a-series-that-starts-late", "quantile(scalar(sum(h @ 10)), h)", HISTOGRAM_AT_THE_END,
     {"mode": "range", "start_ms": 9000, "end_ms": 16000, "step_ms": 7000, "lookback_ms": 300}),
    ("warning-place-quantile-of-a-quantile", "quantile(2, histogram_quantile(2, h))", CUSTOM_BUCKETS, INSTANT),
    ("warning-place-subquery-in-a-parameter", "quantile(scalar(sum_over_time((sum(g)[3s:1s]))), sum(h))",
     MIXED_AT_ONE_END, RANGE | {"lookback_ms": 500}),
    ("fixed-parameter-reads-its-own-range-only", "quantile(scalar(m @ 8), m)", COUNT, RANGE),
    ("timestamp-of-a-fixed-selector-reads-its-own-range-only", "timestamp(m @ 9 offset -1s) + m", COUNT,
     RANGE | {"lookback_ms": 500}),
    ("storage-error-below-an-aggregation-of-a-fixed-selector", "sum(m @ 9)", SECOND_SERIES_FAILS,
     INSTANT | {"lookback_ms": 5000}, AT_SEVEN),
    ("storage-error-below-an-aggregation-with-a-wide-step", "sum(m @ 9)", SECOND_SERIES_FAILS,
     RANGE | {"end_ms": 11000, "step_ms": 2000, "lookback_ms": 5000}, AT_SEVEN),
    ("storage-error-below-an-aggregation-of-a-fixed-window", "sum(changes(m[4s] @ 9))", SECOND_SERIES_FAILS, RANGE,
     AT_SEVEN),
    ("name-written-below-a-set-operation-in-a-subquery",
     'last_over_time((label_join(abs(m), "__name__", "-", "a") and n)[1s:])', TWO_NAMES, INSTANT),
    ("type-written-below-a-set-operation-in-a-subquery",
     'last_over_time((label_replace(abs(m), "__type__", "gauge", "", "") and on (a) n)[1s:])', TWO_NAMES, INSTANT),
    ("label-function-joins-the-rows-of-new-groups-below-topk",
     'topk(5, label_replace(count_values("x", m), "x", "", "", ""))', COUNT, RANGE | {"delayed_name_removal": True}),
    ("rows-of-a-subquery-that-lose-their-type-and-become-equal",
     'sum(last_over_time((label_replace(abs(m), "__type__", "gauge", "", "") or abs(n))[2s:1s]))', ONE_AFTER_THE_OTHER,
     INSTANT | {"lookback_ms": 500}),
    ("rows-of-a-subquery-that-keep-their-type",
     'sum(last_over_time((label_replace(m, "__type__", "gauge", "", "") or n)[2s:1s]))', ONE_AFTER_THE_OTHER,
     INSTANT | {"lookback_ms": 500}),
    ("type-written-above-absent-over-time-in-a-subquery",
     'last_over_time((label_replace(absent_over_time(m[1s]), "__type__", "gauge", "", ""))[1s:])', [], INSTANT),
    ("type-written-above-absent-in-a-subquery",
     'last_over_time((label_replace(absent(m), "__type__", "gauge", "", ""))[1s:])', [], INSTANT),
    ("type-written-above-a-window-that-a-product-stripped",
     'last_over_time((label_join(last_over_time((last_over_time(m[2s]) * 1)[1s:]), "__type__", "", "a"))[1s:])',
     ONE_AFTER_THE_OTHER, INSTANT),
    ("name-of-a-float-and-a-histogram-row-that-a-label-function-joins",
     'label_replace(label_replace(h, "x", "1", "", "") or histogram_count(h), "x", "1", "", "")', HISTOGRAM_AT_THE_END,
     INSTANT | {"time_ms": 16000, "delayed_name_removal": True}),
    ("name-of-a-joined-float-row-above-a-comparison",
     'label_replace(label_replace(h, "x", "1", "", "") or histogram_count(h), "x", "1", "", "") > 0',
     HISTOGRAM_AT_THE_END, INSTANT | {"time_ms": 16000, "delayed_name_removal": True}),
    ("type-written-above-a-product-and-filtered", 'label_replace(m * 1, "__type__", "z", "", "") > 0',
     ONE_TYPE_AFTER_THE_OTHER, RANGE | {"lookback_ms": 500}),
    ("type-written-below-histogram-count", 'histogram_count(label_replace(h, "__type__", "z", "", ""))',
     ONE_TYPE_AFTER_THE_OTHER, RANGE | {"lookback_ms": 500}),
    ("filter-above-a-label-function-that-joins-windows", 'label_replace(last_over_time(m[1s]), "a", "z", "", "") > 0',
     FIRST_SERIES_LATE, RANGE),
    ("float-and-histogram-row-joined-by-two-negations", "sum(-(-h))", FLOAT_AND_HISTOGRAM_TYPES, RANGE),
    ("row-of-a-subquery-that-a-later-series-gives-its-mark",
     'sum(last_over_time(label_replace(label_replace(label_replace(-m, "__name__", "", "a", "x"), '
     '"__type__", "g", "a", "x|y"), "a", "", "", "")[8s:1s]))',
     JOINED_BY_A_LATER_SERIES, RANGE | {"start_ms": 2000, "end_ms": 7000, "lookback_ms": 900}),
    ("quantiles-of-series-that-take-turns-and-are-filtered", "histogram_quantile(0.5, h) > 0", ONE_TYPE_AFTER_THE_OTHER,
     RANGE | {"lookback_ms": 500}),
    ("topk-keeps-its-choice-between-equal-rows", "count(last_over_time((topk(1, abs(m)))[4s:1s]))",
     EQUAL_VALUES_WHERE_TYPES_TAKE_TURNS, INSTANT | {"lookback_ms": 500}),
    ("topk-keeps-its-choice-above-a-minus", "count(last_over_time((topk(1, -m))[4s:1s]))", JOINED_BY_A_LATER_SERIES,
     INSTANT | {"lookback_ms": 500}),
    ("topk-above-a-minus-with-a-first-series-that-comes-later", "count(last_over_time((topk(1, -m))[4s:1s]))",
     JOINED_BY_AN_EARLIER_SERIES, INSTANT | {"lookback_ms": 500}),
    ("topk-above-a-minus-with-a-first-series-without-a-point", "topk(1, last_over_time((-m)[4s:1s]))",
     JOINED_BY_A_SERIES_WITHOUT_A_POINT, INSTANT | {"lookback_ms": 500}),
    ("topk-keeps-its-choice-above-the-minus-of-a-window",
     "count(last_over_time((topk(1, -last_over_time(m[500ms])))[4s:1s]))", JOINED_BY_A_LATER_SERIES, INSTANT),
    ("topk-keeps-its-choice-above-the-minus-of-a-subquery",
     "count(last_over_time((topk(1, -last_over_time(m[500ms:500ms])))[4s:1s]))", JOINED_BY_A_LATER_SERIES,
     INSTANT | {"lookback_ms": 400}),
    ("topk-keeps-its-choice-between-joined-groups",
     'count(last_over_time((topk(1, last_over_time((label_join(min by (a, b) (m), "b", "-", "a"))[2s:1s])))[8s:1s]))',
     GROUPS_JOINED_BY_AN_EARLIER_GROUP, INSTANT | {"lookback_ms": 500}),
    ("bottomk-keeps-its-choice-between-equal-quantiles",
     "count(last_over_time((bottomk(1, histogram_quantile(0.5, h)))[3s:1s]))", EQUAL_VALUES_WHERE_TYPES_TAKE_TURNS,
     INSTANT | {"lookback_ms": 500}),
    ("absent-over-time-in-parentheses-drops-the-type", '(absent_over_time(nosuch{__type__="g"}[2s]))', COUNT,
     INSTANT | {"delayed_name_removal": True}),
]
# The same for the profile upstream-tests.
UPSTREAM = [
    ("smoothed-selector-below-an-aggregation", "sum(m smoothed)", COUNT, INSTANT),
    ("anchored-selector-below-topk", "topk(1, m anchored)", COUNT, INSTANT),
    ("empty-subquery-refused-modifier-gives-no-error", "last_over_time(last_over_time(m[1s] anchored)[2s:7s])", COUNT,
     INSTANT),
    ("empty-subquery-smoothed-rate", "last_over_time(rate(m[1s] smoothed)[3s:7s])", floats('m{a="x"} 1@7'),
     {"mode": "instant", "time_ms": 5500, "lookback_ms": 2000}),
    ("refused-modifier-below-a-function-of-a-sum", "abs(last_over_time(m[1s] anchored) + n)", COUNT, INSTANT),
    ("histogram-count-of-anchored-resets", "histogram_count(resets(m[2s] anchored))", COUNT, RANGE),
    ("histogram-quantiles-of-a-fixed-window-and-a-clock", 'histogram_quantiles(last_over_time(b[1s] @ 9), "q", time())',
     BUCKETS, INSTANT),
    ("histogram-quantiles-of-a-fixed-rate-and-a-clock", 'histogram_quantiles(rate(b[2s] @ 9), "q", time() * 0 + 0.7)',
     BUCKETS_FROM_ZERO, RANGE),
    ("quantile-of-two-signs-of-zero-follows-the-rows-of-a-subquery", "1 / quantile(1, last_over_time(m[3s:1s]))",
     TWO_SIGNS_OF_ZERO, RANGE | {"start_ms": 1000, "end_ms": 4000}),
    ("subquery-row-order-limitk", "limitk(1, last_over_time(m[5s:]))", FIRST_SERIES_LATE, INSTANT),
    ("or-drops-the-name-below-topk", "topk(1, abs(m) or n)", TWO_NAMES, INSTANT),
    ("or-drops-the-name-below-a-filter", "(abs(m) or n) > 0", TWO_NAMES, INSTANT),
    ("sort-keeps-the-name-of-a-smoothed-selector", "sort(m smoothed)", COUNT, INSTANT | REMOVE_NAMES_AT_ONCE),
    ("equal-quantiles-of-fixed-buckets-below-sum", 'sum(histogram_quantiles(b @ 9, "q", 0.5, 0.5))', BUCKETS, RANGE),
    ("equal-quantiles-out-of-range-warn-before-the-error", 'histogram_quantiles(b @ 9, "q", 2, 2)', BUCKETS, RANGE),
    ("equal-quantiles-out-of-range-in-a-subquery", 'last_over_time(histogram_quantiles(b, "q", 2, 2)[1s:])', BUCKETS,
     INSTANT),
    ("equal-quantiles-in-a-subquery-of-one-step", 'rate(histogram_quantiles(b, "q", 1, 1)[1s:])', BUCKETS, INSTANT),
    ("equal-quantiles-below-sum-in-a-subquery", 'last_over_time(sum(histogram_quantiles(b, "q", 1, 1))[2s:1])',
     BUCKETS, INSTANT),
    ("histogram-quantiles-with-an-empty-label-name", 'histogram_count(histogram_quantiles(m, "", 1))',
     floats('m{le="1"} 1@10'), INSTANT | REMOVE_NAMES_AT_ONCE),
    ("smoothing-factor-of-one-in-a-subquery", "double_exponential_smoothing(m[1s:], 1, time())", floats('m{a="x"} 1@8'),
     RANGE | {"step_ms": 2000}),
    ("label-join-keeps-the-type-of-a-sorted-vector", 'label_join(sort(abs(m)), "__name__", "")', TYPED[:1], INSTANT),
    ("equal-labels-after-the-type-is-dropped-below-topk", "topk(3, m % on (__type__, a) m)", TYPED, INSTANT),
    ("equal-labels-after-the-type-is-dropped-below-a-filter", "(m % on (__type__, a) m) > -1", TYPED, INSTANT),
    ("equal-series-error-names-the-metric", "hour() + ignoring (b) hour(sum_over_time(m[1s] @ 10))",
     floats('m{b="1"} 1@10', 'm{b="2"} 1@10'), INSTANT),
    ("equal-series-error-comes-with-the-infos", "sum by (__type__) (rate(m[2s] @ 10)) + fill_right(7) vector(1)",
     floats('m{a="x"} 1@9 2@10', 'm{__type__="gauge"} 1@9 2@10'), RANGE),
    ("histogram-quantiles-of-a-fixed-window-count-its-samples",
     'histogram_quantiles(last_over_time(b[1s] @ 9), "q", 1)', BUCKETS, RANGE),
    ("equal-quantiles-of-mixed-samples-warn-before-the-error", 'histogram_quantiles(h @ 10, "q", 0, 0)', MIXED, RANGE),
    ("error-of-a-fixed-label-function-has-no-annotations", 'label_replace(rate(h[2s] @ 10), "a", "z", "", "")', MIXED,
     INSTANT),
    ("info-of-info-with-a-negative-name-matcher", 'info(abs(info(-b_info)), {os="linux",__name__!="target_info"})',
     floats('b_info{i="a",os="z"} 1@10'), INSTANT),
    ("failed-parameter-in-a-subquery-beside-an-operand",
     "n + max_over_time(topk(scalar(last_over_time(m[1s] anchored)), n)[1s:1s])", TWO_NAMES, INSTANT),
    ("equal-labels-below-info-fail-before-a-parameter", "info(m % on (__type__, a) m) + on() topk(scalar(nosuch), m)",
     TYPED, RANGE | {"start_ms": 10000}),
    ("start-timestamp-of-an-empty-label-name", 'absent(start_timestamp(histogram_quantiles(m, "", 1)))',
     floats('m{le="1"} 1@10'), INSTANT | REMOVE_NAMES_AT_ONCE),
    ("three-rows-with-equal-labels-in-a-subquery", "count(last_over_time((m * on (__type__, a) m)[1s:1s]))",
     THREE_TYPES, INSTANT),
    ("name-written-below-info", 'label_replace(info(label_replace(-m, "__name__", "k", "", "")), "z", "v", "", "")',
     COUNT, INSTANT | REMOVE_NAMES_AT_ONCE),
    ("operator-drops-the-type-of-an-info-series", "info(abs(m)) * 2", INFO_WITH_A_TYPE, INSTANT | REMOVE_NAMES_AT_ONCE),
    ("label-function-keeps-the-type-of-an-info-series", 'label_replace(info(abs(m)), "z", "v", "", "")',
     INFO_WITH_A_TYPE, INSTANT | REMOVE_NAMES_AT_ONCE),
    ("equal-labels-after-info-fail-before-a-histogram-function",
     'histogram_quantile(1, info(sum_over_time({__name__=~"h|target_info"}[1s])))', HISTOGRAM_WITH_INFO,
     RANGE | REMOVE_NAMES_AT_ONCE),
    ("warning-of-an-argument-beside-a-selection-error",
     "double_exponential_smoothing(m[4s], scalar(quantile(2, n)), 0.5)", TWO_NAMES, RANGE,
     {"m": {"set_error": "m is gone"}}),
]


def cases():
    return [{"request": {"id": name, "query": query, "profile": profile, "subquery_step_ms": 1000} | request,
             "dataset": wire(data), "faults": faults[0] if faults else {}}
            for profile, entries in (("server-default", STANDARD), ("upstream-tests", UPSTREAM))
            for name, query, data, request, *faults in entries]
