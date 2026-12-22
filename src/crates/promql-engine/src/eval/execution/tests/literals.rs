// SPDX-License-Identifier: GPL-3.0-or-later
//! Filters, comparisons and arithmetic with a literal: values, reads and failures.
use super::*;

fn descending_literal_sample(index: usize) -> crate::testing::samples::Sample {
    crate::testing::samples::Sample {
        value: crate::testing::samples::SampleValue::Float(4.0 - index as f64),
        ..crate::testing::test_storage::counter(index)
    }
}

#[test]
fn literal_filters_on_rates_keep_matches_and_read_each_point_once() {
    fn constant(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            value: crate::testing::samples::SampleValue::Float(5.0),
            ..crate::testing::test_storage::counter(index)
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for start_timestamps in [false, true] {
                for (function, value) in [("rate", 1.0_f64), ("increase", 4.0)] {
                    for scalar in [0.0, value / 2.0, value, value + 1.0] {
                        for operator in ["==", "!=", ">", "<", ">=", "<="] {
                            for left in [false, true] {
                                let engine = Engine::default();
                                let control = Control::default();
                                let mut provider = FixtureProvider::new(4, page, 4);
                                for index in [0, 2] {
                                    provider.series[index].source.sample = constant;
                                }
                                let child = format!("{function}(counter_total[4s])");
                                let expression = if left {
                                    format!("{scalar} {operator} {child}")
                                } else {
                                    format!("{child} {operator} {scalar}")
                                };
                                let expected: Vec<_> = (0..4)
                                    .filter_map(|ordinal| {
                                        let value = if ordinal % 2 == 0 { 0.0 } else { value };
                                        let (a, b) = if left {
                                            (scalar, value)
                                        } else {
                                            (value, scalar)
                                        };
                                        let keep = match operator {
                                            "==" => a == b,
                                            "!=" => a != b,
                                            ">" => a > b,
                                            "<" => a < b,
                                            ">=" => a >= b,
                                            "<=" => a <= b,
                                            _ => unreachable!(),
                                        };
                                        keep.then_some((ordinal, value))
                                    })
                                    .collect();
                                let query = engine
                                    .compile(
                                        expression.as_bytes(),
                                        EngineOptions {
                                            start_timestamps,
                                            ..options(delayed)
                                        },
                                        &control,
                                    )
                                    .unwrap();
                                let report = query.collect_reported(
                                    &provider,
                                    QueryRequest::Instant { time_ms: 4000 },
                                    &control,
                                );
                                let result = report.result.as_ref().unwrap();
                                assert!(report.annotations.is_empty(), "{expression}");
                                assert_eq!(result.series.len(), expected.len(), "{expression}");
                                for (row, (ordinal, value)) in result.series.iter().zip(&expected) {
                                    assert_eq!(
                                        row.labels.0[0].value.as_ref(),
                                        ordinal.to_string().as_bytes()
                                    );
                                    assert_eq!(row.points.len(), 1);
                                    assert_eq!(row.points[0].time_ms, 4000);
                                    assert_eq!(
                                        float_bits(&row.points[0]),
                                        value.to_bits(),
                                        "{expression}"
                                    );
                                }
                                assert_eq!(
                                    report
                                        .observations
                                        .statistics
                                        .samples
                                        .total_queryable_samples,
                                    16
                                );
                                // Four members each supply four points in (0s, 4s]. The scalar map needs no further reads.
                                assert_eq!(
                                    report.observations.statistics.samples.samples_read,
                                    4 * 4,
                                    "{expression}"
                                );
                                provider.assert_closed();
                                drop((report, query));
                                engine.accounting.snapshot().assert_memory_released();
                            }
                        }
                    }
                }
            }
        }
    }
}

#[test]
fn literal_filter_checks_labels_and_actual_acquisitions() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for function in ["rate", "increase"] {
                for left in [false, true] {
                    let engine = Engine::default();
                    let child = format!("{function}(counter_total[4s])");
                    let expression = if left {
                        format!("0 < {child}")
                    } else {
                        format!("{child} > 0")
                    };
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &Control::default())
                        .unwrap();
                    let control = Control::default();
                    let provider = FixtureProvider::new(4, page, 1);
                    let (report, labels) =
                        crate::testing::test_storage::observe_label_reads(&control, None, || {
                            query.collect_reported(
                                &provider,
                                QueryRequest::Instant { time_ms: 4000 },
                                &control,
                            )
                        });
                    assert_eq!(report.result.as_ref().unwrap().series.len(), 1);
                    assert!(labels > 0);
                    let acquisitions = provider.series[0]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed);
                    // One matched series supplies the rate and its outer comparison.
                    assert_eq!(acquisitions, 1, "{expression}");
                    provider.assert_closed();
                    drop(report);
                    for failed in 1..=acquisitions {
                        let control = Control::default();
                        let mut provider = FixtureProvider::new(4, page, 1);
                        provider.series[0].source.fail_acquisition = Some(failed);
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Instant { time_ms: 4000 },
                            &control,
                        );
                        assert!(matches!(
                            report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(_)
                            )))
                        ));
                        provider.assert_closed();
                    }
                    // Every observed label access includes the cached preparation and fresh final paths.
                    for at in 1..=labels {
                        let control = Control::default();
                        let provider = FixtureProvider::new(4, page, 1);
                        let (report, observed) = crate::testing::test_storage::observe_label_reads(
                            &control,
                            Some(at),
                            || {
                                query.collect_reported(
                                    &provider,
                                    QueryRequest::Instant { time_ms: 4000 },
                                    &control,
                                )
                            },
                        );
                        assert!(observed >= at);
                        assert!(report.result.is_err(), "{expression}: label {at}");
                        provider.assert_closed();
                    }
                    drop(query);
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn literal_rate_arithmetic_preserves_values_and_read_statistics() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for start_timestamps in [false, true] {
                for function in [
                    "rate",
                    "increase",
                    "sum_over_time",
                    "avg_over_time",
                    "count_over_time",
                    "min_over_time",
                    "max_over_time",
                    "changes",
                    "resets",
                    "deriv",
                ] {
                    let value: f64 = match function {
                        "rate" => 1.0,
                        "increase" => 4.0,
                        "sum_over_time" => 10.0,
                        "avg_over_time" => 2.5,
                        "count_over_time" | "max_over_time" => 4.0,
                        "min_over_time" | "deriv" => 1.0,
                        "changes" | "resets" => 3.0,
                        _ => unreachable!(),
                    };
                    for parenthesized in [false, true] {
                        if parenthesized && !matches!(function, "changes" | "resets" | "deriv") {
                            continue;
                        }
                        for operator in ["+", "-", "*", "/", "^", "%", "atan2"] {
                            for left in [false, true] {
                                let engine = Engine::default();
                                let control = Control::default();
                                let mut provider = FixtureProvider::new(4, page, 4);
                                if function == "resets" {
                                    for series in &mut provider.series {
                                        series.source.sample = descending_literal_sample;
                                    }
                                }
                                let argument = if parenthesized {
                                    "(counter_total[4s])"
                                } else {
                                    "counter_total[4s]"
                                };
                                let child = format!("{function}({argument})");
                                let expression = if left {
                                    format!("2 {operator} {child}")
                                } else {
                                    format!("{child} {operator} 2")
                                };
                                let query = engine
                                    .compile(
                                        expression.as_bytes(),
                                        EngineOptions {
                                            start_timestamps,
                                            ..options(delayed)
                                        },
                                        &control,
                                    )
                                    .unwrap();
                                let report = query.collect_reported(
                                    &provider,
                                    QueryRequest::Instant { time_ms: 4000 },
                                    &control,
                                );
                                let result = report.result.as_ref().unwrap();
                                assert_eq!(result.series.len(), 4, "{expression}");
                                assert!(report.annotations.is_empty());
                                let (a, b): (f64, f64) =
                                    if left { (2.0, value) } else { (value, 2.0) };
                                let expected = match operator {
                                    "+" => a + b,
                                    "-" => a - b,
                                    "*" => a * b,
                                    "/" => a / b,
                                    "^" => crate::testing::helper_api::pow(a, b),
                                    "%" => a % b,
                                    "atan2" => crate::support::numerical::atan2(a, b),
                                    _ => unreachable!(),
                                };
                                for (index, row) in result.series.iter().enumerate() {
                                    assert_eq!(
                                        row.labels
                                            .0
                                            .iter()
                                            .map(|label| (
                                                label.name.to_vec(),
                                                label.value.to_vec()
                                            ))
                                            .collect::<Vec<_>>(),
                                        [
                                            (b"instance".to_vec(), index.to_string().into_bytes()),
                                            (b"job".to_vec(), b"worker".to_vec())
                                        ]
                                    );
                                    assert_eq!(row.points.len(), 1);
                                    assert_eq!(row.points[0].time_ms, 4000);
                                    assert_eq!(
                                        float_bits(&row.points[0]),
                                        expected.to_bits(),
                                        "{expression}"
                                    );
                                }
                                assert_eq!(
                                    report
                                        .observations
                                        .statistics
                                        .samples
                                        .total_queryable_samples,
                                    16
                                );
                                // Four members each supply four points in (0s, 4s]. The scalar map needs no further reads.
                                assert_eq!(
                                    report.observations.statistics.samples.samples_read,
                                    4 * 4,
                                    "{expression}"
                                );
                                provider.assert_closed();
                                drop((report, query));
                                engine.accounting.snapshot().assert_memory_released();
                            }
                        }
                    }
                }
            }
        }
    }
}

#[test]
fn boolean_rate_preparation_preserves_values_and_read_statistics() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for function in [
                "rate",
                "increase",
                "sum_over_time",
                "avg_over_time",
                "count_over_time",
                "min_over_time",
                "max_over_time",
                "changes",
                "resets",
                "deriv",
            ] {
                let value: f64 = match function {
                    "rate" => 1.0,
                    "increase" => 4.0,
                    "sum_over_time" => 10.0,
                    "avg_over_time" => 2.5,
                    "count_over_time" | "max_over_time" => 4.0,
                    "min_over_time" | "deriv" => 1.0,
                    "changes" => 3.0,
                    "resets" => 0.0,
                    _ => unreachable!(),
                };
                for scalar in [0.0, value, value + 1.0] {
                    for operator in ["==", "!=", ">", "<", ">=", "<="] {
                        for left in [false, true] {
                            let engine = Engine::default();
                            let control = Control::default();
                            let provider = FixtureProvider::new(4, page, 4);
                            let child = format!("{function}(counter_total[4s])");
                            let expression = if left {
                                format!("{scalar} {operator} bool {child}")
                            } else {
                                format!("{child} {operator} bool {scalar}")
                            };
                            let query = engine
                                .compile(expression.as_bytes(), options(delayed), &control)
                                .unwrap();
                            let report = query.collect_reported(
                                &provider,
                                QueryRequest::Instant { time_ms: 4000 },
                                &control,
                            );
                            let result = report.result.as_ref().unwrap();
                            assert_eq!(result.series.len(), 4, "{expression}");
                            assert!(report.annotations.is_empty());
                            let (a, b) = if left {
                                (scalar, value)
                            } else {
                                (value, scalar)
                            };
                            let expected = f64::from(match operator {
                                "==" => a == b,
                                "!=" => a != b,
                                ">" => a > b,
                                "<" => a < b,
                                ">=" => a >= b,
                                "<=" => a <= b,
                                _ => unreachable!(),
                            });
                            for (index, row) in result.series.iter().enumerate() {
                                assert_eq!(row.labels.0[0].name.as_ref(), b"instance");
                                assert_eq!(
                                    row.labels.0[0].value.as_ref(),
                                    index.to_string().as_bytes()
                                );
                                assert_eq!(row.points.len(), 1);
                                assert_eq!(row.points[0].time_ms, 4000);
                                assert_eq!(
                                    float_bits(&row.points[0]),
                                    expected.to_bits(),
                                    "{expression}"
                                );
                            }
                            assert_eq!(
                                report
                                    .observations
                                    .statistics
                                    .samples
                                    .total_queryable_samples,
                                16
                            );
                            // Four members each supply four points in (0s, 4s]. The scalar map needs no further reads.
                            assert_eq!(
                                report.observations.statistics.samples.samples_read,
                                4 * 4,
                                "{expression}"
                            );
                            provider.assert_closed();
                            drop((report, query));
                            engine.accounting.snapshot().assert_memory_released();
                        }
                    }
                }
            }
        }
    }
}

#[test]
fn literal_rate_preparation_keeps_sparse_ordinals_and_actual_read_failures() {
    for boolean in [false, true] {
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                for (function, value) in [
                    ("rate", 1.0),
                    ("increase", 4.0),
                    ("sum_over_time", 10.0),
                    ("avg_over_time", 2.5),
                    ("count_over_time", 4.0),
                    ("min_over_time", 1.0),
                    ("max_over_time", 4.0),
                    ("changes", 3.0),
                    ("resets", 0.0),
                    ("deriv", 1.0),
                ] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let suffix = if boolean {
                        "> bool 0".to_owned()
                    } else if function == "resets" {
                        "/ 1".to_owned()
                    } else {
                        format!("/ {value}")
                    };
                    let expression = format!("{function}(counter_total[4s]) {suffix}");
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let mut provider = FixtureProvider::new(4, page, 4);
                    for series in &mut provider.series {
                        series.source.counters = Default::default();
                    }
                    provider.series[0].source.count = 1;
                    provider.series[2].source.count = 0;
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 4000 },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    let ordinals: &[usize] = if !matches!(function, "rate" | "increase" | "deriv") {
                        &[0, 1, 3]
                    } else {
                        &[1, 3]
                    };
                    assert_eq!(result.series.len(), ordinals.len());
                    for (row, ordinal) in result.series.iter().zip(ordinals) {
                        assert_eq!(
                            row.labels.0[0].value.as_ref(),
                            ordinal.to_string().as_bytes()
                        );
                        let expected: f64 =
                            if function == "resets" || function == "changes" && *ordinal == 0 {
                                0.0
                            } else if boolean || *ordinal != 0 {
                                1.0
                            } else {
                                1.0 / value
                            };
                        assert_eq!(float_bits(&row.points[0]), expected.to_bits());
                    }
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        9
                    );
                    let acquisitions = provider.series[3]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed);
                    // Each roster member owns one forward handle for this instant.
                    assert_eq!(acquisitions, 1);
                    provider.assert_closed();
                    drop(report);
                    for position in [Some(0), (page == 1).then_some(2)].into_iter().flatten() {
                        let mut failed = FixtureProvider::new(4, page, 4);
                        for series in &mut failed.series {
                            series.source.counters = Default::default();
                        }
                        failed.series[0].source.count = 1;
                        failed.series[2].source.count = 0;
                        failed.series[3].source.fail_position = Some(position);
                        let report = query.collect_reported(
                            &failed,
                            QueryRequest::Instant { time_ms: 4000 },
                            &control,
                        );
                        assert!(
                            matches!(
                                report.result,
                                Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                    StorageError::Provider(_)
                                )))
                            ),
                            "{expression}: page position {position}"
                        );
                        failed.assert_closed();
                    }
                    drop(query);
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn literal_rate_preparation_keeps_empty_warnings_and_native_fallback() {
    use crate::model::annotations::AnnotationKind;
    for arithmetic in [false, true] {
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                for function in [
                    "rate",
                    "increase",
                    "sum_over_time",
                    "avg_over_time",
                    "count_over_time",
                    "min_over_time",
                    "max_over_time",
                    "changes",
                    "resets",
                    "deriv",
                ] {
                    for (native, count) in [(false, 4), (true, 4), (false, 2)] {
                        if count == 2 && function != "deriv" {
                            continue;
                        }
                        for ordinary in [false, true] {
                            let engine = Engine::default();
                            let control = Control::default();
                            let mut provider =
                                FixtureProvider::new(4, page, 1 + usize::from(ordinary));
                            provider.series[0].source.count = count;
                            provider.series[0].source.sample = if native {
                                native_range_sample
                            } else {
                                mixed_range_sample
                            };
                            let suffix = if arithmetic { "+ 2" } else { "> bool 0" };
                            let expected: f64 = if !arithmetic {
                                if function == "resets" { 0.0 } else { 1.0 }
                            } else {
                                match function {
                                    "rate" => 3.0,
                                    "increase" => 6.0,
                                    "sum_over_time" => 12.0,
                                    "avg_over_time" => 4.5,
                                    "count_over_time" | "max_over_time" => 6.0,
                                    "min_over_time" | "deriv" => 3.0,
                                    "changes" => 5.0,
                                    "resets" => 2.0,
                                    _ => unreachable!(),
                                }
                            };
                            let query = engine
                                .compile(
                                    format!("{function}(counter_total[4s]) {suffix}").as_bytes(),
                                    options(delayed),
                                    &control,
                                )
                                .unwrap();
                            let report = query.collect_reported(
                                &provider,
                                QueryRequest::Instant { time_ms: 4000 },
                                &control,
                            );
                            let result = report.result.as_ref().unwrap();
                            let summary = matches!(
                                function,
                                "count_over_time"
                                    | "min_over_time"
                                    | "max_over_time"
                                    | "changes"
                                    | "resets"
                                    | "deriv"
                            );
                            let survives =
                                matches!(function, "count_over_time" | "changes" | "resets")
                                    || (!native
                                        && matches!(function, "min_over_time" | "max_over_time"))
                                    || (!native && function == "deriv" && count == 4);
                            assert_eq!(
                                result.series.len(),
                                usize::from(ordinary) + usize::from(survives)
                            );
                            if survives {
                                assert_eq!(result.series[0].labels.0[0].value.as_ref(), b"0");
                                let first: f64 = if function == "deriv" {
                                    if arithmetic { 2.0 } else { 0.0 }
                                } else if matches!(function, "changes" | "resets") {
                                    let value = if native && function == "resets" {
                                        0.0
                                    } else {
                                        3.0
                                    };
                                    if arithmetic {
                                        value + 2.0
                                    } else if value > 0.0 {
                                        1.0
                                    } else {
                                        0.0
                                    }
                                } else if !arithmetic {
                                    1.0
                                } else if function == "count_over_time" {
                                    6.0
                                } else {
                                    7.0
                                };
                                assert_eq!(
                                    float_bits(&result.series[0].points[0]),
                                    first.to_bits()
                                );
                            }
                            if ordinary {
                                let row = &result.series[usize::from(survives)];
                                assert_eq!(row.labels.0[0].value.as_ref(), b"1");
                                assert_eq!(float_bits(&row.points[0]), expected.to_bits());
                            }
                            let annotation = if summary {
                                (!native
                                    && matches!(
                                        function,
                                        "min_over_time" | "max_over_time" | "deriv"
                                    ))
                                .then_some(AnnotationKind::HistogramIgnoredInMixedRange)
                            } else if native {
                                Some(AnnotationKind::IncompatibleBinaryTypes {
                                    left_histogram: true,
                                    operator: if arithmetic {
                                        TokenKind::ADD
                                    } else {
                                        TokenKind::GTR
                                    },
                                    right_histogram: false,
                                })
                            } else {
                                Some(AnnotationKind::MixedFloatsHistograms)
                            };
                            assert_eq!(report.annotations.len(), usize::from(annotation.is_some()));
                            if let Some(expected) = annotation {
                                assert_eq!(
                                    report.annotations.iter().next().unwrap().kind,
                                    expected
                                );
                            }
                            if summary {
                                let first_units = if native {
                                    52
                                } else if count == 2 {
                                    12
                                } else {
                                    24
                                };
                                let ordinary_units = if ordinary { 4 } else { 0 };
                                assert_eq!(
                                    report
                                        .observations
                                        .statistics
                                        .samples
                                        .total_queryable_samples,
                                    first_units + ordinary_units,
                                    "{function}"
                                );
                                // All samples of both windows are visited once, regardless of filter survival.
                                assert_eq!(
                                    report.observations.statistics.samples.samples_read,
                                    first_units + ordinary_units,
                                    "{function}"
                                );
                            }
                            provider.assert_closed();
                            drop((report, query));
                            engine.accounting.snapshot().assert_memory_released();
                        }
                    }
                }
            }
        }
    }
}

#[test]
fn literal_rate_preparation_keeps_late_input_errors_before_duplicates() {
    for function in [
        "rate",
        "increase",
        "sum_over_time",
        "avg_over_time",
        "count_over_time",
        "min_over_time",
        "max_over_time",
        "changes",
        "resets",
        "deriv",
    ] {
        for suffix in [
            "> bool 0", "+ 2", "- 2", "* 2", "/ 2", "^ 123", "% 3", "atan2 2", "> 0",
        ] {
            if suffix == "> 0" && !matches!(function, "rate" | "increase") {
                continue;
            }
            for delayed in [false, true] {
                for failed in [false, true] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut provider = FixtureProvider::new(4, 1, 3);
                    for (index, series) in provider.series.iter_mut().enumerate() {
                        series.labels[0].1 = format!("counter{index}_total").into_bytes();
                        if index < 2 {
                            series.labels[1].1 = b"same".to_vec();
                        }
                    }
                    provider.series[2].source.fail_page = failed.then_some(1);
                    let query = engine
                        .compile(
                            format!("{function}({{job=\"worker\"}}[4s]) {suffix}").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 4000 },
                        &control,
                        &mut sink,
                    );
                    let error = report.result.as_ref().unwrap_err();
                    if failed {
                        assert!(matches!(
                            error,
                            ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(_)
                            ))
                        ));
                    } else {
                        assert!(is_duplicate(error));
                    }
                    assert!(sink.aborted && !sink.committed);
                    // Delayed cleanup has published the first equal-key member and the independent third member.
                    assert_eq!(sink.chunks, 2 * usize::from(delayed && !failed));
                    provider.assert_closed();
                    drop((report, query, sink));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }

    fn reset_error_sample(index: usize) -> crate::testing::samples::Sample {
        use crate::histogram::{FloatHistogram, Span};
        let mut sample = crate::testing::test_storage::counter(index);
        if index < 2 {
            sample.value = crate::testing::samples::SampleValue::FloatHistogram(FloatHistogram {
                schema: if index == 0 { 0 } else { i32::MIN },
                count: 1.0,
                sum: 1.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 1,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0].into()),
                ..FloatHistogram::default()
            });
        }
        sample
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for suffix in ["+ 2", "> bool 0"] {
                for failed in [None, Some(1), Some(2)] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut provider = FixtureProvider::new(3, page, 1);
                    provider.series[0].source.sample = reset_error_sample;
                    provider.series[0].source.fail_position = (failed == Some(1)).then_some(0);
                    provider.series[0].source.fail_terminal = failed == Some(2);
                    let query = engine
                        .compile(
                            format!("resets(counter_total[4s]) {suffix}").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 4000 },
                        &control,
                        &mut sink,
                    );
                    let error = report.result.as_ref().unwrap_err();
                    if failed.is_some() {
                        assert!(matches!(
                            error,
                            ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(_)
                            ))
                        ));
                    } else {
                        assert!(
                            matches!(error, ExecutionError::Evaluation(EvaluationError::WrappedRuntime(message))
                                if &**message == b"unexpected error: runtime error: negative shift amount"),
                            "{error:?}"
                        );
                    }
                    assert_eq!(
                        provider.series[0]
                            .source
                            .counters
                            .opened
                            .load(Ordering::Relaxed),
                        // The initial scan and any retained replay share one cursor.
                        1
                    );
                    assert!(sink.aborted && !sink.committed && sink.chunks == 0);
                    provider.assert_closed();
                    drop((report, query, sink));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn derived_float_completion_avoids_nested_restarts_after_complete_results() {
    fn one(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::Float(1.0);
        sample
    }
    let mut measured = Vec::new();
    for delayed in [false, true] {
        for count in [16_usize, 64] {
            for depth in [1, 2] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(count, 17, 1);
                provider.series[0].source.sample = one;
                let source = if depth == 1 {
                    format!("sum_over_time((counter_total or counter_total)[{count}s:1s])")
                } else {
                    format!(
                        "sum_over_time((sum_over_time((counter_total or counter_total)[2s:1s]))[{count}s:1s])"
                    )
                };
                let query = engine
                    .compile(
                        source.as_bytes(),
                        EngineOptions {
                            lookback_ms: 1,
                            ..options(delayed)
                        },
                        &control,
                    )
                    .unwrap();
                let time_ms = count as i64 * 1000;
                let report =
                    query.collect_reported(&provider, QueryRequest::Instant { time_ms }, &control);
                let result = report.result.as_ref().unwrap();
                assert!(result.scalar.is_none() && report.annotations.is_empty());
                assert_eq!(result.series.len(), 1);
                let row = &result.series[0];
                assert_eq!(
                    row.labels
                        .0
                        .iter()
                        .map(|label| (label.name.to_vec(), label.value.to_vec()))
                        .collect::<Vec<_>>(),
                    [
                        (b"instance".to_vec(), b"0".to_vec()),
                        (b"job".to_vec(), b"worker".to_vec())
                    ]
                );
                assert_eq!(row.points.len(), 1);
                assert_eq!(row.points[0].time_ms, time_ms);
                let expected = if depth == 1 { count } else { 2 * count - 1 } as f64;
                assert_eq!(float_bits(&row.points[0]), expected.to_bits());
                assert_eq!(report.observations.output_samples, 1);
                let fetched = report.observations.samples_fetched;
                assert_eq!(
                    fetched,
                    provider.series[0]
                        .source
                        .counters
                        .samples_returned
                        .load(Ordering::Relaxed) as u64
                );
                assert_eq!(
                    report.observations.memory[MemoryKind::ProviderHeld as usize].current,
                    0
                );
                measured.push((delayed, count, depth, fetched));
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
    assert_eq!(measured.len(), 8);
    // A completed first child should replace its redundant occurrence-only restart.
    for row in measured.iter().filter(|row| row.1 == 64 && row.2 == 2) {
        assert!(
            row.3 <= 3_000_000,
            "derived Float occurrences must avoid redundant body restarts: {measured:?}"
        );
    }
}

#[test]
fn plain_selector_later_clocks_keep_results_before_work_growth() {
    let mut measured = Vec::new();
    for delayed in [false, true] {
        for count in [64, 256] {
            let engine = Engine::default();
            let control = Control::default();
            let provider = FixtureProvider::new(count, 17, 1);
            let source = format!("sum_over_time((counter_total or counter_total)[{count}s:1s])");
            let query = engine
                .compile(
                    source.as_bytes(),
                    EngineOptions {
                        lookback_ms: 1,
                        ..options(delayed)
                    },
                    &control,
                )
                .unwrap();
            let time_ms = count as i64 * 1000;
            let report =
                query.collect_reported(&provider, QueryRequest::Instant { time_ms }, &control);
            let output = report.result.as_ref().unwrap();
            assert!(report.annotations.is_empty());
            assert_eq!(output.series.len(), 1);
            let row = &output.series[0];
            assert_eq!(row.labels.0.len(), 2);
            assert_eq!(&*row.labels.0[0].name, b"instance");
            assert_eq!(&*row.labels.0[0].value, b"0");
            assert_eq!(&*row.labels.0[1].name, b"job");
            assert_eq!(&*row.labels.0[1].value, b"worker");
            assert_eq!(row.points.len(), 1);
            assert_eq!(row.points[0].time_ms, time_ms);
            assert_eq!(
                float_bits(&row.points[0]),
                ((count * (count + 1) / 2) as f64).to_bits()
            );
            assert_eq!(report.observations.output_samples, 1);
            measured.push((delayed, count, report.observations.work));
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
    for delayed in [false, true] {
        let work_at = |count| {
            measured
                .iter()
                .find(|row| row.0 == delayed && row.1 == count)
                .unwrap()
                .2
        };
        assert!(
            work_at(256) < 6 * work_at(64),
            "later Plain selector work growth: {measured:?}"
        );
    }
}

#[test]
fn mapped_identity_growth_checks_complete_results_before_work_bound() {
    let mut measured = Vec::new();
    for count in [64, 256, 1024, 4096] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(3, 17, count);
            for (index, series) in provider.series.iter_mut().enumerate() {
                series.labels[1].1 = format!("i{index:05}").into_bytes();
            }
            let query = engine
                .compile(
                    b"abs(sum by(instance,job)(counter_total))",
                    options(delayed),
                    &control,
                )
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 3000,
                    step_ms: 1000,
                },
                &control,
            );
            let result = report.result.as_ref().unwrap();
            assert_eq!(result.series.len(), count);
            assert!(report.annotations.is_empty());
            assert_eq!(report.observations.output_samples, (3 * count) as u64);
            for (index, row) in result.series.iter().enumerate() {
                assert_eq!(row.labels.0.len(), 2);
                assert_eq!(&*row.labels.0[0].name, b"instance");
                assert_eq!(&*row.labels.0[0].value, format!("i{index:05}").as_bytes());
                assert_eq!(&*row.labels.0[1].name, b"job");
                assert_eq!(&*row.labels.0[1].value, b"worker");
                assert_eq!(row.points.len(), 3);
                for (tick, point) in row.points.iter().enumerate() {
                    assert_eq!(point.time_ms, (tick as i64 + 1) * 1000);
                    assert_eq!(float_bits(point), (tick as f64 + 1.0).to_bits());
                }
            }
            assert_eq!(
                report.observations.memory[MemoryKind::Workspace as usize].current,
                0
            );
            measured.push((count, delayed, report.observations.work));
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
    // Delayed cleanup also has a separate hash-to-output-ID merge lookup.
    let work_at = |count| {
        measured
            .iter()
            .find(|row| row.0 == count && !row.1)
            .unwrap()
            .2
    };
    assert!(
        work_at(4096) < 6 * work_at(1024),
        "mapped identity replay: {measured:?}"
    );
}
