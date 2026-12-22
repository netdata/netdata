// SPDX-License-Identifier: GPL-3.0-or-later
//! Whole queries of the options that the `upstream-tests` profile sets: experimental functions, anchored and smoothed
//! selectors, and delayed name removal. Expected answers: the pinned Prometheus with the same data.
use super::*;
use crate::histogram::FloatHistogram;
use crate::model::result::{OwnedLabels, OwnedValue};
use crate::testing::{
    samples::{Sample, SampleValue},
    test_storage::FixtureProvider,
};

const INSTANT: QueryRequest = QueryRequest::Instant { time_ms: 10_000 };
const ONE_STEP: QueryRequest = QueryRequest::Range {
    start_ms: 10_000,
    end_ms: 10_000,
    step_ms: 1000,
};
const BETWEEN: QueryRequest = QueryRequest::Instant { time_ms: 9500 };
const RANGE: QueryRequest = range(1000);
const WIDE_RANGE: QueryRequest = range(2000);

const fn range(step_ms: i64) -> QueryRequest {
    QueryRequest::Range {
        start_ms: 8000,
        end_ms: 10_000,
        step_ms,
    }
}

/// A query, its times, whether names go at the end of the query, its answer, and its samples if it does not fail.
type Case = (
    &'static str,
    QueryRequest,
    bool,
    &'static [&'static str],
    Option<u64>,
);

fn float<const FACTOR: usize>(index: usize) -> Sample {
    Sample {
        time_ms: (index as i64 + 1) * 1000,
        start_time_ms: 0,
        value: SampleValue::Float((FACTOR * (index + 1)) as f64),
    }
}

fn histogram(index: usize) -> Sample {
    let count = (index + 1) as f64;
    Sample {
        value: SampleValue::FloatHistogram(FloatHistogram {
            zero_threshold: 0.001,
            zero_count: count,
            count,
            sum: count,
            ..FloatHistogram::default()
        }),
        ..float::<1>(index)
    }
}

/// Eleven samples, one each second: at n seconds, a series has n times its factor.
fn provider(page: usize) -> FixtureProvider {
    let series: [(&str, fn(usize) -> Sample); 9] = [
        ("b a=x le=0.5", float::<3>),
        ("b a=x le=1", float::<2>),
        ("b a=x le=+Inf", float::<5>),
        ("h a=x", histogram),
        ("m __type__=counter a=x", float::<1>),
        ("m __type__=gauge a=x", float::<2>),
        ("n a=x", float::<4>),
        ("target_info instance=i job=j region=eu", float::<1>),
        ("v __type__=gauge instance=i job=j", float::<1>),
    ];
    let mut provider = FixtureProvider::new(11, page, series.len());
    for (target, (labels, sample)) in provider.series.iter_mut().zip(series) {
        let (name, labels) = labels.split_once(' ').expect("labels");
        target.labels = vec![(b"__name__".to_vec(), name.into())];
        for (name, value) in labels.split(' ').filter_map(|label| label.split_once('=')) {
            target.labels.push((name.into(), value.into()));
        }
        target.source.counters = Default::default();
        target.source.sample = sample;
    }
    provider
}

fn labels(labels: &OwnedLabels) -> String {
    let text = |bytes: &[u8]| String::from_utf8(bytes.to_vec()).unwrap();
    let mut name = String::new();
    let mut others = Vec::new();
    for label in &labels.0 {
        if label.name[..] == *b"__name__" {
            name = text(&label.value);
        } else {
            others.push(format!("{}=\"{}\"", text(&label.name), text(&label.value)));
        }
    }
    format!("{name}{{{}}}", others.join(","))
}

/// The rows (those of a range in the order of their text) or the error, then the annotations.
fn answer(report: &ExecutionReport<CollectedResult>, sorted: bool) -> Vec<String> {
    let text = |bytes: &[u8]| String::from_utf8(bytes.to_vec()).unwrap();
    let mut lines: Vec<_> = match &report.result {
        Ok(result) if result.series.is_empty() => vec!["(empty)".into()],
        Ok(result) => result
            .series
            .iter()
            .map(|series| {
                let mut line = labels(&series.labels);
                for point in &series.points {
                    let OwnedValue::Float(value) = point.value else {
                        panic!("expected float");
                    };
                    line += &format!(" {value}@{}s", point.time_ms as f64 / 1000.0);
                }
                line
            })
            .collect(),
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(message))) => {
            vec![format!("error: {message}")]
        }
        Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) => {
            vec![format!("error: {}", text(message))]
        }
        Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(message))) => {
            vec![format!("error: {}", text(message))]
        }
        Err(error) => panic!("{error:?}"),
    };
    if sorted {
        lines.sort_unstable();
    }
    let mut notes: Vec<_> = report
        .annotations
        .iter()
        .map(|note| text(&note.message))
        .collect();
    notes.sort_unstable();
    lines.extend(notes);
    lines
}

fn check(cases: &[Case]) {
    for page in [1, 17, 1024] {
        for &(source, request, delayed_name_removal, expected, samples) in cases {
            let provider = provider(page);
            let engine = Engine::default();
            let mut options = EngineOptions {
                lookback_ms: 1000,
                no_step_subquery_interval_ms: 1000,
                start_timestamps: true,
                delayed_name_removal,
                ..EngineOptions::default()
            };
            options.parser.experimental_functions = true;
            options.parser.extended_range_selectors = true;
            let control = Control::default();
            let query = engine
                .compile(source.as_bytes(), options, &control)
                .unwrap();
            let report = query.collect_reported(&provider, request, &control);
            let sorted = matches!(request, QueryRequest::Range { .. });
            assert_eq!(answer(&report, sorted), expected, "{source} at page {page}");
            if let Some(samples) = samples {
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    samples,
                    "{source}"
                );
            }
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn a_binary_operation_leaves_the_call_of_its_left_operand_to_the_operand() {
    // The error of the call is the operand's: the operation itself has no range to check.
    check(&[
        (
            "abs(last_over_time(m[1s] anchored) + n)",
            INSTANT,
            true,
            &[
                "error: anchored modifier can only be used with: changes, delta, increase, rate, resets - not with last_over_time",
            ],
            None,
        ),
        (
            "sum(deriv(m[2s] smoothed) or n)",
            RANGE,
            true,
            &[
                "error: smoothed modifier can only be used with: delta, increase, rate - not with deriv",
            ],
            None,
        ),
        (
            "abs(rate(m[2s] anchored) + on(a, __type__) m)",
            INSTANT,
            true,
            &[
                "error: vector cannot contain metrics with the same labelset",
                r#"PromQL info: metric might not be a counter, name does not end in _total/_sum/_count/_bucket: "m" (1:10)"#,
            ],
            None,
        ),
    ]);
}

#[test]
fn a_failed_smoothing_factor_releases_the_rows_of_a_subquery() {
    // The factor fails at the first step. The subquery goes on, so that its own error can precede this one.
    check(&[
        (
            "double_exponential_smoothing(m[1s:], 0.5, time())",
            WIDE_RANGE,
            true,
            &["error: invalid trend factor. Expected: 0 < tf < 1, got: 8.000000"],
            None,
        ),
        (
            "sum(double_exponential_smoothing(m[1s:1s], time(), 0.5))",
            WIDE_RANGE,
            false,
            &["error: invalid smoothing factor. Expected: 0 < sf < 1, got: 8.000000"],
            None,
        ),
        (
            "double_exponential_smoothing(h[1s:], 1, time())",
            WIDE_RANGE,
            true,
            &["error: invalid smoothing factor. Expected: 0 < sf < 1, got: 1.000000"],
            None,
        ),
        (
            "double_exponential_smoothing(m[3s:1s], 0.5, (19 - 2 * time()) / 4)",
            RANGE,
            true,
            &["error: invalid trend factor. Expected: 0 < tf < 1, got: -0.250000"],
            None,
        ),
    ]);
}

#[test]
fn a_call_that_reads_only_statistics_takes_an_anchored_range() {
    check(&[
        (
            "histogram_count(resets(h[2s] anchored))",
            RANGE,
            true,
            &["(empty)"],
            Some(99),
        ),
        (
            "sum(changes(h[2s] anchored))",
            RANGE,
            true,
            &["{} 2@8s 2@9s 2@10s"],
            Some(99),
        ),
        (
            "histogram_sum(changes(h[2s] anchored))",
            INSTANT,
            true,
            &["(empty)"],
            Some(33),
        ),
        (
            "sum(histogram_count(resets(h[2s] anchored)))",
            RANGE,
            false,
            &["(empty)"],
            Some(99),
        ),
    ]);
}

#[test]
fn a_smoothed_instant_selector_stands_below_every_parent() {
    // Between two samples, a smoothed value lies on the line that joins them.
    check(&[
        ("sum(m smoothed)", BETWEEN, true, &["{} 28.5@9.5s"], Some(0)),
        ("sum(m anchored)", BETWEEN, true, &["{} 27@9.5s"], Some(2)),
        (
            "sum(m smoothed)",
            RANGE,
            true,
            &["{} 24@8s 27@9s 30@10s"],
            Some(0),
        ),
        (
            "sum by(a)(m smoothed @ 9.5)",
            RANGE,
            true,
            &[r#"{a="x"} 28.5@8s 28.5@9s 28.5@10s"#],
            Some(0),
        ),
        (
            "topk(1, m smoothed)",
            BETWEEN,
            true,
            &[r#"m{__type__="gauge",a="x"} 19@9.5s"#],
            Some(0),
        ),
        (
            r#"count_values("v", m smoothed)"#,
            BETWEEN,
            true,
            &[r#"{v="9.5"} 1@9.5s"#, r#"{v="19"} 1@9.5s"#],
            Some(0),
        ),
        (
            "quantile(0.5, m smoothed)",
            BETWEEN,
            false,
            &["{} 14.25@9.5s"],
            Some(0),
        ),
        ("absent(m smoothed)", BETWEEN, true, &["(empty)"], Some(0)),
        (
            "absent(nosuch smoothed)",
            BETWEEN,
            true,
            &["{} 1@9.5s"],
            Some(0),
        ),
        (
            "sort(m smoothed)",
            BETWEEN,
            false,
            &[
                r#"m{__type__="counter",a="x"} 9.5@9.5s"#,
                r#"m{__type__="gauge",a="x"} 19@9.5s"#,
            ],
            Some(0),
        ),
        (
            "sort_desc(m smoothed)",
            BETWEEN,
            true,
            &[
                r#"m{__type__="gauge",a="x"} 19@9.5s"#,
                r#"m{__type__="counter",a="x"} 9.5@9.5s"#,
            ],
            Some(0),
        ),
        (
            "histogram_quantile(1, b smoothed)",
            BETWEEN,
            true,
            &[
                r#"{a="x"} 1@9.5s"#,
                r#"PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) for metric name "b", from buckets 1 to 1, with a max diff of 9.5, over 1 samples from 1970-01-01T00:00:09Z to 1970-01-01T00:00:09Z (1:23)"#,
            ],
            Some(0),
        ),
        (
            r#"label_replace(m smoothed, "c", "d", "", "")"#,
            BETWEEN,
            false,
            &[
                r#"m{__type__="counter",a="x",c="d"} 9.5@9.5s"#,
                r#"m{__type__="gauge",a="x",c="d"} 19@9.5s"#,
            ],
            Some(0),
        ),
        (
            "last_over_time((m smoothed)[1s:500ms])",
            BETWEEN,
            true,
            &[
                r#"m{__type__="counter",a="x"} 9.5@9.5s"#,
                r#"m{__type__="gauge",a="x"} 19@9.5s"#,
            ],
            Some(4),
        ),
        (
            "sum(last_over_time((m smoothed)[1s:500ms]))",
            BETWEEN,
            true,
            &["{} 28.5@9.5s"],
            Some(4),
        ),
    ]);
}

#[test]
fn a_label_call_reads_what_the_last_cleanup_will_drop() {
    check(&[
        (
            r#"label_join(sort(abs(m)), "__name__", "")"#,
            INSTANT,
            true,
            &[
                r#"{__type__="counter",a="x"} 10@10s"#,
                r#"{__type__="gauge",a="x"} 20@10s"#,
            ],
            Some(2),
        ),
        (
            r#"label_join(sort(abs(m)), "c", "-", "__name__", "__type__")"#,
            INSTANT,
            true,
            &[
                r#"{a="x",c="m-counter"} 10@10s"#,
                r#"{a="x",c="m-gauge"} 20@10s"#,
            ],
            Some(2),
        ),
        (
            r#"label_join(sort(m > bool 1), "__name__", "")"#,
            INSTANT,
            true,
            &[
                r#"{__type__="counter",a="x"} 1@10s"#,
                r#"{__type__="gauge",a="x"} 1@10s"#,
            ],
            Some(2),
        ),
        (
            r#"label_join(sort(abs(m)), "c", "-", "__name__", "__type__")"#,
            RANGE,
            true,
            &[
                r#"{a="x",c="m-counter"} 8@8s 9@9s 10@10s"#,
                r#"{a="x",c="m-gauge"} 16@8s 18@9s 20@10s"#,
                "PromQL warning: sort is ineffective for range queries since results are always ordered by labels (1:12)",
            ],
            Some(6),
        ),
        (
            r#"info(abs(info(-target_info)), {region="us", __name__!="v"})"#,
            INSTANT,
            true,
            &[r#"{instance="i",job="j",region="eu"} 10@10s"#],
            Some(1),
        ),
        (
            r#"label_join(sort(abs(m{__type__="gauge"})), "c", "-", "__type__")"#,
            INSTANT,
            false,
            &[r#"{a="x"} 20@10s"#],
            Some(1),
        ),
    ]);
}

#[test]
fn rows_with_equal_label_sets_stay_apart_until_the_query_ends() {
    // With one step, Go leaves equal label sets to its last cleanup. Several steps make them an error at once.
    check(&[
        (
            "m % on(__type__, a) m",
            INSTANT,
            true,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            "topk(3, m % on(__type__, a) m)",
            INSTANT,
            true,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            "(m % on(__type__, a) m) > -1",
            INSTANT,
            true,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            "sum(m * on(__type__, a) m)",
            INSTANT,
            true,
            &["{} 500@10s"],
            Some(4),
        ),
        (
            "sort_desc(m * on(__type__, a) m)",
            INSTANT,
            true,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            "count(last_over_time((m * on(__type__, a) m)[1s:1s]))",
            INSTANT,
            true,
            &["{} 2@10s"],
            Some(2),
        ),
        (
            "sum(m @ 9 * on(__type__, a) m @ 9)",
            RANGE,
            true,
            &["{} 405@8s 405@9s 405@10s"],
            Some(12),
        ),
        (
            "topk(1, m @ 9 * on(__type__, a) m @ 9)",
            RANGE,
            true,
            &[r#"{a="x"} 324@8s 324@9s 324@10s"#],
            Some(12),
        ),
        (
            "sum(m * on(__type__, a) m)",
            RANGE,
            true,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            "absent(m @ 9 * on(__type__, a) m @ 9)",
            RANGE,
            true,
            &["(empty)"],
            Some(12),
        ),
        (
            "(m @ 9 * on(__type__, a) m @ 9) + time()",
            RANGE,
            true,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            r#"sum(histogram_quantiles(b @ 9, "q", 1, 1))"#,
            RANGE,
            true,
            &[
                "{} 2@8s 2@9s 2@10s",
                r#"PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) for metric name "b", from buckets 1 to 1, with a max diff of 9, over 1 samples from 1970-01-01T00:00:08Z to 1970-01-01T00:00:08Z (1:25)"#,
            ],
            Some(9),
        ),
        (
            r#"last_over_time(histogram_quantiles(b, "q", 1, 1)[1s:1s])"#,
            INSTANT,
            true,
            &[
                "error: vector cannot contain metrics with the same labelset",
                r#"PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) for metric name "b", from buckets 1 to 1, with a max diff of 10, over 1 samples from 1970-01-01T00:00:10Z to 1970-01-01T00:00:10Z (1:36)"#,
            ],
            None,
        ),
        (
            r#"label_replace(m * on(__type__, a) m, "c", "d", "", "")"#,
            INSTANT,
            true,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            r#"topk(5, abs(m{__type__="gauge"}) or n)"#,
            INSTANT,
            true,
            &[r#"n{a="x"} 40@10s"#, r#"{a="x"} 20@10s"#],
            Some(2),
        ),
        (
            r#"(abs(m{__type__="gauge"}) or n) > 0"#,
            INSTANT,
            true,
            &[r#"{a="x"} 20@10s"#, r#"n{a="x"} 40@10s"#],
            Some(2),
        ),
        (
            r#"topk(5, abs(m{__type__="gauge"}) or n)"#,
            INSTANT,
            false,
            &[r#"{a="x"} 20@10s"#],
            Some(2),
        ),
    ]);
}

#[test]
fn a_histogram_call_over_a_fixed_window_runs_once() {
    // The info counts the samples of one step.
    check(&[
        (
            r#"histogram_quantiles(last_over_time(b[1s] @ 9), "q", 1)"#,
            RANGE,
            true,
            &[
                r#"{a="x",q="1.0"} 1@8s 1@9s 1@10s"#,
                r#"PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) for metric name "b", from buckets 1 to 1, with a max diff of 9, over 1 samples from 1970-01-01T00:00:08Z to 1970-01-01T00:00:08Z (1:21)"#,
            ],
            Some(9),
        ),
        (
            r#"histogram_quantiles(last_over_time(b[1s] @ 9), "q", 1)"#,
            RANGE,
            false,
            &[
                r#"{a="x",q="1.0"} 1@8s 1@9s 1@10s"#,
                "PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile), from buckets 1 to 1, with a max diff of 9, over 1 samples from 1970-01-01T00:00:08Z to 1970-01-01T00:00:08Z (1:21)",
            ],
            Some(9),
        ),
        (
            r#"sort(histogram_quantiles(last_over_time(b[1s] @ 9), "q", 1))"#,
            RANGE,
            true,
            &[
                r#"{a="x",q="1.0"} 1@8s 1@9s 1@10s"#,
                r#"PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) for metric name "b", from buckets 1 to 1, with a max diff of 9, over 1 samples from 1970-01-01T00:00:08Z to 1970-01-01T00:00:08Z (1:26)"#,
            ],
            Some(9),
        ),
        (
            r#"histogram_quantiles(last_over_time(b[1s]), "q", 1)"#,
            RANGE,
            true,
            &[
                r#"{a="x",q="1.0"} 1@8s 1@9s 1@10s"#,
                r#"PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) for metric name "b", from buckets 1 to 1, with a max diff of 10, over 10 samples from 1970-01-01T00:00:08Z to 1970-01-01T00:00:10Z (1:21)"#,
            ],
            Some(9),
        ),
        (
            r#"histogram_quantiles(last_over_time(b[1s] @ 9), "q", 1, 1)"#,
            RANGE,
            true,
            &[
                "error: vector cannot contain metrics with the same labelset",
                r#"PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) for metric name "b", from buckets 1 to 1, with a max diff of 9, over 1 samples from 1970-01-01T00:00:08Z to 1970-01-01T00:00:08Z (1:21)"#,
            ],
            None,
        ),
    ]);
}

#[test]
fn a_fixed_label_call_that_joins_a_float_and_a_histogram_fails_without_annotations() {
    let source = r#"label_replace(rate({__name__=~"h|n"}[2s] @ 9), "__name__", "c", "", "")"#;
    let expected = &["error: unexpected number of samples"];
    check(&[
        (source, INSTANT, true, expected, None),
        (source, RANGE, true, expected, None),
    ]);
}

#[test]
fn an_empty_label_name_fails_where_a_row_loses_its_name() {
    // A row that gets no value keeps its labels, except in start_timestamp(). A range function drops the labels
    // before it reads its window.
    check(&[
        (
            r#"histogram_count(histogram_quantiles(b, "", 1))"#,
            INSTANT,
            false,
            &[
                "(empty)",
                "PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile), from buckets 1 to 1, with a max diff of 10, over 1 samples from 1970-01-01T00:00:10Z to 1970-01-01T00:00:10Z (1:37)",
            ],
            Some(3),
        ),
        (
            r#"histogram_count(histogram_quantiles(b, "", 1))"#,
            RANGE,
            false,
            &[
                "(empty)",
                "PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile), from buckets 1 to 1, with a max diff of 10, over 10 samples from 1970-01-01T00:00:08Z to 1970-01-01T00:00:10Z (1:37)",
            ],
            Some(9),
        ),
        (
            r#"abs(histogram_quantiles(b, "", 1))"#,
            INSTANT,
            false,
            &["error: unexpected error: runtime error: index out of range [0] with length 0"],
            None,
        ),
        (
            r#"abs(histogram_quantiles(b, "", 1))"#,
            INSTANT,
            true,
            &[
                "error: unexpected error: runtime error: index out of range [0] with length 0",
                r#"PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) for metric name "b", from buckets 1 to 1, with a max diff of 10, over 1 samples from 1970-01-01T00:00:10Z to 1970-01-01T00:00:10Z (1:25)"#,
            ],
            None,
        ),
        (
            r#"absent(start_timestamp(histogram_quantiles(b, "", 1)))"#,
            INSTANT,
            false,
            &["error: unexpected error: runtime error: index out of range [0] with length 0"],
            None,
        ),
        (
            r#"deriv(histogram_quantiles(b, "", 1)[1s:1s])"#,
            INSTANT,
            false,
            &["error: unexpected error: runtime error: index out of range [0] with length 0"],
            None,
        ),
        (
            r#"last_over_time(histogram_quantiles(b, "", 1)[1s:1s])"#,
            INSTANT,
            false,
            &["error: unexpected error: runtime error: index out of range [0] with length 0"],
            None,
        ),
        (
            r#"deriv(histogram_quantiles(b, "", 1)[1s:1s])"#,
            RANGE,
            false,
            &["error: unexpected error: runtime error: index out of range [0] with length 0"],
            None,
        ),
    ]);
}

#[test]
fn the_error_of_the_operand_that_runs_first_is_the_answer() {
    check(&[
        (
            "topk(scalar(m), m + on(a) m)",
            INSTANT,
            true,
            &[
                r#"error: found duplicate series for the match group {a="x"} on the right hand-side of the operation: [{__name__="m", __type__="counter", a="x"}, {__name__="m", __type__="gauge", a="x"}];many-to-many matching not allowed: matching labels must be unique on one side"#,
            ],
            None,
        ),
        (
            "n + topk(scalar(m), m * on(a) m)",
            INSTANT,
            false,
            &[
                r#"error: found duplicate series for the match group {a="x"} on the right hand-side of the operation: [{__name__="m", __type__="counter", a="x"}, {__name__="m", __type__="gauge", a="x"}];many-to-many matching not allowed: matching labels must be unique on one side"#,
            ],
            None,
        ),
        (
            r#"sum_over_time({__name__=~"m|n"}[1s]) + on(a) last_over_time(m[1s] anchored)"#,
            INSTANT,
            false,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            "(m + on(a) m) + on(a) last_over_time(m[1s] anchored)",
            INSTANT,
            true,
            &[
                r#"error: found duplicate series for the match group {a="x"} on the right hand-side of the operation: [{__name__="m", __type__="counter", a="x"}, {__name__="m", __type__="gauge", a="x"}];many-to-many matching not allowed: matching labels must be unique on one side"#,
            ],
            None,
        ),
        (
            "(m + on(a) m) + on(a) last_over_time(m[1s] anchored)",
            RANGE,
            true,
            &[
                r#"error: found duplicate series for the match group {a="x"} on the right hand-side of the operation: [{__name__="m", __type__="counter", a="x"}, {__name__="m", __type__="gauge", a="x"}];many-to-many matching not allowed: matching labels must be unique on one side"#,
            ],
            None,
        ),
        (
            "last_over_time(m[1s] anchored) + on(a) (m + on(a) m)",
            INSTANT,
            true,
            &[
                "error: anchored modifier can only be used with: changes, delta, increase, rate, resets - not with last_over_time",
            ],
            None,
        ),
        (
            "n + on(a) (last_over_time(m[1s] anchored) + on(a) topk(scalar(m), m))",
            INSTANT,
            true,
            &[
                "error: anchored modifier can only be used with: changes, delta, increase, rate, resets - not with last_over_time",
            ],
            None,
        ),
        (
            r#"sum_over_time(({__name__=~"m|n"} * 1)[1s:1s]) + on(a) topk(scalar(m), m)"#,
            INSTANT,
            false,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            r#"limit_ratio(NaN, sum_over_time({__name__=~"m|n"}[1s]))"#,
            INSTANT,
            false,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            r#"sum_over_time({__name__=~"m|n"}[1s]) + on() topk(scalar(m + on() m), n)"#,
            INSTANT,
            false,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            r#"topk(scalar(sum_over_time({__name__=~"m|n"}[1s])), m + on(a) m)"#,
            INSTANT,
            false,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            "n + max_over_time(topk(scalar(last_over_time(m[1s] anchored)), n)[1s:1s])",
            INSTANT,
            true,
            &[
                "error: anchored modifier can only be used with: changes, delta, increase, rate, resets - not with last_over_time",
            ],
            None,
        ),
        (
            "info(m * on(__type__, a) m) + on() topk(scalar(m), n)",
            ONE_STEP,
            false,
            &["error: vector cannot contain metrics with the same labelset"],
            None,
        ),
        (
            "topk(scalar(n + on() sum by(__type__)(m)), n)",
            INSTANT,
            true,
            &[
                r#"error: found duplicate series for the match group {} on the right hand-side of the operation: [{__type__="counter"}, {__type__="gauge"}];many-to-many matching not allowed: matching labels must be unique on one side"#,
            ],
            None,
        ),
    ]);
}
