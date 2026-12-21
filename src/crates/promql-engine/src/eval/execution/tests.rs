// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;
use crate::{model::result::OwnedValue, testing::test_storage::FixtureProvider};
use std::sync::atomic::Ordering;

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
                println!(
                    "{{\"derived_float_completion\":\"result\",\"count\":{count},\"depth\":{depth},\"delayed\":{delayed},\"value\":{expected},\"fetched\":{fetched},\"work\":{},\"logical\":{},\"read\":{},\"peak_samples\":{}}}",
                    report.observations.work,
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    report.observations.statistics.samples.samples_read,
                    report.observations.statistics.samples.peak_samples
                );
                measured.push((delayed, count, depth, fetched));
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
    assert_eq!(measured.len(), 8);
    println!("derived-float-completion complete-results-and-release=8");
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
    println!("complete later Plain lookup results: {measured:?}");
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
    println!("complete mapped identity outcomes: {measured:?}");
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

#[test]
fn failed_parent_retains_completed_selector_sample_totals() {
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let control = Control::default();
        let mut provider = FixtureProvider::new(3, page, 2);
        provider.series[1].labels[0].1 = b"other_total".to_vec();
        provider.series[1].labels[1].1 = b"0".to_vec();
        let query = engine
            .compile(b"abs({job=\"worker\"})", EngineOptions::default(), &control)
            .unwrap();
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 3000 }, &control);
        assert!(matches!(
            &report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                "vector cannot contain metrics with the same labelset"
            )))
        ));
        assert!(report.observations.statistics.samples.samples_read >= 2);
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            2
        );
        provider.assert_closed();
        drop((report, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn publication_failed_invariant_label_call_has_no_copy_credits() {
    // engine.go:2622-2646 transfers child stats only after the invariant call returns.
    // Each ordinary call reads two rows in the parent before its labels collide.
    let engine = Engine::default();
    let control = Control::default();
    for page in [1, 17, 1024] {
        let provider = FixtureProvider::new(6, page, 2);
        for (modifier, expected) in [("", 2), (" @ 3", 0)] {
            for expression in [
                format!(
                    r#"label_replace(counter_total{modifier}, "instance", "same", "job", ".*")"#
                ),
                format!(r#"label_join(counter_total{modifier}, "instance", "", "job")"#),
            ] {
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 3000 },
                    &control,
                );
                assert!(is_duplicate(report.result.as_ref().unwrap_err()));
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    expected,
                    "{expression}"
                );
                provider.assert_closed();
            }
        }
    }
}

#[test]
fn publication_delayed_window_duplicate_keeps_completed_rate_infos() {
    // engine.go:2512-2515 checks raw matrix duplicates only in immediate mode.
    // Delayed cleanup at 1249-1252 sees the completed body and its two infos.
    let mut provider = FixtureProvider::new(4, 1, 2);
    for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
        series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
    }
    let engine = Engine::default();
    let control = Control::default();
    for function in ["rate", "increase"] {
        for delayed in [false, true] {
            let expression = format!(r#"{function}({{__name__=~"a|b"}}[4s])"#);
            let query = engine
                .compile(expression.as_bytes(), options(delayed), &control)
                .unwrap();
            let request = QueryRequest::Range {
                start_ms: 3000,
                end_ms: 4000,
                step_ms: 1000,
            };
            let report = query.collect_reported(&provider, request, &control);
            assert!(is_duplicate(report.result.as_ref().unwrap_err()));
            assert_eq!(
                report.annotations.len(),
                if delayed { 2 } else { 0 },
                "{expression}, {delayed}"
            );
            for (entry, name) in report.annotations.iter().zip(["a", "b"]) {
                assert_eq!(
                    entry.kind,
                    crate::model::annotations::AnnotationKind::PossibleNonCounter
                );
                assert!(
                    std::str::from_utf8(entry.raw_message)
                        .unwrap()
                        .contains(&format!(r#""{name}""#))
                );
            }
            provider.assert_closed();
        }
    }
}

#[test]
fn failed_statistics_keep_primary_siblings_and_private_scopes_separate() {
    let instant = QueryRequest::Instant { time_ms: 3000 };
    let range = QueryRequest::Range {
        start_ms: 3000,
        end_ms: 5000,
        step_ms: 1000,
    };
    let cases = [
        ("abs({job=\"worker\"})", range, 6),
        ("sqrt(abs({job=\"worker\"}))", instant, 2),
        ("counter_total + abs({job=\"worker\"})", instant, 3),
        ("counter_total + abs({job=\"worker\"})", range, 9),
        ("abs({job=\"worker\"})[3s:1s]", instant, 0),
        ("sum_over_time(abs({job=\"worker\"})[3s:1s])", instant, 0),
        ("sum_over_time(abs({job=\"worker\"})[3s:1s])", range, 0),
        (
            "counter_total + sum_over_time(abs({job=\"worker\"})[3s:1s])",
            instant,
            1,
        ),
        (
            "counter_total + sum_over_time(abs({job=\"worker\"})[3s:1s])",
            range,
            3,
        ),
        ("abs({job=\"worker\"} @ 3)", instant, 0),
        ("abs({job=\"worker\"} @ 3)", range, 0),
    ];
    for page in [1, 17, 1024] {
        for (source, request, expected) in cases {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(6, page, 2);
            provider.series[1].labels[0].1 = b"other_total".to_vec();
            provider.series[1].labels[1].1 = b"0".to_vec();
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let report = query.collect_reported(&provider, request, &control);
            assert!(
                is_duplicate(report.result.as_ref().unwrap_err()),
                "{source}"
            );
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                expected,
                "{source}, {request:?}, page {page}"
            );
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn failed_statistics_preserve_completed_source_windows_and_matrix_series() {
    let instant = QueryRequest::Instant { time_ms: 3000 };
    let cases = [
        ("counter_total", instant, 1),
        (
            "counter_total",
            QueryRequest::Range {
                start_ms: 3000,
                end_ms: 5000,
                step_ms: 1000,
            },
            3,
        ),
        ("sum_over_time(counter_total[3s])", instant, 3),
        ("counter_total[3s]", instant, 3),
    ];
    for page in [1, 17, 1024] {
        for (source, request, expected) in cases {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(6, page, 2);
            provider.series[1].source.fail_page = Some(0);
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let report = query.collect_reported(&provider, request, &control);
            assert!(matches!(
                &report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Provider(_)
                )))
            ));
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                expected,
                "{source}, {request:?}, page {page}"
            );
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn earlier_projected_member_terminal_error_precedes_later_open_or_read() {
    for page in [1, 17, 1024] {
        for fail_open in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(6, page, 2);
            // A satisfies the exact 3s lookup; its required 4s EOF fails.
            provider.series[0].source.count = 3;
            provider.series[0].source.fail_terminal = true;
            provider.series[0].source.failure_message = Some(b"A terminal");
            provider.series[1].source.fail_open = fail_open;
            provider.series[1].source.fail_position = Some(0);
            provider.series[1].source.failure_message = Some(b"B first");
            let query = engine
                .compile(b"counter_total", EngineOptions::default(), &control)
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 3000,
                    end_ms: 5000,
                    step_ms: 1000,
                },
                &control,
            );
            assert!(matches!(&report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                if &**bytes == b"A terminal"));
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                1
            );
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn failed_statistics_preserve_info_float_admission_before_histogram_error() {
    fn histogram(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::FloatHistogram(Default::default());
        sample
    }
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let control = Control::default();
        let mut provider = FixtureProvider::new(6, page, 3);
        for (index, series) in provider.series.iter_mut().enumerate().skip(1) {
            series.labels[0].1 = b"target_info".to_vec();
            series.labels[1].1 = b"0".to_vec();
            series
                .labels
                .push((b"revision".to_vec(), index.to_string().into_bytes()));
        }
        provider.series[2].source.sample = histogram;
        let mut settings = EngineOptions::default();
        settings.parser.experimental_functions = true;
        let query = engine
            .compile(b"info(counter_total)", settings, &control)
            .unwrap();
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 3000 }, &control);
        assert!(matches!(
            &report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
                if message.starts_with(b"this should be an info metric, with float samples:")
        ));
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            2
        );
        provider.assert_closed();
        drop((report, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn cancelled_statistics_preserve_completed_source_contributions() {
    let instant = QueryRequest::Instant { time_ms: 3000 };
    let cases = [
        ("counter_total", instant, 1),
        (
            "counter_total",
            QueryRequest::Range {
                start_ms: 3000,
                end_ms: 5000,
                step_ms: 1000,
            },
            // Member A has contributed at 3s when B cancels. The 4s and 5s
            // ticks have not run, and cancellation must not read them.
            1,
        ),
        ("sum_over_time(counter_total[3s])", instant, 3),
        ("counter_total[3s]", instant, 3),
    ];
    for page in [1, 17, 1024] {
        for (source, request, expected) in cases {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(6, page, 2);
            for member in &mut provider.series {
                member.source.counters = Default::default();
            }
            provider.series[1].source.cancel_position = Some(0);
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let report = query.collect_reported(&provider, request, &control);
            assert!(matches!(
                &report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                    Interrupted::Cancelled
                ))) | Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Interrupted(Interrupted::Cancelled)
                )))
            ));
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                expected,
                "{source}, {request:?}, page {page}"
            );
            // B's first page stopped before delivering any point.
            assert_eq!(
                provider.series[1]
                    .source
                    .counters
                    .samples_returned
                    .load(Ordering::Relaxed),
                0
            );
            if page == 1 && matches!(request, QueryRequest::Range { .. }) {
                // Single-point pages expose exactly A's 1s, 2s and 3s predecessors.
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .samples_returned
                        .load(Ordering::Relaxed),
                    3
                );
            }
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn cancelled_statistics_preserve_reached_invariant_copies() {
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let control = Control::default();
        let provider = FixtureProvider::new(6, page, 2);
        let query = engine
            .compile(b"counter_total @ 3", EngineOptions::default(), &control)
            .unwrap();
        let account = engine.accounting.query();
        let mut sink = RecordingSink::default();
        let report = crate::testing::test_storage::interrupt_during(&account, &control, || {
            query.execute_reported_in(
                &provider,
                QueryRequest::Range {
                    start_ms: 0,
                    end_ms: 100_000_000,
                    step_ms: 1000,
                },
                &control,
                &mut sink,
                &account,
            )
        });
        assert!(matches!(
            &report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                Interrupted::Cancelled
            )))
        ));
        let samples = report.observations.statistics.samples;
        // Each of the two lookups reads the 1s, 2s and 3s points once.
        // Each completed request tick then credits the two selected floats.
        assert_eq!(samples.samples_read, 6);
        assert!(samples.total_queryable_samples > 0 && samples.total_queryable_samples < 200002);
        assert_eq!(samples.total_queryable_samples % 2, 0);
        assert!(sink.aborted && !sink.committed);
        provider.assert_closed();
        drop((report, query, sink, account));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn raw_matrix_output_statistics_charge_only_the_current_owned_point() {
    for page in [1, 17, 1024] {
        for count in [8, 8192] {
            for failure in 0..3 {
                let engine = Engine::default();
                let control = Control::default();
                let provider = FixtureProvider::new(count, page, 1);
                let query = engine
                    .compile(
                        b"counter_total[100000s]",
                        EngineOptions::default(),
                        &control,
                    )
                    .unwrap();
                let mut sink = RecordingSink {
                    fail_after: (failure == 1).then_some(1),
                    panic_after: (failure == 2).then_some(1),
                    ..RecordingSink::default()
                };
                let report = query.execute_reported(
                    &provider,
                    QueryRequest::Instant {
                        time_ms: count as i64 * 1000,
                    },
                    &control,
                    &mut sink,
                );
                match failure {
                    0 => assert!(report.result.is_ok()),
                    1 => assert!(matches!(report.result, Err(ExecutionError::Sink(_)))),
                    2 => assert!(matches!(report.result, Err(ExecutionError::Internal))),
                    _ => unreachable!(),
                }
                assert_eq!(report.observations.statistics.samples.peak_samples, 1);
                if failure == 0 {
                    assert_eq!(report.observations.output_samples, count as u64);
                }
                provider.assert_closed();
                drop((report, query, sink));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn matrix_copy_phase_keeps_exact_native_irate_operands_and_overlap() {
    fn exact(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: [500, 2000][index],
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::FloatHistogram(
                crate::histogram::FloatHistogram {
                    schema: crate::histogram::CUSTOM_BUCKETS_SCHEMA,
                    count: 1.0,
                    sum: 1.0,
                    zero_count: 7.0 + index as f64,
                    zero_threshold: [0.001, 0.002][index],
                    custom_values: Some(vec![1.0].into()),
                    positive_spans: Some(
                        vec![crate::histogram::Span {
                            offset: 0,
                            length: 1,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![1.0].into()),
                    negative_spans: Some(
                        vec![crate::histogram::Span {
                            offset: 1,
                            length: 1,
                        }]
                        .into(),
                    ),
                    negative_buckets: Some(vec![2.0].into()),
                    ..crate::histogram::FloatHistogram::default()
                },
            ),
        }
    }
    fn buffered(index: usize) -> crate::testing::samples::Sample {
        let mut sample = exact(index);
        sample.time_ms = [500, 1500][index];
        sample
    }
    for page in [1, 17, 1024] {
        for (sample, expected) in [
            (
                exact as fn(usize) -> crate::testing::samples::Sample,
                0x3fe5_5555_5555_5555,
            ),
            (buffered, 0),
        ] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(2, page, 1);
            provider.series[0].labels = vec![(b"__name__".to_vec(), b"h".to_vec())];
            provider.series[0].source.sample = sample;
            let query = engine.compile(b"h[2s]", options(true), &control).unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Instant { time_ms: 2000 },
                &control,
            );
            let result = report.result.as_ref().unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(result.series[0].points.len(), 2);
            for (index, point) in result.series[0].points.iter().enumerate() {
                let OwnedValue::Histogram(histogram) = &point.value else {
                    panic!("native matrix point")
                };
                let direct = index == 1 && expected != 0;
                assert_eq!(
                    histogram.as_ref().zero_threshold,
                    if direct { 0.002 } else { 0.0 }
                );
                assert_eq!(
                    histogram.as_ref().zero_count,
                    if direct { 8.0 } else { 0.0 }
                );
                assert_eq!(histogram.as_ref().negative_buckets.is_some(), direct);
            }
            provider.assert_closed();
            drop((report, query));
            let query = engine
                .compile(b"irate(h[2s])", options(true), &control)
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Instant { time_ms: 2000 },
                &control,
            );
            let result = report.result.as_ref().unwrap();
            assert_eq!(result.series.len(), 1);
            let OwnedValue::Histogram(histogram) = &result.series[0].points[0].value else {
                panic!("native rate")
            };
            let histogram = histogram.as_ref();
            assert_eq!(histogram.count.to_bits(), expected);
            assert_eq!(histogram.sum.to_bits(), expected);
            assert_eq!(histogram.zero_threshold, 0.0);
            provider.assert_closed();
            drop((report, query));
            let query = engine
                .compile(b"changes(h[3s])", options(true), &control)
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 2000,
                    end_ms: 3000,
                    step_ms: 1000,
                },
                &control,
            );
            let result = report.result.as_ref().unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(result.series[0].points.len(), 2);
            for point in &result.series[0].points {
                assert_eq!(
                    float_bits(point),
                    if expected == 0 { 0 } else { 1.0f64.to_bits() }
                );
            }
            provider.assert_closed();
            drop((report, query, provider));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn unvisited_native_statistics_preserve_reached_bounds_errors_and_query_reuse() {
    fn malformed(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000 + index as i64 * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::FloatHistogram(
                crate::histogram::FloatHistogram {
                    schema: crate::histogram::CUSTOM_BUCKETS_SCHEMA,
                    count: 3.0 + index as f64,
                    sum: 3.0 + index as f64,
                    zero_count: 1.0,
                    zero_threshold: 0.001 + index as f64 * 0.001,
                    custom_values: Some(vec![1.0].into()),
                    positive_spans: Some(
                        vec![crate::histogram::Span {
                            offset: 2,
                            length: 1,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![2.0 + index as f64].into()),
                    ..crate::histogram::FloatHistogram::default()
                },
            ),
        }
    }
    fn body(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(11.0 + index as f64),
        }
    }
    for page in [1, 17, 1024] {
        for child in [
            "histogram_count(rate((h[2s])))",
            "histogram_count(sum_over_time((h[2s])))",
            "histogram_sum(sum_over_time((h[2s])))",
        ] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(2, page, 2);
            provider.series[0].labels = vec![(b"__name__".to_vec(), b"h".to_vec())];
            provider.series[0].source.sample = malformed;
            provider.series[1].labels = vec![(b"__name__".to_vec(), b"n".to_vec())];
            provider.series[1].source.count = 3;
            provider.series[1].source.sample = body;
            let expression = format!("quantile(scalar({child}),n @ 2)");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Instant { time_ms: 2000 },
                &control,
            );
            assert!(
                matches!(&report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
                if &**message == b"index 2 out of bounds for custom bounds of length 1"),
                "{expression}: {:?}",
                report.result
            );
            assert!(report.annotations.is_empty());
            provider.assert_closed();
            drop(report);
            provider.series[0].source.count = 0;
            let report = query.collect_reported(
                &provider,
                QueryRequest::Instant { time_ms: 2000 },
                &control,
            );
            if child.contains("rate(") {
                assert!(
                    matches!(&report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(message)))
                    if &**message == b"unexpected error: interface conversion: parser.Expr is *parser.ParenExpr, not *parser.MatrixSelector"),
                    "{expression}: {:?}",
                    report.result
                );
            } else {
                let result = report.result.as_ref().unwrap();
                assert_eq!(result.series.len(), 1);
                assert!(f64::from_bits(float_bits(&result.series[0].points[0])).is_nan());
            }
            provider.assert_closed();
            drop((report, query, provider));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn unvisited_parenthesized_matrix_calls_preserve_generic_function_outcomes() {
    // Pinned engine.go evaluates these arguments before calling the function with a nil matrix.
    let cases = [
        ("sum_over_time", false, 0),
        ("quantile_over_time", true, 0),
        ("rate", false, 1),
        ("irate", false, 2),
        ("absent_over_time", false, 3),
    ];
    for page in [1, 17, 1024] {
        for series in [0, 1] {
            for subquery in [false, true] {
                for (function, parameter, outcome) in cases {
                    let matrix = if subquery {
                        "(counter_total[2s:1s])"
                    } else {
                        "(counter_total[2s])"
                    };
                    let call = if parameter {
                        format!("{function}(.5,{matrix})")
                    } else {
                        format!("{function}({matrix})")
                    };
                    let expression = format!("topk(scalar({call}),counter_total)");
                    for request in [
                        QueryRequest::Instant { time_ms: 3000 },
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                    ] {
                        let engine = Engine::default();
                        let control = Control::default();
                        let provider = FixtureProvider::new(3, page, series);
                        let query = engine
                            .compile(expression.as_bytes(), EngineOptions::default(), &control)
                            .unwrap();
                        let result = query.collect(&provider, request, &control);
                        let raw_range = !subquery && matches!(request, QueryRequest::Range { .. });
                        if raw_range {
                            assert!(
                                matches!(&result,
                                Err(ExecutionError::Evaluation(EvaluationError::Runtime(bytes)))
                                if &**bytes == b"cannot do range evaluation of matrix selector"),
                                "{expression}: {result:?}"
                            );
                            assert_eq!(provider.counts.series_opened.load(Ordering::Relaxed), 0);
                        } else if outcome == 3 {
                            let (result, observations) = result.as_ref().unwrap();
                            assert_eq!(result.series.len(), series);
                            assert_eq!(
                                observations.output_samples,
                                if series == 0 {
                                    0
                                } else {
                                    if matches!(request, QueryRequest::Range { .. }) {
                                        3
                                    } else {
                                        1
                                    }
                                }
                            );
                        } else {
                            let expected: &[u8] = match outcome {
                                1 => b"unexpected error: interface conversion: parser.Expr is *parser.ParenExpr, not *parser.MatrixSelector",
                                2 => b"unexpected error: runtime error: index out of range [0] with length 0",
                                _ => b"Parameter value is NaN",
                            };
                            let matches = match &result {
                                Err(ExecutionError::Evaluation(EvaluationError::Runtime(
                                    bytes,
                                ))) => outcome == 0 && &**bytes == expected,
                                Err(ExecutionError::Evaluation(
                                    EvaluationError::WrappedRuntime(bytes),
                                )) => outcome != 0 && &**bytes == expected,
                                _ => false,
                            };
                            assert!(matches, "{expression}: {result:?}");
                        }
                        provider.assert_closed();
                        drop((result, query, provider));
                        engine.accounting.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
}

#[test]
fn generic_matrix_argument_discards_long_history_and_preserves_late_errors() {
    let expression = b"quantile(scalar(absent_over_time((counter_total[1000000s]))),vector(2))";
    let mut peaks = Vec::new();
    for count in [1024, 100_000] {
        let engine = Engine::default();
        let control = Control::default();
        let provider = FixtureProvider::new(count, 1024, 1);
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let (result, observations) = query
            .collect(
                &provider,
                QueryRequest::Instant {
                    time_ms: 1_000_000_000,
                },
                &control,
            )
            .unwrap();
        assert_eq!(result.series.len(), 1);
        assert_eq!(float_bits(&result.series[0].points[0]), 2.0_f64.to_bits());
        assert_eq!(observations.output_samples, 1);
        let fetched = provider.series[0]
            .source
            .counters
            .samples_returned
            .load(Ordering::Relaxed);
        assert!(fetched >= count, "the complete argument must be acquired");
        assert_eq!(observations.samples_fetched, fetched as u64);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .peak
                .load(Ordering::Relaxed),
            1
        );
        peaks.push(observations.memory[MemoryKind::Workspace as usize].peak);
        provider.assert_closed();
        drop((result, observations, query, provider));
        engine.accounting.snapshot().assert_memory_released();
    }
    assert_eq!(
        peaks[0], peaks[1],
        "discarded raw history must not enlarge workspace"
    );
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let control = Control::default();
        let mut provider = FixtureProvider::new(page * 3, page, 1);
        provider.series[0].source.fail_page = Some(1);
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let failure = query
            .collect(
                &provider,
                QueryRequest::Instant {
                    time_ms: 1_000_000_000,
                },
                &control,
            )
            .unwrap_err();
        assert!(
            matches!(&failure,
            ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))
            if &**bytes == b"injected page failure"),
            "{failure:?}"
        );
        provider.assert_closed();
        drop(failure);
        provider.series[0].source.fail_page = None;
        let (result, observations) = query
            .collect(
                &provider,
                QueryRequest::Instant {
                    time_ms: 1_000_000_000,
                },
                &control,
            )
            .unwrap();
        assert_eq!(observations.output_samples, 1);
        provider.assert_closed();
        drop((result, observations, query, provider));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn averaged_nan_payload_preserves_composed_histogram_comparison() {
    use crate::histogram::FloatHistogram;
    use crate::testing::samples::{Sample, SampleValue};
    fn nan<const BITS: u64>(_: usize) -> Sample {
        Sample {
            time_ms: 900,
            start_time_ms: 0,
            value: SampleValue::Float(f64::from_bits(BITS)),
        }
    }
    fn histogram(_: usize) -> Sample {
        Sample {
            time_ms: 900,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint: 3,
                zero_threshold: 1.0,
                zero_count: 1.0,
                count: 1.0,
                sum: 1.0,
                ..FloatHistogram::default()
            }),
        }
    }
    // Pinned Go's complete responses: NaN storage bits affect histogram equality.
    let cases = [
        (b"avg(m)".as_slice(), 0x7ff8_0000_0000_0001),
        (
            b"(h * scalar(avg(m))) == bool (h * scalar(m{id=\"0\"}))",
            1.0f64.to_bits(),
        ),
        (
            b"(h * scalar(avg(m))) != bool (h * scalar(m{id=\"0\"}))",
            0.0f64.to_bits(),
        ),
    ];
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(1, page, 3);
            for (index, series) in provider.series[..2].iter_mut().enumerate() {
                series.labels = vec![
                    (b"__name__".to_vec(), b"m".to_vec()),
                    (b"id".to_vec(), index.to_string().into_bytes()),
                ];
            }
            provider.series[0].source.sample = nan::<0x7ff8_0000_0000_0001>;
            provider.series[1].source.sample = nan::<0x7ff8_0000_0000_0002>;
            provider.series[2].labels = vec![(b"__name__".to_vec(), b"h".to_vec())];
            provider.series[2].source.sample = histogram;
            for request in [
                QueryRequest::Instant { time_ms: 2000 },
                QueryRequest::Range {
                    start_ms: 2000,
                    end_ms: 2000,
                    step_ms: 1000,
                },
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 2000,
                    step_ms: 1000,
                },
            ] {
                for (source, expected) in cases {
                    let query = engine.compile(source, options(delayed), &control).unwrap();
                    let (result, observations) =
                        query.collect(&provider, request, &control).unwrap();
                    assert_eq!(result.series.len(), 1, "{source:?}");
                    let series = &result.series[0];
                    assert!(series.labels.0.is_empty());
                    assert_eq!(
                        series.points.len(),
                        if matches!(request, QueryRequest::Range { start_ms: 1000, .. }) {
                            2
                        } else {
                            1
                        }
                    );
                    for point in &*series.points {
                        assert_eq!(float_bits(point), expected, "{source:?}");
                    }
                    assert!(result.annotations.is_empty());
                    assert_eq!(
                        observations.memory[MemoryKind::Workspace as usize].current,
                        0
                    );
                    provider.assert_closed();
                    drop((result, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn accounted_compilation_retains_the_supplied_owner_on_success_and_parse_failure() {
    for source in [b"sum(counter_total)".as_slice(), b"m{bad=~\"(\"}"] {
        let engine = Engine::default();
        let account = engine.accounting.query();
        let outcome = engine.compile_accounted(
            source,
            EngineOptions::default(),
            &Control::default(),
            &account,
        );
        match &outcome {
            Ok(query) => assert_eq!(query.accounting.test_identity(), account.test_identity()),
            Err(CompileError::Parse(errors)) => {
                assert_eq!(
                    errors.context().unwrap().accounting().test_identity(),
                    account.test_identity()
                );
                for error in errors {
                    assert_eq!(
                        error
                            .message
                            .context()
                            .unwrap()
                            .accounting()
                            .test_identity(),
                        account.test_identity()
                    );
                }
            }
            _ => panic!("expected a plan or an ordered parse error"),
        }
        let query_bytes = account.snapshot().memory[MemoryKind::Compiled as usize].current;
        assert!(query_bytes > 0);
        let observed = engine.accounting.snapshot();
        assert_eq!(
            observed.memory[MemoryKind::Compiled as usize].current,
            query_bytes
        );
        assert_eq!(
            observed.memory[MemoryKind::Accounting as usize].current,
            EngineAccounting::allocation_bytes() + QueryAccounting::allocation_bytes()
        );
        drop(outcome);
        account.snapshot().assert_memory_released();
        drop(account);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn provider_failure_retains_capacity_and_original_owner_despite_concurrent_cancellation() {
    use std::cell::RefCell;
    struct FailingOpen {
        error: RefCell<Option<AccountedVec<u8>>>,
    }
    impl Provider for FailingOpen {
        type Query<'a> = <FixtureProvider as Provider>::Query<'a>;
        fn open(&self, _: TimeBounds, control: &Control) -> Result<Self::Query<'_>, StorageError> {
            control.cancellation.cancel();
            Err(StorageError::Provider(
                self.error.borrow_mut().take().unwrap(),
            ))
        }
    }
    for already_owned in [false, true] {
        let creator = EngineAccounting::default();
        let original = creator.query();
        let context = AllocationContext::new(&original, MemoryKind::Result);
        let mut bytes = AccountedVec::with_capacity_in(8192, already_owned.then_some(&context));
        bytes.extend_from_slice(b"provider\0\xfffailure");
        let pointer = bytes.as_ptr();
        let capacity = bytes.capacity() as u64;
        let provider = FailingOpen {
            error: RefCell::new(Some(bytes)),
        };
        let engine = Engine::default();
        let query = engine
            .compile(b"1", EngineOptions::default(), &Control::default())
            .unwrap();
        let account = query.execution_accounting();
        let control = Control::default();
        let report = query.collect_reported_in(
            &provider,
            QueryRequest::Instant { time_ms: 0 },
            &control,
            &account,
        );
        assert!(control.cancellation.cancelled());
        let Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(
            error,
        )))) = report.result
        else {
            panic!("the returned provider error must precede post-call cancellation")
        };
        assert_eq!(&*error, b"provider\0\xfffailure");
        assert_eq!(error.as_ptr(), pointer);
        assert_eq!(error.capacity() as u64, capacity);
        assert_eq!(
            error.context().unwrap().accounting().test_identity(),
            if already_owned {
                original.test_identity()
            } else {
                account.test_identity()
            }
        );
        assert_eq!(
            report.observations.memory[MemoryKind::Workspace as usize].current,
            if already_owned { 0 } else { capacity }
        );
        assert_eq!(
            original.snapshot().memory[MemoryKind::Result as usize].current,
            if already_owned { capacity } else { 0 }
        );
        assert_eq!(engine.accounting.snapshot().completed_executions, 1);
        assert_eq!(engine.accounting.snapshot().active_executions, 0);
        drop((report.annotations, query, provider, control, context));
        assert_eq!(&*error, b"provider\0\xfffailure");
        drop(error);
        account.snapshot().assert_memory_released();
        original.snapshot().assert_memory_released();
        drop((account, original));
        engine.accounting.snapshot().assert_memory_released();
        creator.snapshot().assert_memory_released();
    }
}

#[test]
fn every_sink_failure_phase_retains_error_bytes_on_the_actual_execution_owner() {
    for phase in 0..3 {
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(b"1", EngineOptions::default(), &control)
            .unwrap();
        let account = query.execution_accounting();
        let provider = FixtureProvider::new(1, 1, 1);
        let mut sink = RecordingSink {
            fail_begin: phase == 0,
            fail_after: (phase == 1).then_some(1),
            fail_commit: phase == 2,
            ..RecordingSink::default()
        };
        let report = query.execute_reported_in(
            &provider,
            QueryRequest::Instant { time_ms: 0 },
            &control,
            &mut sink,
            &account,
        );
        let Err(ExecutionError::Sink(error)) = report.result else {
            panic!("expected the selected sink failure")
        };
        assert_eq!(
            &*error,
            [
                b"sink begin failure".as_slice(),
                b"sink failure",
                b"sink commit failure"
            ][phase]
        );
        assert_eq!(
            error.context().unwrap().accounting().test_identity(),
            account.test_identity()
        );
        assert_eq!(
            report.observations.memory[MemoryKind::Workspace as usize].current,
            error.capacity() as u64
        );
        assert!(sink.aborted);
        assert!(!sink.committed);
        provider.assert_closed();
        drop((report.annotations, query, provider, sink));
        drop(error);
        account.snapshot().assert_memory_released();
        drop(account);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn checked_output_preserves_returned_error_and_successful_commit_precedence() {
    struct Sink<'a> {
        control: &'a Control,
        phase: usize,
        fail: bool,
        calls: [usize; 4],
    }
    impl Sink<'_> {
        fn callback(&mut self, phase: usize) -> Result<(), AccountedVec<u8>> {
            self.calls[phase] += 1;
            if phase == self.phase {
                self.control.cancellation.cancel();
                if self.fail {
                    return Err(b"output\0\xfffailure".to_vec().into());
                }
            }
            Ok(())
        }
    }
    impl OutputSink for Sink<'_> {
        fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
            self.callback(0)
        }
        fn chunk(&mut self, _: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
            self.callback(1)
        }
        fn commit(&mut self, _: &QueryObservations) -> Result<(), AccountedVec<u8>> {
            self.callback(2)
        }
        fn abort(&mut self) {
            self.calls[3] += 1;
        }
    }
    for (phase, fail) in [(0, true), (1, true), (2, true), (2, false)] {
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(b"1", EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(1, 1, 1);
        let mut sink = Sink {
            control: &control,
            phase,
            fail,
            calls: [0; 4],
        };
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 0 },
            &control,
            &mut sink,
        );
        assert!(control.cancellation.cancelled());
        if fail {
            let Err(ExecutionError::Sink(bytes)) = &report.result else {
                panic!("callback error precedes cancellation");
            };
            assert_eq!(&**bytes, b"output\0\xfffailure");
        } else {
            assert!(report.result.is_ok(), "successful commit is final");
        }
        assert_eq!(
            sink.calls,
            [
                1,
                usize::from(phase >= 1),
                usize::from(phase >= 2),
                usize::from(fail)
            ]
        );
        report.assert_retained_callback_error_memory();
        provider.assert_closed();
        assert_eq!(engine.accounting.snapshot().active_executions, 0);
        assert_eq!(engine.accounting.snapshot().completed_executions, 1);
        drop((report, query, sink));
        engine.accounting.snapshot().assert_memory_released();
    }
}

fn start_options(delayed: bool, enabled: bool) -> EngineOptions {
    let mut settings = options(delayed);
    settings.parser.experimental_functions = true;
    settings.start_timestamps = enabled;
    settings
}

#[test]
fn start_timestamp_preserves_raw_start_time_and_independent_flags() {
    // Pinned functions.go:1920-1946 casts the start timestamp before division, including zero.
    use crate::testing::samples::{IntegerHistogram, Sample, SampleValue};
    use crate::{histogram::FloatHistogram, model::value::STALE_NAN_BITS};
    fn float<const START: i64>(_: usize) -> Sample {
        Sample {
            time_ms: 1000,
            start_time_ms: START,
            value: SampleValue::Float(1.0),
        }
    }
    fn nan(_: usize) -> Sample {
        Sample {
            value: SampleValue::Float(f64::from_bits(0x7ff8_0000_0000_0042)),
            ..float::<777>(0)
        }
    }
    fn integer(_: usize) -> Sample {
        Sample {
            value: SampleValue::IntegerHistogram(IntegerHistogram::default()),
            ..float::<333>(0)
        }
    }
    fn native(_: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(FloatHistogram::default()),
            ..float::<201>(0)
        }
    }
    fn stale(_: usize) -> Sample {
        Sample {
            value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            ..float::<100>(0)
        }
    }
    fn stale_integer(_: usize) -> Sample {
        Sample {
            value: SampleValue::IntegerHistogram(IntegerHistogram {
                sum: f64::from_bits(STALE_NAN_BITS),
                ..IntegerHistogram::default()
            }),
            ..float::<100>(0)
        }
    }
    fn stale_native(_: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(FloatHistogram {
                sum: f64::from_bits(STALE_NAN_BITS),
                ..FloatHistogram::default()
            }),
            ..float::<100>(0)
        }
    }
    type Generator = fn(usize) -> Sample;
    let cases: [(Generator, Option<i64>); 10] = [
        (float::<0>, Some(0)),
        (float::<{ -2501 }>, Some(-2501)),
        (float::<{ i64::MAX }>, Some(i64::MAX)),
        (float::<{ i64::MIN }>, Some(i64::MIN)),
        (nan, Some(777)),
        (integer, Some(333)),
        (native, Some(201)),
        (stale, None),
        (stale_integer, None),
        (stale_native, None),
    ];
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for enabled in [false, true] {
                for (sample, expected) in cases {
                    let engine = Engine::default();
                    let mut provider = FixtureProvider::new(1, page, 1);
                    provider.series[0].source.sample = sample;
                    let control = Control::default();
                    let query = engine
                        .compile(
                            b"start_timestamp((((counter_total))))",
                            start_options(delayed, enabled),
                            &control,
                        )
                        .unwrap();
                    let (result, observed) = query
                        .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                        .unwrap();
                    assert_eq!(
                        result.series.len(),
                        usize::from(enabled && expected.is_some())
                    );
                    if let Some(series) = result.series.first() {
                        assert_eq!(series.points.len(), 1);
                        assert_eq!(series.points[0].time_ms, 1000);
                        assert_eq!(
                            float_bits(&series.points[0]),
                            (expected.unwrap() as f64 / 1000.0).to_bits()
                        );
                        assert!(series.labels.0.iter().all(|label| !metadata(&label.name)));
                    }
                    assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
                    provider.assert_closed();
                }
            }
        }
    }
}

#[test]
fn start_timestamp_distinguishes_raw_fixed_and_derived_clocks() {
    fn sample(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: [1000, 3000][index],
            start_time_ms: [100, 2500][index],
            value: crate::testing::samples::SampleValue::Float(2.0),
        }
    }
    type Times = &'static [(i64, f64)];
    let cases: &[(&[u8], Times)] = &[
        (
            b"start_timestamp(counter_total)",
            &[(1000, 0.1), (2000, 0.1), (3000, 2.5), (4000, 2.5)],
        ),
        (
            b"start_timestamp(counter_total offset 500ms)",
            &[(2000, 0.1), (4000, 2.5)],
        ),
        (
            b"start_timestamp((counter_total @ 1))",
            &[(1000, 0.1), (2000, 0.1), (3000, 0.1), (4000, 0.1)],
        ),
        (
            b"timestamp(start_timestamp(counter_total @ 1))",
            &[(1000, 1.0), (2000, 2.0), (3000, 3.0), (4000, 4.0)],
        ),
        (b"start_timestamp(abs(counter_total))", &[]),
        (b"start_timestamp(timestamp(counter_total))", &[]),
        (b"start_timestamp(sum(counter_total))", &[]),
    ];
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let mut provider = FixtureProvider::new(2, page, 1);
            provider.series[0].source.sample = sample;
            let control = Control::default();
            let mut settings = start_options(delayed, true);
            settings.lookback_ms = 1500;
            for derived in [false, true] {
                for (expression, expected) in cases {
                    let input = if derived {
                        [b"(".as_slice(), *expression, b")[4s:1s]".as_slice()].concat()
                    } else {
                        expression.to_vec()
                    };
                    let query = engine.compile(&input, settings, &control).unwrap();
                    let (result, _) = query
                        .collect(
                            &provider,
                            if derived {
                                QueryRequest::Instant { time_ms: 4000 }
                            } else {
                                QueryRequest::Range {
                                    start_ms: 1000,
                                    end_ms: 4000,
                                    step_ms: 1000,
                                }
                            },
                            &control,
                        )
                        .unwrap();
                    assert_eq!(
                        result.series.is_empty(),
                        expected.is_empty(),
                        "{expression:?}"
                    );
                    if let Some(series) = result.series.first() {
                        assert_eq!(series.points.len(), expected.len(), "{expression:?}");
                        for (point, (time_ms, value)) in series.points.iter().zip(*expected) {
                            assert_eq!(point.time_ms, *time_ms, "{expression:?}");
                            assert_eq!(float_bits(point), value.to_bits(), "{expression:?}");
                        }
                    }
                    provider.assert_closed();
                }
            }
        }
    }
}

#[test]
fn start_timestamp_keeps_child_failures_and_enabled_duplicate_checks() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for enabled in [false, true] {
                let engine = Engine::default();
                let control = Control::default();
                let settings = start_options(delayed, enabled);
                let mut provider = FixtureProvider::new(1, page, 2);
                provider.series[1].source.fail_page = Some(0);
                for expression in [
                    b"start_timestamp(counter_total)".as_slice(),
                    b"start_timestamp(abs(counter_total))",
                ] {
                    let query = engine.compile(expression, settings, &control).unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 1000 },
                        &control,
                    );
                    assert!(matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(_)))
                    ));
                    report.assert_retained_callback_error_memory();
                    provider.assert_closed();
                    drop(report);
                    drop(query);
                    engine.accounting.snapshot().assert_memory_released();
                }
                let mut provider = FixtureProvider::new(1, page, 2);
                for (series, kind) in provider
                    .series
                    .iter_mut()
                    .zip([b"gauge".as_slice(), b"counter"])
                {
                    series.labels = vec![
                        (b"__name__".to_vec(), b"counter_total".to_vec()),
                        (b"__type__".to_vec(), kind.to_vec()),
                        (b"instance".to_vec(), b"same".to_vec()),
                    ];
                }
                let query = engine
                    .compile(b"start_timestamp(counter_total)", settings, &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 1000 },
                    &control,
                );
                if enabled {
                    assert!(is_duplicate(report.result.as_ref().unwrap_err()));
                } else {
                    assert!(report.result.unwrap().series.is_empty());
                }
                provider.assert_closed();
                report.observations.assert_memory_released();
            }
        }
    }
}

#[test]
fn start_timestamp_keeps_bounded_raw_history_workspace() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut peaks = Vec::new();
            for count in [2048, 16_384] {
                let engine = Engine::default();
                let provider = FixtureProvider::new(count, page, 2);
                let control = Control::default();
                let mut settings = start_options(delayed, true);
                settings.lookback_ms = 1_000_000_000;
                let query = engine
                    .compile(b"start_timestamp(counter_total)", settings, &control)
                    .unwrap();
                let mut sink = RecordingSink::default();
                let observed = query
                    .execute(
                        &provider,
                        QueryRequest::Instant {
                            time_ms: count as i64 * 1000,
                        },
                        &control,
                        &mut sink,
                    )
                    .unwrap();
                assert!(sink.committed && !sink.aborted);
                assert_eq!(observed.output_samples, 2);
                assert!(observed.samples_fetched >= (2 * count) as u64);
                peaks.push(
                    [
                        MemoryKind::Workspace,
                        MemoryKind::ProviderHeld,
                        MemoryKind::BorrowedView,
                    ]
                    .map(|kind| {
                        let memory = observed.memory[kind as usize];
                        assert_eq!(memory.current, 0);
                        memory.peak
                    }),
                );
                // The timestamp selector has two live series on this tick.
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    2
                );
                provider.assert_closed();
            }
            assert_eq!(peaks[0], peaks[1], "page {page} delayed {delayed}");
        }
    }
}

#[test]
fn absent_infers_labels_with_source_matcher_history() {
    // prometheus/prometheus @5241a27fe3c6983549fccc32f6e65917408c63cd
    // promql/functions.go:2848-2880; equality history survives deletion.
    type Labels = &'static [(&'static [u8], &'static [u8])];
    let cases: &[(&[u8], Labels)] = &[
        (
            b"absent(m{z=\"last\",a=\"first\"})",
            &[(b"a", b"first"), (b"z", b"last")],
        ),
        (
            b"absent((m{job=\"a\",foo=\"bar\"}))",
            &[(b"foo", b"bar"), (b"job", b"a")],
        ),
        (
            b"absent(m{job=\"a\",job=\"a\",foo=\"bar\"})",
            &[(b"foo", b"bar")],
        ),
        (
            b"absent(m{job=\"a\",job!=\"b\",job=\"a\",foo=\"bar\"})",
            &[(b"foo", b"bar")],
        ),
        (
            b"absent(m{job=\"a\",job=~\".*\",foo=\"bar\"})",
            &[(b"foo", b"bar")],
        ),
        (
            b"absent(m{job=~\".*\",job=\"a\",foo=\"bar\"})",
            &[(b"foo", b"bar"), (b"job", b"a")],
        ),
        (
            b"absent(m{job=\"\",job=\"a\",foo=\"bar\"})",
            &[(b"foo", b"bar")],
        ),
        (b"absent(m{job=\"\",foo=\"bar\"})", &[(b"foo", b"bar")]),
        (
            b"absent(m{__type__=\"gauge\",__unit__=\"bytes\"})",
            &[(b"__type__", b"gauge"), (b"__unit__", b"bytes")],
        ),
        (
            b"absent(m{a=\"\\xff\",z=\"v\"})",
            &[(b"a", b"\xff"), (b"z", b"v")],
        ),
        (b"absent(sum(m{job=\"worker\"}))", &[]),
        (b"absent(abs(m{job=\"worker\"}))", &[]),
    ];
    for delayed in [false, true] {
        let engine = Engine::default();
        let provider = FixtureProvider::new(0, 1, 0);
        let control = Control::default();
        for (expression, expected) in cases {
            let query = engine
                .compile(expression, options(delayed), &control)
                .unwrap();
            let (result, observed) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            assert_eq!(result.series.len(), 1, "{expression:?}");
            let series = &result.series[0];
            assert_eq!(
                series
                    .labels
                    .0
                    .iter()
                    .map(|label| (&*label.name, &*label.value))
                    .collect::<Vec<_>>(),
                *expected,
                "{expression:?}"
            );
            assert_eq!(series.points.len(), 1);
            assert_eq!(series.points[0].time_ms, 1000);
            assert_eq!(float_bits(&series.points[0]), 1.0f64.to_bits());
            assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn absent_label_inference_respects_visited_argument_edges() {
    use crate::testing::samples::{Sample, SampleValue};
    fn point(index: usize, value: f64) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    let samples: [fn(usize) -> Sample; 3] = [
        |index| point(index, 1.0),
        |index| point(index, 2.0),
        |index| point(index, 3.0),
    ];
    let cases: &[(&[u8], u8)] = &[
        (
            b"topk(scalar(absent((missing{job=\"a\"})) + on(job) vector(1)), m)",
            0,
        ),
        (
            b"quantile(scalar(absent((missing{job=\"a\"})) + on(job) vector(0)), m)",
            1,
        ),
        (b"absent((missing{job=\"a\"}))", 2),
        (b"absent_over_time((missing{job=\"a\"}[2s]))", 2),
    ];
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for request in [
                QueryRequest::Instant { time_ms: 2000 },
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 2000,
                    step_ms: 1000,
                },
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(2, page, 3);
                provider.filter_selectors = true;
                for (index, series) in provider.series.iter_mut().enumerate() {
                    series.labels = vec![
                        (b"__name__".to_vec(), b"m".to_vec()),
                        (b"id".to_vec(), vec![b'a' + index as u8]),
                        (b"job".to_vec(), b"worker".to_vec()),
                    ];
                    series.source.sample = samples[index];
                }
                let instant = matches!(request, QueryRequest::Instant { .. });
                let ticks: &[i64] = if instant { &[2000] } else { &[1000, 2000] };
                for (expression, kind) in cases {
                    let query = engine
                        .compile(expression, options(delayed), &control)
                        .unwrap();
                    let (result, observations) =
                        query.collect(&provider, request, &control).unwrap();
                    let identities = match kind {
                        0 => {
                            let indices = if instant { [2, 1] } else { [1, 2] };
                            indices
                                .into_iter()
                                .map(|index| {
                                    (provider.series[index].labels.clone(), (index + 1) as f64)
                                })
                                .collect::<Vec<_>>()
                        }
                        1 => vec![(vec![], 3.0)],
                        _ => vec![(vec![(b"job".to_vec(), b"a".to_vec())], 1.0)],
                    };
                    let expected = identities
                        .into_iter()
                        .map(|(labels, value)| {
                            (
                                labels,
                                ticks
                                    .iter()
                                    .map(|tick| (*tick, value.to_bits()))
                                    .collect::<Vec<_>>(),
                            )
                        })
                        .collect::<Vec<_>>();
                    let actual = result
                        .series
                        .iter()
                        .map(|series| {
                            (
                                series
                                    .labels
                                    .0
                                    .iter()
                                    .map(|label| (label.name.to_vec(), label.value.to_vec()))
                                    .collect::<Vec<_>>(),
                                series
                                    .points
                                    .iter()
                                    .map(|point| (point.time_ms, float_bits(point)))
                                    .collect::<Vec<_>>(),
                            )
                        })
                        .collect::<Vec<_>>();
                    assert_eq!(actual, expected, "{expression:?}, page={page}, {request:?}");
                    assert!(result.annotations.is_empty());
                    assert_eq!(
                        observations.output_samples,
                        (expected.len() * ticks.len()) as u64
                    );
                    for kind in [
                        MemoryKind::Workspace,
                        MemoryKind::ProviderHeld,
                        MemoryKind::BorrowedView,
                    ] {
                        assert_eq!(observations.memory[kind as usize].current, 0);
                    }
                    drop((result, query));
                    provider.assert_closed();
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn absent_counts_every_nonstale_kind_and_exhausts_its_child() {
    use crate::testing::samples::{Sample, SampleValue};
    use crate::{histogram::FloatHistogram, model::value::STALE_NAN_BITS};
    fn zero(_: usize) -> Sample {
        Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::Float(0.0),
        }
    }
    fn nan(_: usize) -> Sample {
        Sample {
            value: SampleValue::Float(f64::from_bits(0x7ff8_0000_0000_0042)),
            ..zero(0)
        }
    }
    fn histogram(_: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: 1.0,
                zero_count: 1.0,
                ..FloatHistogram::default()
            }),
            ..zero(0)
        }
    }
    fn stale(_: usize) -> Sample {
        Sample {
            value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            ..zero(0)
        }
    }
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            for (sample, empty) in [
                (zero as fn(usize) -> Sample, true),
                (nan, true),
                (histogram, true),
                (stale, false),
            ] {
                let engine = Engine::default();
                let mut provider = FixtureProvider::new(1, page_size, 2);
                for series in &mut provider.series {
                    series.source.sample = sample;
                }
                let control = Control::default();
                let query = engine
                    .compile(b"absent(counter_total)", options(delayed), &control)
                    .unwrap();
                let (result, observed) = query
                    .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                    .unwrap();
                assert_eq!(result.series.is_empty(), empty);
                if !empty {
                    assert_eq!(float_bits(&result.series[0].points[0]), 1.0f64.to_bits());
                }
                assert_eq!(
                    observed.memory[MemoryKind::ProviderHeld as usize].current,
                    0
                );
                provider.assert_closed();
            }
            let engine = Engine::default();
            let mut provider = FixtureProvider::new(1, page_size, 2);
            provider.series[1].source.fail_page = Some(0);
            let control = Control::default();
            let query = engine
                .compile(b"absent(counter_total)", options(delayed), &control)
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Instant { time_ms: 1000 },
                &control,
            );
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Storage(_)))
            ));
            provider.assert_closed();
            assert_eq!(
                report.observations.memory[MemoryKind::ProviderHeld as usize].current,
                0
            );
            report.assert_retained_callback_error_memory();
            drop(report);
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn absent_range_checks_all_input_ordinals_at_each_step() {
    fn early(_: usize) -> crate::testing::samples::Sample {
        crate::testing::test_storage::counter(0)
    }
    fn late(_: usize) -> crate::testing::samples::Sample {
        crate::testing::test_storage::counter(2)
    }
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let mut provider = FixtureProvider::new(1, page_size, 2);
            provider.series[0].source.sample = early;
            provider.series[1].source.sample = late;
            let control = Control::default();
            let mut settings = options(delayed);
            settings.lookback_ms = 1000;
            let query = engine
                .compile(b"absent(counter_total{job=\"worker\"})", settings, &control)
                .unwrap();
            let (result, _) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 4000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(result.series.len(), 1);
            let series = &result.series[0];
            assert_eq!(
                series
                    .points
                    .iter()
                    .map(|point| point.time_ms)
                    .collect::<Vec<_>>(),
                vec![2000, 4000]
            );
            assert!(
                series
                    .points
                    .iter()
                    .all(|point| float_bits(point) == 1.0f64.to_bits())
            );
            assert_eq!(series.labels.0.len(), 1);
            assert_eq!(&*series.labels.0[0].name, b"job");
            assert_eq!(&*series.labels.0[0].value, b"worker");
            let query = engine
                .compile(b"timestamp(absent(missing))", settings, &control)
                .unwrap();
            let (result, _) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 4000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(result.series.len(), 1);
            for (index, point) in result.series[0].points.iter().enumerate() {
                assert_eq!(float_bits(point), (index as f64 + 1.0).to_bits());
            }
            provider.assert_closed();
        }
    }
}

#[test]
fn absent_over_time_combines_windows_and_infers_labels() {
    use crate::testing::samples::{Sample, SampleValue};
    use crate::{histogram::FloatHistogram, model::value::STALE_NAN_BITS};
    fn early(_: usize) -> Sample {
        crate::testing::test_storage::counter(0)
    }
    fn late(_: usize) -> Sample {
        Sample {
            time_ms: 3000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram::default()),
        }
    }
    fn stale(_: usize) -> Sample {
        Sample {
            time_ms: 2000,
            start_time_ms: 0,
            value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
        }
    }
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let mut provider = FixtureProvider::new(1, page_size, 3);
            for (series, sample) in
                provider
                    .series
                    .iter_mut()
                    .zip([early as fn(usize) -> Sample, late, stale])
            {
                series.source.sample = sample;
            }
            let control = Control::default();
            for (expression, expected_times) in [
                (
                    b"absent_over_time((counter_total{job=\"worker\"}[1s]))".as_slice(),
                    &[2000, 4000][..],
                ),
                (
                    b"absent_over_time(counter_total[1s] @ 2)",
                    &[1000, 2000, 3000, 4000][..],
                ),
                (b"absent_over_time(counter_total[1s] @ 3)", &[][..]),
            ] {
                let query = engine
                    .compile(expression, options(delayed), &control)
                    .unwrap();
                let (result, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 4000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(result.series.is_empty(), expected_times.is_empty());
                if let Some(series) = result.series.first() {
                    assert_eq!(
                        series
                            .points
                            .iter()
                            .map(|point| point.time_ms)
                            .collect::<Vec<_>>(),
                        expected_times
                    );
                    assert!(
                        series
                            .points
                            .iter()
                            .all(|point| float_bits(point) == 1.0f64.to_bits())
                    );
                    if expression == b"absent_over_time((counter_total{job=\"worker\"}[1s]))" {
                        assert_eq!(series.labels.0.len(), 1);
                        assert_eq!(&*series.labels.0[0].value, b"worker");
                    }
                }
            }
            let query = engine.compile(b"absent_over_time(missing{__type__=\"gauge\",__unit__=\"bytes\",job=\"worker\"}[1s])", options(delayed), &control).unwrap();
            let (result, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            assert_eq!(result.series.len(), 1);
            let labels = &result.series[0].labels.0;
            assert_eq!(labels.len(), if delayed { 1 } else { 3 });
            assert_eq!(&*labels.last().unwrap().name, b"job");
            assert_eq!(&*labels.last().unwrap().value, b"worker");
            provider.assert_closed();
        }
    }
}

#[test]
fn absent_over_time_validates_all_series_before_global_presence() {
    // Source engine.go:2470-2509 short-circuits only after all raw series were evaluated.
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            for invalid_metadata in [false, true] {
                let engine = Engine::default();
                let mut provider = FixtureProvider::new(3, page_size, 2);
                provider.series[if invalid_metadata { 0 } else { 1 }]
                    .source
                    .fail_page = Some(0);
                if invalid_metadata {
                    provider.series[1].labels[0].0.clear();
                }
                let control = Control::default();
                let query = engine
                    .compile(
                        b"absent_over_time(counter_total[1s])",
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
                if invalid_metadata {
                    assert!(matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(
                            crate::storage::StorageError::Invalid("empty label name")
                        )))
                    ));
                } else {
                    assert!(matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(
                            crate::storage::StorageError::Provider(_)
                        )))
                    ));
                }
                provider.assert_closed();
                report.assert_retained_callback_error_memory();
                assert_eq!(
                    report.observations.memory[MemoryKind::ProviderHeld as usize].current,
                    0
                );
                drop(report);
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn absent_over_time_replays_long_raw_windows_without_retaining_history() {
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut peaks = Vec::new();
            for count in [2048, 16_384] {
                let engine = Engine::default();
                let provider = FixtureProvider::new(count, page_size, 2);
                let control = Control::default();
                let query = engine
                    .compile(
                        b"absent_over_time(counter_total[1000000s])",
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let mut sink = RecordingSink::default();
                let observed = query
                    .execute(
                        &provider,
                        QueryRequest::Instant {
                            time_ms: count as i64 * 1000,
                        },
                        &control,
                        &mut sink,
                    )
                    .unwrap();
                assert!(sink.committed && !sink.aborted);
                assert_eq!(observed.output_samples, 0);
                assert!(observed.samples_fetched >= (2 * count) as u64);
                peaks.push(
                    [
                        MemoryKind::Workspace,
                        MemoryKind::ProviderHeld,
                        MemoryKind::BorrowedView,
                    ]
                    .map(|kind| {
                        let memory = observed.memory[kind as usize];
                        assert_eq!(memory.current, 0);
                        memory.peak
                    }),
                );
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    1
                );
                provider.assert_closed();
            }
            assert_eq!(peaks[0], peaks[1], "page {page_size} delayed {delayed}");
        }
    }
}

#[test]
fn fractional_rate_offset_does_not_cross_the_source_alert_threshold() {
    use crate::histogram::{FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: 500 + index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(10.0 + index as f64 * 5.0),
        }
    }
    fn with_start(index: usize) -> Sample {
        Sample {
            start_time_ms: -498,
            ..sample(index)
        }
    }
    fn native(index: usize) -> Sample {
        let mut point = sample(index);
        let SampleValue::Float(value) = point.value else {
            unreachable!()
        };
        point.value = SampleValue::FloatHistogram(FloatHistogram {
            count: value,
            sum: 2.0 * value,
            positive_spans: Some(
                vec![Span {
                    offset: 0,
                    length: 1,
                }]
                .into(),
            ),
            positive_buckets: Some(vec![value].into()),
            ..FloatHistogram::default()
        });
        point
    }
    fn native_with_start(index: usize) -> Sample {
        Sample {
            start_time_ms: -498,
            ..native(index)
        }
    }
    for page in [1, 17, 1024] {
        for (make_sample, expression) in [
            (
                sample as fn(usize) -> Sample,
                b"rate(counter_total[4s] offset -0.0015) > 4.999".as_slice(),
            ),
            (
                with_start,
                b"rate(counter_total[4s] offset -0.0015) > 4.999".as_slice(),
            ),
            (
                native,
                b"histogram_count(rate(counter_total[4s] offset -0.0015)) > 4.999".as_slice(),
            ),
            (
                native_with_start,
                b"histogram_count(rate(counter_total[4s] offset -0.0015)) > 4.999".as_slice(),
            ),
        ] {
            let mut provider = FixtureProvider::new(3, page, 1);
            provider.series[0].source.sample = make_sample;
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    expression,
                    EngineOptions {
                        start_timestamps: true,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let (output, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 3500 }, &control)
                .unwrap();
            assert!(output.series.is_empty());
            drop(output);
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn fixed_fractional_offsets_preserve_scan_and_original_storage_bounds() {
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: [5999, 6000, 6001, 6500, 8500, 9999, 10000][index],
            start_time_ms: 0,
            value: SampleValue::Float(10.0 + 5.0 * index as f64),
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(7, page, 1);
        provider.series[0].source.sample = sample;
        let engine = Engine::default();
        let control = Control::default();
        for (expression, expected) in [
            (
                b"count_over_time(counter_total[4s] @10 offset 0.0015)".as_slice(),
                4.0_f64,
            ),
            (
                b"last_over_time(counter_total[4s] @10 offset 0.0015)".as_slice(),
                30.0,
            ),
            (b"counter_total @10 offset 0.0015".as_slice(), 30.0),
            (
                b"timestamp(counter_total @10 offset 0.0015)".as_slice(),
                9.999,
            ),
        ] {
            let query = engine
                .compile(expression, EngineOptions::default(), &control)
                .unwrap();
            let (output, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 3500 }, &control)
                .unwrap();
            assert_eq!(output.series.len(), 1);
            assert_eq!(output.series[0].points.len(), 1);
            assert!(
                matches!(output.series[0].points[0].value, OwnedValue::Float(value) if value.to_bits() == expected.to_bits())
            );
            assert_eq!(output.series[0].points[0].time_ms, 3500);
        }
        let query = engine
            .compile(
                b"counter_total[4s] @10 offset 0.0015",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let (output, _) = query
            .collect(&provider, QueryRequest::Instant { time_ms: 3500 }, &control)
            .unwrap();
        assert_eq!(output.series.len(), 1);
        assert_eq!(
            output.series[0]
                .points
                .iter()
                .map(|point| point.time_ms)
                .collect::<Vec<_>>(),
            [6000, 6001, 6500, 8500]
        );
        drop(output);
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn evaluation_clock_conversion_preserves_the_original_preprocessing_context() {
    let provider = FixtureProvider::new(0, 1, 0);
    let engine = Engine::default();
    let control = Control::default();
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..ParserOptions::default()
        },
        ..EngineOptions::default()
    };
    for time_ms in [
        9_007_199_254_740_991_i64,
        9_007_199_254_740_992,
        i64::MAX - 1000,
        i64::MIN + 1000,
    ] {
        let evaluated_time_ms = time_ms.wrapping_mul(1_000_000) / 1_000_000;
        for (expression, value) in [
            (b"time()".as_slice(), evaluated_time_ms as f64 / 1000.0),
            (b"start()".as_slice(), time_ms as f64 / 1000.0),
            (b"end()".as_slice(), time_ms as f64 / 1000.0),
        ] {
            let query = engine.compile(expression, options, &control).unwrap();
            let (output, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms }, &control)
                .unwrap();
            let (actual_time_ms, actual) = output.scalar.unwrap();
            assert_eq!(actual_time_ms, evaluated_time_ms);
            assert_eq!(actual.to_bits(), value.to_bits());
            assert_eq!(output.header.start_ms, evaluated_time_ms);
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn wrapped_duration_dispatch_keeps_raw_and_evaluator_clocks_separate() {
    // Pinned engine.go instant dispatch tests raw endpoints and the converted duration.
    let provider = FixtureProvider::new(0, 1, 0);
    let engine = Engine::default();
    let control = Control::default();
    for step_ms in [1_i64 << 58, i64::MAX] {
        for expression in [b"time()".as_slice(), b"vector(time())".as_slice()] {
            let query = engine
                .compile(expression, EngineOptions::default(), &control)
                .unwrap();
            let (output, _) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 0,
                        end_ms: 0,
                        step_ms,
                    },
                    &control,
                )
                .unwrap();
            let instant = step_ms == 1_i64 << 58;
            let scalar = expression == b"time()";
            assert_eq!(output.header.step_ms, if instant { 0 } else { -1 });
            assert_eq!(
                output.header.value_type,
                if instant {
                    if scalar {
                        ValueType::Scalar
                    } else {
                        ValueType::Vector
                    }
                } else {
                    ValueType::Matrix
                }
            );
            if instant && scalar {
                assert_eq!(output.scalar, Some((0, 0.0)));
                assert!(output.series.is_empty());
            } else {
                assert!(output.scalar.is_none());
                assert_eq!(output.series.len(), 1);
                assert_eq!(output.series[0].points.len(), 1);
                assert_eq!(output.series[0].points[0].time_ms, 0);
                assert_eq!(float_bits(&output.series[0].points[0]), 0);
            }
            drop(output);
            drop(query);
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn root_activation_keeps_empty_bounds_and_division_before_child_errors() {
    // Pinned evaluator.eval returns an empty range before computing numSteps.
    let provider = FixtureProvider::new(0, 1, 0);
    let engine = Engine::default();
    let control = Control::default();
    for expression in [
        b"vector(time())".as_slice(),
        b"label_replace(vector(time()),\"dst\",\"$1\",\"id\",\"(\")".as_slice(),
    ] {
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let failure = query
            .collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 0,
                    end_ms: 1_i64 << 58,
                    step_ms: 1_i64 << 58,
                },
                &control,
            )
            .unwrap_err();
        assert!(matches!(
            &failure,
            ExecutionError::Evaluation(EvaluationError::WrappedRuntime(bytes))
                if &**bytes == b"unexpected error: runtime error: integer divide by zero"
        ));
        drop(failure);
        let (output, _) = query
            .collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 9_223_372_036_854,
                    end_ms: 9_223_372_036_855,
                    step_ms: 1_i64 << 58,
                },
                &control,
            )
            .unwrap();
        assert!(output.header.end_ms < output.header.start_ms);
        assert!(output.series.is_empty());
        assert!(output.scalar.is_none());
        drop(output);
        drop(query);
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
    assert_eq!(provider.counts.series_opened.load(Ordering::Relaxed), 0);
}

#[test]
fn range_parameter_exhaustion_uses_completed_scalar_length() {
    // Pinned engine.go:2239-2245 evaluates the scalar once; 2351-2359 indexes its second tick.
    fn singleton(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(2.0),
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(1, page, 1);
        provider.series[0].source.sample = singleton;
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(
                b"predict_linear(counter_total[1ms],time())",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let failure = query
            .collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 0,
                    end_ms: 0,
                    step_ms: i64::MAX,
                },
                &control,
            )
            .unwrap_err();
        assert!(matches!(
            &failure,
            ExecutionError::Evaluation(EvaluationError::WrappedRuntime(bytes))
                if &**bytes == b"unexpected error: runtime error: index out of range [1] with length 1"
        ));
        drop(failure);
        drop(query);
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn default_subquery_interval_requires_positive_milliseconds() {
    let engine = Engine::default();
    for interval in [0, -1, -(1_i64 << 62), i64::MIN, 1, 60_000] {
        let options = EngineOptions {
            no_step_subquery_interval_ms: interval,
            ..EngineOptions::default()
        };
        let result = engine.compile(b"vector(time())[2ms:]", options, &Control::default());
        if interval > 0 {
            result.unwrap();
        } else {
            assert!(matches!(
                result,
                Err(CompileError::InvalidOption(
                    "default subquery interval must be at least 1 ms"
                ))
            ));
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn sort_preserves_owned_and_parent_input_order() {
    use crate::testing::samples::{Sample, SampleValue};
    fn negative(_: usize) -> Sample {
        Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: SampleValue::Float(-4.0),
        }
    }
    fn zero(_: usize) -> Sample {
        Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: SampleValue::Float(0.0),
        }
    }
    fn positive(_: usize) -> Sample {
        Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: SampleValue::Float(2.0),
        }
    }
    for page_size in [1, 17, 1024] {
        for (expression, expected) in [
            ("sort(m)", [b"negative".as_slice(), b"zero", b"positive"]),
            (
                "abs(sort(m))",
                [b"negative".as_slice(), b"zero", b"positive"],
            ),
            (
                "sort_desc(m)",
                [b"positive".as_slice(), b"zero", b"negative"],
            ),
        ] {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(1, page_size, 3);
            for (series, (name, generator)) in provider.series.iter_mut().zip([
                (b"positive".as_slice(), positive as fn(usize) -> Sample),
                (b"negative".as_slice(), negative as fn(usize) -> Sample),
                (b"zero".as_slice(), zero as fn(usize) -> Sample),
            ]) {
                series.labels = vec![
                    (b"__name__".to_vec(), b"m".to_vec()),
                    (b"id".to_vec(), name.to_vec()),
                ];
                series.source.sample = generator;
            }
            let (output, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            let identities: Vec<_> = output
                .series
                .iter()
                .map(|row| {
                    &*row
                        .labels
                        .0
                        .iter()
                        .find(|label| &*label.name == b"id")
                        .unwrap()
                        .value
                })
                .collect();
            assert_eq!(identities, expected, "{expression}, page={page_size}");
            provider.assert_closed();
            drop((output, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

fn ranking_winner_subset_provider(bottom: bool, page: usize) -> FixtureProvider {
    fn sample<const ROW: usize, const BOTTOM: bool>(
        index: usize,
    ) -> crate::testing::samples::Sample {
        let winner = match index {
            0 => ROW == 2 || ROW == 5,
            1 => ROW == 1 || ROW == 5,
            _ => ROW == 1 || ROW == 3,
        };
        let magnitude = if winner {
            (10 * (ROW + 1) + index) as f64
        } else {
            0.0
        };
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(if BOTTOM {
                -magnitude
            } else {
                magnitude
            }),
        }
    }
    fn provider<const BOTTOM: bool>(page: usize) -> FixtureProvider {
        let mut result = FixtureProvider::new(3, page, 6);
        let samples: [fn(usize) -> crate::testing::samples::Sample; 6] = [
            sample::<0, BOTTOM>,
            sample::<1, BOTTOM>,
            sample::<2, BOTTOM>,
            sample::<3, BOTTOM>,
            sample::<4, BOTTOM>,
            sample::<5, BOTTOM>,
        ];
        for (row, sample) in result.series.iter_mut().zip(samples) {
            row.source.counters = Default::default();
            row.source.sample = sample;
        }
        result.series.reverse();
        result
    }
    if bottom {
        provider::<true>(page)
    } else {
        provider::<false>(page)
    }
}

struct RankingSubsetSink<'a> {
    output: RecordingSink,
    provider: &'a FixtureProvider,
    marks: Vec<Vec<usize>>,
    identities: Vec<(u8, usize)>,
    first_in_tick: Option<u8>,
    cancel_after_first: bool,
    control: &'a Control,
}

impl OutputSink for RankingSubsetSink<'_> {
    fn begin(&mut self, header: OutputHeader) -> Result<(), AccountedVec<u8>> {
        assert_eq!(header.value_type, ValueType::Matrix);
        assert_eq!(
            (header.start_ms, header.end_ms, header.step_ms),
            (1000, 3000, 1000)
        );
        self.output.begin(header)
    }
    fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
        let OutputChunk::Series {
            series_id,
            labels,
            points,
        } = &chunk
        else {
            panic!("subset series")
        };
        let expected = [
            (5, 1000, 60.0_f64),
            (2, 1000, 30.0),
            (5, 2000, 61.0),
            (1, 2000, 21.0),
            (3, 3000, 42.0),
            (1, 3000, 22.0),
        ];
        let tick = self.output.chunks / 2;
        let identity = labels[0].value[0] - b'0';
        let &(_, time, value) = expected[2 * tick..2 * tick + 2]
            .iter()
            .find(|(member, _, _)| *member == identity)
            .expect("winner for this tick");
        if self.output.chunks.is_multiple_of(2) {
            self.first_in_tick = Some(identity);
        } else {
            assert_ne!(self.first_in_tick.take(), Some(identity));
        }
        if let Some((_, prior)) = self.identities.iter().find(|(label, _)| *label == identity) {
            assert_eq!(*series_id, *prior);
        } else {
            assert!(
                self.identities
                    .iter()
                    .all(|(_, prior)| *prior != *series_id)
            );
            self.identities.push((identity, *series_id));
        }
        assert_eq!(labels.len(), 2);
        assert_eq!(labels[0].name, b"instance");
        assert_eq!(labels[0].value, [b'0' + identity]);
        assert_eq!(labels[1].name, b"job");
        assert_eq!(labels[1].value, b"worker");
        assert_eq!(points.len(), 1);
        assert_eq!(points[0].time_ms, time);
        assert_eq!(points[0].start_time_ms, 0);
        let crate::model::value::SampleValueRef::Float(actual) = points[0].value else {
            panic!("float subset point")
        };
        assert_eq!(actual.to_bits(), value.to_bits());
        self.output.chunk(chunk)?;
        self.marks.push(
            self.provider
                .series
                .iter()
                .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
                .collect(),
        );
        if self.cancel_after_first && self.output.chunks == 1 {
            self.control.cancellation.cancel();
        }
        Ok(())
    }
    fn commit(&mut self, observations: &QueryObservations) -> Result<(), AccountedVec<u8>> {
        assert_eq!(observations.output_samples, 6);
        assert_eq!(observations.statistics.samples.total_queryable_samples, 18);
        self.output.commit(observations)
    }
    fn abort(&mut self) {
        self.output.abort();
    }
}

#[test]
fn ranking_winner_subset_keeps_empty_cold_delivery_and_actual_failure_phases() {
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 3000,
        step_ms: 1000,
    };
    for bottom in [false, true] {
        for delayed in [false, true] {
            for page in [1, 17, 1024] {
                let engine = Engine::default();
                let control = Control::default();
                let operator = if bottom { "bottomk" } else { "topk" };
                let compiled = engine
                    .compile(
                        format!("abs({operator}(2,counter_total))").as_bytes(),
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let healthy = ranking_winner_subset_provider(bottom, page);
                let mut sink = RankingSubsetSink {
                    output: RecordingSink::default(),
                    provider: &healthy,
                    marks: Vec::new(),
                    identities: Vec::new(),
                    first_in_tick: None,
                    cancel_after_first: false,
                    control: &control,
                };
                let report = compiled.execute_reported(&healthy, request, &control, &mut sink);
                report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert!(sink.output.committed && !sink.output.aborted);
                assert_eq!(sink.marks.len(), 6);
                let position = |identity: u8| {
                    healthy
                        .series
                        .iter()
                        .position(|row| {
                            row.labels.iter().any(|(name, value)| {
                                name == b"instance" && value.as_slice() == [b'0' + identity]
                            })
                        })
                        .unwrap()
                };
                let loser = position(0);
                let suffix = position(5);
                let selected = position(2);
                healthy.assert_closed();
                drop((report, sink));
                for (phase, target, acquisition, outputs) in [
                    ("cold-loser", loser, 1, 0),
                    ("cold-suffix", suffix, 1, 0),
                    ("selected", selected, 1, 0),
                    ("new-clock-loser", loser, 1, 2),
                    ("output", loser, 0, 1),
                    ("cancel", loser, 0, 1),
                ] {
                    let mut input = ranking_winner_subset_provider(bottom, page);
                    if phase == "new-clock-loser" {
                        // The exact 1s sample satisfies tick one. Tick two requires terminal Next.
                        input.series[target].source.count = 1;
                        input.series[target].source.fail_terminal = true;
                    } else if acquisition != 0 {
                        input.series[target].source.fail_position = Some(0);
                    }
                    let control = Control::default();
                    let account = compiled.execution_accounting();
                    let mut sink = RankingSubsetSink {
                        output: RecordingSink {
                            fail_after: (phase == "output").then_some(1),
                            ..RecordingSink::default()
                        },
                        provider: &input,
                        marks: Vec::new(),
                        identities: Vec::new(),
                        first_in_tick: None,
                        cancel_after_first: phase == "cancel",
                        control: &control,
                    };
                    let report = compiled
                        .execute_reported_in(&input, request, &control, &mut sink, &account);
                    match (phase, &report.result) {
                        ("output", Err(ExecutionError::Sink(_))) => (),
                        (
                            "cancel",
                            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                                Interrupted::Cancelled,
                            ))),
                        ) => (),
                        (
                            _,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(bytes),
                            ))),
                        ) if &**bytes == b"injected page failure" => (),
                        _ => panic!("unexpected subset failure {phase}: {:?}", report.result),
                    }
                    assert!(sink.output.begun && sink.output.aborted && !sink.output.committed);
                    assert_eq!(sink.output.chunks, outputs, "{phase}");
                    assert_eq!(
                        report.observations.output_samples,
                        (outputs - usize::from(phase == "output")) as u64
                    );
                    if acquisition != 0 {
                        assert_eq!(
                            input.series[target]
                                .source
                                .counters
                                .opened
                                .load(Ordering::Relaxed),
                            acquisition
                        );
                    }
                    println!(
                        "{{\"subset_failure\":\"{phase}\",\"bottom\":{bottom},\"delayed\":{delayed},\"page\":{page},\"outputs\":{outputs},\"acquisition\":{acquisition}}}"
                    );
                    input.assert_closed();
                    drop((report, sink));
                    account.snapshot().assert_memory_released();
                }
                drop(compiled);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn mapped_ranking_range_avoids_repeated_completed_winner_reads() {
    let mut observations = Vec::new();
    for operator in ["topk", "bottomk"] {
        for wrapper in 0..4 {
            let ranking = format!("{operator} by(instance)(1,counter_total)");
            let expression = match wrapper {
                0 => ranking,
                1 => format!("abs({ranking})"),
                2 => format!("({ranking})*2"),
                _ => format!("-({ranking})"),
            };
            for page in [1, 17, 1024] {
                let mut reads = Vec::new();
                for count in [2, 4, 8, 16] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut input = FixtureProvider::new(3, page, count);
                    for series in &mut input.series {
                        series.source.counters = Default::default();
                        series.source.sample = |index| crate::testing::samples::Sample {
                            time_ms: (index as i64 + 1) * 1000,
                            start_time_ms: 0,
                            value: crate::testing::samples::SampleValue::Float(1.0),
                        };
                    }
                    input.series.reverse();
                    let query = engine
                        .compile(expression.as_bytes(), EngineOptions::default(), &control)
                        .unwrap();
                    let report = query.collect_reported(
                        &input,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    let output = report.result.as_ref().unwrap();
                    assert_eq!(output.series.len(), count);
                    assert!(report.annotations.is_empty());
                    let mut identities: Vec<_> = (0..count).map(|i| i.to_string()).collect();
                    identities.sort();
                    for (row, identity) in output.series.iter().zip(&identities) {
                        let labels: Vec<_> = row
                            .labels
                            .0
                            .iter()
                            .map(|label| (&*label.name, &*label.value))
                            .collect();
                        let mut expected = vec![
                            (b"instance".as_slice(), identity.as_bytes()),
                            (b"job".as_slice(), b"worker".as_slice()),
                        ];
                        if wrapper == 0 {
                            expected.insert(0, (b"__name__", b"counter_total"));
                        }
                        assert_eq!(labels, expected, "{expression}, page={page}");
                        assert_eq!(row.points.len(), 3);
                        let value: f64 = match wrapper {
                            2 => 2.0,
                            3 => -1.0,
                            _ => 1.0,
                        };
                        for (position, point) in row.points.iter().enumerate() {
                            assert_eq!(point.time_ms, (position as i64 + 1) * 1000);
                            assert_eq!(float_bits(point), value.to_bits());
                        }
                    }
                    assert_eq!(report.observations.output_samples, 3 * count as u64);
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        3 * count as u64
                    );
                    let fetched: usize = input
                        .series
                        .iter()
                        .map(|row| row.source.counters.samples_returned.load(Ordering::Relaxed))
                        .sum();
                    assert_eq!(report.observations.samples_fetched, fetched as u64);
                    assert!(
                        input
                            .series
                            .iter()
                            .all(|row| { row.source.counters.peak.load(Ordering::Relaxed) == 1 })
                    );
                    println!(
                        "{{\"ranking_growth\":{expression:?},\"rows\":{count},\"page_size\":{page},\"fetched\":{},\"work\":{}}}",
                        report.observations.samples_fetched, report.observations.work
                    );
                    reads.push(report.observations.samples_fetched);
                    input.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
                observations.push((expression.clone(), page, reads));
            }
        }
    }
    // Check growth only after every complete result and owner has been checked.
    assert!(
        observations
            .iter()
            .filter(|(expression, _, _)| expression.starts_with("abs("))
            .all(|(_, _, reads)| reads[3] <= 3 * reads[2]),
        "mapped rankings must avoid repeated completed winner reads: {observations:?}"
    );
}

#[test]
fn completed_ranking_machine_preserves_provider_failures_at_actual_delivery_phases() {
    struct Sink<'a> {
        output: RecordingSink,
        provider: &'a FixtureProvider,
        marks: Vec<Vec<usize>>,
        cancel_after: Option<usize>,
        control: &'a Control,
    }
    impl OutputSink for Sink<'_> {
        fn begin(&mut self, header: OutputHeader) -> Result<(), AccountedVec<u8>> {
            self.output.begin(header)
        }
        fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
            assert!(matches!(chunk, OutputChunk::Series { .. }));
            self.output.chunk(chunk)?;
            self.marks.push(
                self.provider
                    .series
                    .iter()
                    .map(|series| series.source.counters.opened.load(Ordering::Relaxed))
                    .collect(),
            );
            if self.cancel_after == Some(self.output.chunks) {
                self.control.cancellation.cancel();
            }
            Ok(())
        }
        fn commit(&mut self, observations: &QueryObservations) -> Result<(), AccountedVec<u8>> {
            self.output.commit(observations)
        }
        fn abort(&mut self) {
            self.output.abort();
        }
    }
    let provider = |page| {
        let mut input = FixtureProvider::new(2, page, 3);
        for row in &mut input.series {
            row.source.counters = Default::default();
        }
        input.series.reverse();
        input
    };
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 2000,
        step_ms: 1000,
    };
    for operator in ["topk", "bottomk"] {
        for delayed in [false, true] {
            for page in [1, 17, 1024] {
                let engine = Engine::default();
                let control = Control::default();
                let compiled = engine
                    .compile(
                        format!("abs({operator} by(instance)(1,counter_total))").as_bytes(),
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let calibration = provider(page);
                let mut sink = Sink {
                    output: RecordingSink::default(),
                    provider: &calibration,
                    marks: Vec::new(),
                    cancel_after: None,
                    control: &control,
                };
                let report = compiled.execute_reported(&calibration, request, &control, &mut sink);
                report.result.as_ref().unwrap();
                assert!(sink.output.committed && !sink.output.aborted);
                assert_eq!(sink.marks.len(), 6);
                calibration.assert_closed();
                drop((report, sink));
                for (phase, target, acquisition, outputs) in [
                    ("cold-suffix", 0, 1, 0),
                    ("cold-selected", 1, 1, 0),
                    ("next-clock", 0, 1, 3),
                    ("output", 0, 0, 1),
                    ("cancel", 0, 0, 1),
                ] {
                    let mut input = provider(page);
                    if phase == "next-clock" {
                        // All three 1s points precede the required 2s EOF on this member.
                        input.series[target].source.count = 1;
                        input.series[target].source.fail_terminal = true;
                    } else if acquisition != 0 {
                        input.series[target].source.fail_position = Some(0);
                    }
                    let control = Control::default();
                    let account = compiled.execution_accounting();
                    let mut sink = Sink {
                        output: RecordingSink {
                            fail_after: (phase == "output").then_some(1),
                            ..RecordingSink::default()
                        },
                        provider: &input,
                        marks: Vec::new(),
                        cancel_after: (phase == "cancel").then_some(1),
                        control: &control,
                    };
                    let report = compiled
                        .execute_reported_in(&input, request, &control, &mut sink, &account);
                    match (phase, &report.result) {
                        ("output", Err(ExecutionError::Sink(_))) => (),
                        (
                            "cancel",
                            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                                Interrupted::Cancelled,
                            ))),
                        ) => (),
                        (
                            _,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(bytes),
                            ))),
                        ) if &**bytes == b"injected page failure" => (),
                        _ => panic!("unexpected failure phase {phase}: {:?}", report.result),
                    }
                    assert!(sink.output.begun && sink.output.aborted && !sink.output.committed);
                    assert_eq!(sink.output.chunks, outputs, "{phase}, page={page}");
                    assert_eq!(
                        report.observations.output_samples,
                        (outputs - usize::from(phase == "output")) as u64
                    );
                    if acquisition != 0 {
                        assert_eq!(
                            input.series[target]
                                .source
                                .counters
                                .opened
                                .load(Ordering::Relaxed),
                            acquisition
                        );
                    }
                    println!(
                        "{{\"ranking_failure\":\"{phase}\",\"operator\":\"{operator}\",\"delayed\":{delayed},\"page\":{page},\"outputs\":{outputs},\"acquisition\":{acquisition}}}"
                    );
                    input.assert_closed();
                    drop((report, sink));
                    account.snapshot().assert_memory_released();
                }
                drop(compiled);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn nested_sort_range_avoids_repeated_permutation_prefixes() {
    let mut observations = Vec::new();
    for (expression, timestamps) in [
        ("abs(sort(counter_total))", false),
        ("timestamp(sort_desc(counter_total))", true),
        ("abs(sort_by_label(counter_total,\"instance\"))", false),
    ] {
        for page in [1, 17, 1024] {
            for count in [32, 128] {
                let engine = Engine::default();
                let control = Control::default();
                let mut input = FixtureProvider::new(3, page, count);
                for series in &mut input.series {
                    series.source.counters = Default::default();
                    series.source.sample = |index| crate::testing::samples::Sample {
                        time_ms: (index as i64 + 1) * 1000,
                        start_time_ms: 0,
                        value: crate::testing::samples::SampleValue::Float(1.0),
                    };
                }
                input.series.reverse();
                let query = engine
                    .compile(
                        expression.as_bytes(),
                        EngineOptions {
                            parser: ParserOptions {
                                experimental_functions: true,
                                ..ParserOptions::default()
                            },
                            ..EngineOptions::default()
                        },
                        &control,
                    )
                    .unwrap();
                let report = query.collect_reported(
                    &input,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                    &control,
                );
                let output = report.result.as_ref().unwrap();
                let mut identities: Vec<_> = (0..count).map(|i| i.to_string()).collect();
                identities.sort();
                assert_eq!(output.series.len(), count);
                assert_eq!(report.annotations.len(), 1);
                for (row, identity) in output.series.iter().zip(&identities) {
                    assert_eq!(row.labels.0.len(), 2);
                    assert_eq!(&*row.labels.0[0].name, b"instance");
                    assert_eq!(&*row.labels.0[0].value, identity.as_bytes());
                    assert_eq!(&*row.labels.0[1].name, b"job");
                    assert_eq!(&*row.labels.0[1].value, b"worker");
                    assert_eq!(row.points.len(), 3);
                    for (position, point) in row.points.iter().enumerate() {
                        assert_eq!(point.time_ms, (position as i64 + 1) * 1000);
                        let expected = if timestamps {
                            (position + 1) as f64
                        } else {
                            1.0
                        };
                        assert_eq!(float_bits(point), expected.to_bits());
                    }
                }
                assert_eq!(report.observations.output_samples, 3 * count as u64);
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    3 * count as u64
                );
                let fetched: usize = input
                    .series
                    .iter()
                    .map(|row| row.source.counters.samples_returned.load(Ordering::Relaxed))
                    .sum();
                assert_eq!(report.observations.samples_fetched, fetched as u64);
                assert!(
                    input
                        .series
                        .iter()
                        .all(|row| row.source.counters.peak.load(Ordering::Relaxed) == 1)
                );
                println!(
                    "{{\"nested_sort_growth\":{expression:?},\"rows\":{count},\"page_size\":{page},\"fetched\":{},\"work\":{}}}",
                    report.observations.samples_fetched, report.observations.work
                );
                observations.push((
                    report.observations.samples_fetched,
                    report.observations.work,
                ));
                input.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
    assert!(
        observations
            .chunks_exact(2)
            .all(|pair| pair[1].0 <= pair[0].0 * 8 && pair[1].1 <= pair[0].1 * 8),
        "nested sorts must avoid repeated permutation prefixes: {observations:?}"
    );
}

#[test]
fn composed_float_map_join_avoids_repeated_all_row_reads() {
    let mut observations = Vec::new();
    for (expression, expected) in [
        ("round(abs(a), .5) / on(instance) b", 1.0_f64),
        ("abs((a*1)) / on(instance) b", 1.0),
        ("abs(timestamp(+a)) / on(instance) abs(timestamp(+b))", 1.0),
        (
            "abs(label_join(a, \"instance\", \"\", \"instance\")) / on(instance) b",
            1.0,
        ),
        ("(a*100) / on(instance) b", 100.0),
        ("(100*a) / on(instance) b", 100.0),
        ("(-a) / on(instance) b", -1.0),
        ("(+a) / on(instance) b", 1.0),
        (
            "label_join(a, \"instance\", \"\", \"instance\") / on(instance) b",
            1.0,
        ),
        ("timestamp(+a) / on(instance) timestamp(+b)", 1.0),
    ] {
        for page in [1, 17, 1024] {
            for count in [8, 32] {
                let engine = Engine::default();
                let control = Control::default();
                let mut input = FixtureProvider::new(3, page, count * 2);
                input.filter_selectors = true;
                for (index, series) in input.series.iter_mut().enumerate() {
                    series.labels = vec![
                        (
                            b"__name__".to_vec(),
                            if index < count { b"a" } else { b"b" }.to_vec(),
                        ),
                        (
                            b"instance".to_vec(),
                            (index % count).to_string().into_bytes(),
                        ),
                    ];
                    series.source.counters = Default::default();
                    series.source.sample = |index| crate::testing::samples::Sample {
                        time_ms: (index as i64 + 1) * 1000,
                        start_time_ms: 0,
                        value: crate::testing::samples::SampleValue::Float(1.0),
                    };
                }
                input.series.reverse();
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let report = query.collect_reported(
                    &input,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                let mut identities: Vec<_> = (0..count).map(|i| i.to_string()).collect();
                identities.sort();
                assert_eq!(result.series.len(), count);
                for (row, identity) in result.series.iter().zip(&identities) {
                    assert_eq!(row.labels.0.len(), 1);
                    assert_eq!(&*row.labels.0[0].name, b"instance");
                    assert_eq!(&*row.labels.0[0].value, identity.as_bytes());
                    assert_eq!(row.points.len(), 3);
                    for (index, point) in row.points.iter().enumerate() {
                        assert_eq!(point.time_ms, (index as i64 + 1) * 1000);
                        let OwnedValue::Float(value) = point.value else {
                            panic!("numeric join");
                        };
                        assert_eq!(value.to_bits(), expected.to_bits());
                    }
                }
                assert_eq!(report.observations.output_samples, 3 * count as u64);
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    6 * count as u64
                );
                let fetched: usize = input
                    .series
                    .iter()
                    .map(|row| row.source.counters.samples_returned.load(Ordering::Relaxed))
                    .sum();
                assert_eq!(report.observations.samples_fetched, fetched as u64);
                assert!(
                    input
                        .series
                        .iter()
                        .all(|row| row.source.counters.peak.load(Ordering::Relaxed) == 1)
                );
                println!(
                    "{{\"composed_float_map_growth\":{expression:?},\"rows\":{count},\"page_size\":{page},\"fetched\":{},\"work\":{}}}",
                    report.observations.samples_fetched, report.observations.work
                );
                observations.push((
                    report.observations.samples_fetched,
                    report.observations.work,
                ));
                input.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
    assert!(
        observations
            .chunks_exact(2)
            .all(|pair| pair[1].0 <= pair[0].0 * 6 && pair[1].1 <= pair[0].1 * 8),
        "composed joins must avoid repeated all-row reads: {observations:?}"
    );
}

#[test]
fn grouped_float_joins_keep_results_without_repeated_all_row_reads() {
    fn point<const BASE: u32, const STEP: u32>(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(
                f64::from(BASE) + index as f64 * f64::from(STEP),
            ),
        }
    }
    let mut growth = Vec::new();
    for (expression, swapped) in [
        ("a / on(job) group_left(site) b", false),
        ("b / on(job) group_right(site) a", true),
    ] {
        for page in [1, 17, 1024] {
            for count in [2, 8, 32] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(3, page, count + 1);
                provider.filter_selectors = true;
                for (index, series) in provider.series.iter_mut().enumerate() {
                    let one = index == count;
                    series.labels[0].1 = if one { b"b" } else { b"a" }.to_vec();
                    series.source.counters = Default::default();
                    series.source.sample = if one {
                        series.labels.push((b"site".to_vec(), b"north".to_vec()));
                        point::<4, 0>
                    } else if index % 2 == 0 {
                        point::<2, 1>
                    } else {
                        point::<8, 1>
                    };
                }
                provider.series.reverse();
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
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
                assert!(report.annotations.is_empty());
                let mut identities: Vec<_> = (0..count).map(|index| index.to_string()).collect();
                identities.sort();
                assert_eq!(result.series.len(), count);
                for (row, identity) in result.series.iter().zip(&identities) {
                    let labels: Vec<_> = row
                        .labels
                        .0
                        .iter()
                        .map(|label| (&*label.name, &*label.value))
                        .collect();
                    assert_eq!(
                        labels,
                        [
                            (b"instance".as_slice(), identity.as_bytes()),
                            (b"job", b"worker"),
                            (b"site", b"north")
                        ]
                    );
                    assert_eq!(row.points.len(), 3);
                    let source_index = identity.parse::<usize>().unwrap();
                    for (tick, sample) in row.points.iter().enumerate() {
                        let value = if source_index % 2 == 0 { 2.0 } else { 8.0 } + tick as f64;
                        let expected = if swapped { 4.0 / value } else { value / 4.0 };
                        assert_eq!(sample.time_ms, (tick as i64 + 1) * 1000);
                        assert_eq!(float_bits(sample), expected.to_bits());
                    }
                }
                let observed = &report.observations;
                assert_eq!(observed.output_samples, 3 * count as u64);
                let fetched: usize = provider
                    .series
                    .iter()
                    .map(|row| row.source.counters.samples_returned.load(Ordering::Relaxed))
                    .sum();
                assert_eq!(observed.samples_fetched, fetched as u64);
                assert!(
                    provider.series.iter().all(|row| row
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed)
                        == 1)
                );
                assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
                println!(
                    "grouped-growth expression={expression:?} rows={count} page={page} fetched={} work={}",
                    observed.samples_fetched, observed.work
                );
                if count != 2 {
                    growth.push((observed.samples_fetched, observed.work));
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
    assert!(
        growth
            .chunks_exact(2)
            .all(|pair| pair[1].0 <= pair[0].0 * 6 && pair[1].1 <= pair[0].1 * 8),
        "grouped joins must avoid repeated all-row reads: {growth:?}"
    );
}

fn local_grouped_operand_provider(page: usize, groups: usize) -> FixtureProvider {
    fn point<const SCALE: u32, const QUADRATIC: bool>(
        index: usize,
    ) -> crate::testing::samples::Sample {
        let tick = (index + 1) as f64;
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(
                f64::from(SCALE) * (100.0 + if QUADRATIC { tick * tick } else { tick }),
            ),
        }
    }
    let mut provider = FixtureProvider::new(5, page, groups * 4);
    provider.filter_selectors = true;
    for (position, series) in provider.series.iter_mut().enumerate() {
        let right = position >= groups * 2;
        let row = position % (groups * 2);
        let identity = if right { row / 2 } else { groups - 1 - row / 2 };
        let member = if right { 1 - row % 2 } else { row % 2 };
        series.labels = vec![
            (
                b"__name__".to_vec(),
                if right { b"n_total" } else { b"m_total" }.to_vec(),
            ),
            (b"id".to_vec(), format!("{identity:06}").into_bytes()),
            (b"job".to_vec(), b"worker".to_vec()),
            (b"member".to_vec(), member.to_string().into_bytes()),
        ];
        series.source.sample = if right {
            if member == 0 {
                point::<1, false>
            } else {
                point::<3, false>
            }
        } else if identity.is_multiple_of(2) {
            if member == 0 {
                point::<2, true>
            } else {
                point::<4, true>
            }
        } else if member == 0 {
            point::<8, true>
        } else {
            point::<16, true>
        };
        series.source.counters = Default::default();
    }
    provider
}

// Both the selector and the float rate read seconds 1..=4 for ticks 2, 3 and 4,
// or 1..=2 for a single tick. Stale markers are delivered and then excluded.
// The legacy adapter retains the unvisited suffix within the clipped final page.
fn local_group_fetches(range: bool) -> usize {
    if range { 4 } else { 2 }
}

#[test]
fn local_grouped_operands_check_complete_results_before_bounded_work() {
    let raw = "sum by(job,id)(m_total) + on(job,id) sum by(job,id)(n_total)";
    let rate = "sum by(job,id)(rate(m_total[2s])) + on(job,id) sum by(job,id)(rate(n_total[2s]))";
    let mut growth = Vec::new();
    for (expression, grouped, window) in [
        (raw.to_owned(), false, false),
        (format!("sum by(job)({raw})"), true, false),
        (rate.to_owned(), false, true),
        (format!("sum by(job)({rate})"), true, true),
    ] {
        for page in [17, 1024] {
            for groups in [2_usize, 4, 8, 16] {
                let engine = Engine::default();
                let control = Control::default();
                let provider = local_grouped_operand_provider(page, groups);
                let query = engine
                    .compile(expression.as_bytes(), options(false), &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 2000,
                        end_ms: 4000,
                        step_ms: 1000,
                    },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), if grouped { 1 } else { groups });
                for (identity, row) in result.series.iter().enumerate() {
                    let labels: Vec<_> = row
                        .labels
                        .0
                        .iter()
                        .map(|label| (&*label.name, &*label.value))
                        .collect();
                    let identity_label = format!("{identity:06}");
                    if grouped {
                        assert_eq!(labels, [(b"job".as_slice(), b"worker".as_slice())]);
                    } else {
                        assert_eq!(
                            labels,
                            [
                                (b"id".as_slice(), identity_label.as_bytes()),
                                (b"job".as_slice(), b"worker".as_slice()),
                            ]
                        );
                    }
                    let left_slope = if grouped {
                        (6 * groups.div_ceil(2) + 24 * (groups / 2)) as f64
                    } else if identity.is_multiple_of(2) {
                        6.0
                    } else {
                        24.0
                    };
                    let right_slope = 4.0 * if grouped { groups as f64 } else { 1.0 };
                    assert_eq!(row.points.len(), 3);
                    for (tick, point) in row.points.iter().enumerate() {
                        let time = (tick + 2) as f64;
                        let expected = if window {
                            left_slope * (2.0 * time - 1.0) + right_slope
                        } else {
                            left_slope * (100.0 + time * time) + right_slope * (100.0 + time)
                        };
                        assert_eq!(point.time_ms, (tick as i64 + 2) * 1000);
                        assert_eq!(float_bits(point), expected.to_bits());
                    }
                }
                assert_eq!(
                    report.observations.output_samples,
                    3 * if grouped { 1 } else { groups } as u64
                );
                let fetched: usize = provider
                    .series
                    .iter()
                    .map(|row| row.source.counters.samples_returned.load(Ordering::Relaxed))
                    .sum();
                let points = local_group_fetches(true);
                assert_eq!(
                    report.observations.samples_fetched,
                    (4 * groups * points) as u64
                );
                assert_eq!(fetched, 4 * groups * points);
                assert!(
                    provider.series.iter().all(|row| row
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed)
                        == 1)
                );
                assert_eq!(
                    report.observations.memory[MemoryKind::Workspace as usize].current,
                    0
                );
                println!(
                    "local-grouped-growth expression={expression:?} groups={groups} page={page} fetched={} work={}",
                    report.observations.samples_fetched, report.observations.work
                );
                growth.push((
                    report.observations.samples_fetched,
                    report.observations.work,
                ));
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
    assert!(
        growth
            .chunks_exact(4)
            .all(|rows| rows[3].0 <= rows[1].0 * 8 && rows[3].1 <= rows[1].1 * 8),
        "local grouped joins must avoid repeated complete operand reductions: {growth:?}"
    );
}

#[test]
fn selection_grouped_inputs_check_complete_results_before_bounded_work() {
    let mut growth = Vec::new();
    for (operator, parameter) in [
        ("topk", "2"),
        ("bottomk", "2"),
        ("limitk", "64"),
        ("limit_ratio", "1"),
    ] {
        for window in [false, true] {
            let body = if window {
                "rate(m_total[2s])"
            } else {
                "m_total"
            };
            let expression = format!("sum({operator}({parameter},sum by(job,id)({body})))");
            for page in [17, 1024] {
                for delayed in [false, true] {
                    for (mode, request) in [
                        ("instant", QueryRequest::Instant { time_ms: 2000 }),
                        (
                            "equal",
                            QueryRequest::Range {
                                start_ms: 2000,
                                end_ms: 2000,
                                step_ms: 1000,
                            },
                        ),
                        (
                            "range",
                            QueryRequest::Range {
                                start_ms: 2000,
                                end_ms: 4000,
                                step_ms: 1000,
                            },
                        ),
                    ] {
                        for groups in [2_usize, 4, 8, 16] {
                            let engine = Engine::default();
                            let control = Control::default();
                            let provider = local_grouped_operand_provider(page, groups);
                            let mut settings = options(delayed);
                            settings.parser.experimental_functions = operator.starts_with("limit");
                            let query = engine
                                .compile(expression.as_bytes(), settings, &control)
                                .unwrap();
                            let report = query.collect_reported(&provider, request, &control);
                            let result = report.result.as_ref().unwrap();
                            assert!(report.annotations.is_empty());
                            assert_eq!(result.series.len(), 1);
                            let row = &result.series[0];
                            assert!(row.labels.0.is_empty());
                            let points = if mode == "range" { 3 } else { 1 };
                            assert_eq!(row.points.len(), points);
                            let slope = match operator {
                                "topk" if groups > 2 => 48.0,
                                "bottomk" if groups > 2 => 12.0,
                                "topk" | "bottomk" => 30.0,
                                _ => 15.0 * groups as f64,
                            };
                            for (tick, point) in row.points.iter().enumerate() {
                                let time = (tick + 2) as f64;
                                let expected = slope
                                    * if window {
                                        2.0 * time - 1.0
                                    } else {
                                        100.0 + time * time
                                    };
                                assert_eq!(point.time_ms, (tick as i64 + 2) * 1000);
                                assert_eq!(float_bits(point), expected.to_bits());
                            }
                            assert_eq!(report.observations.output_samples, points as u64);
                            let fetched: usize = provider
                                .series
                                .iter()
                                .map(|row| {
                                    row.source.counters.samples_returned.load(Ordering::Relaxed)
                                })
                                .sum();
                            let points = local_group_fetches(mode == "range");
                            assert_eq!(
                                report.observations.samples_fetched,
                                (2 * groups * points) as u64
                            );
                            assert_eq!(fetched, 2 * groups * points);
                            assert!(provider.series[..groups * 2].iter().all(|row| {
                                row.source.counters.peak.load(Ordering::Relaxed) == 1
                            }));
                            assert_eq!(
                                report.observations.memory[MemoryKind::Workspace as usize].current,
                                0
                            );
                            println!(
                                "selection-group-growth operator={operator} window={window} page={page} delayed={delayed} mode={mode} groups={groups} fetched={} work={}",
                                report.observations.samples_fetched, report.observations.work
                            );
                            growth.push((
                                report.observations.samples_fetched,
                                report.observations.work,
                            ));
                            provider.assert_closed();
                            drop((report, query));
                            engine.accounting.snapshot().assert_memory_released();
                        }
                    }
                }
            }
        }
    }
    assert!(
        growth
            .chunks_exact(4)
            .all(|rows| rows[3].0 <= rows[1].0 * 8 && rows[3].1 <= rows[1].1 * 8),
        "selection grouped inputs must avoid repeated complete reductions: {growth:?}"
    );
}

#[test]
fn quantile_grouped_inputs_check_complete_results_before_bounded_work() {
    let mut growth = Vec::new();
    for window in [false, true] {
        let body = if window {
            "rate(m_total[2s])"
        } else {
            "m_total"
        };
        let expression = format!("quantile(.5,sum by(job,id)({body}))");
        for page in [17, 1024] {
            for delayed in [false, true] {
                for (mode, request) in [
                    ("instant", QueryRequest::Instant { time_ms: 2000 }),
                    (
                        "equal",
                        QueryRequest::Range {
                            start_ms: 2000,
                            end_ms: 2000,
                            step_ms: 1000,
                        },
                    ),
                    (
                        "range",
                        QueryRequest::Range {
                            start_ms: 2000,
                            end_ms: 4000,
                            step_ms: 1000,
                        },
                    ),
                ] {
                    for groups in [2_usize, 4, 8, 16] {
                        let engine = Engine::default();
                        let control = Control::default();
                        let provider = local_grouped_operand_provider(page, groups);
                        let query = engine
                            .compile(expression.as_bytes(), options(delayed), &control)
                            .unwrap();
                        let report = query.collect_reported(&provider, request, &control);
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        assert_eq!(result.series.len(), 1);
                        let row = &result.series[0];
                        assert!(row.labels.0.is_empty());
                        let points = if mode == "range" { 3 } else { 1 };
                        assert_eq!(row.points.len(), points);
                        for (tick, point) in row.points.iter().enumerate() {
                            let time = (tick + 2) as f64;
                            let expected = 15.0
                                * if window {
                                    2.0 * time - 1.0
                                } else {
                                    100.0 + time * time
                                };
                            assert_eq!(point.time_ms, (tick as i64 + 2) * 1000);
                            assert_eq!(float_bits(point), expected.to_bits());
                        }
                        assert_eq!(report.observations.output_samples, points as u64);
                        let fetched: usize = provider
                            .series
                            .iter()
                            .map(|row| row.source.counters.samples_returned.load(Ordering::Relaxed))
                            .sum();
                        let points = local_group_fetches(mode == "range");
                        assert_eq!(
                            report.observations.samples_fetched,
                            (2 * groups * points) as u64
                        );
                        assert_eq!(fetched, 2 * groups * points);
                        assert!(
                            provider.series.iter().all(|row| {
                                row.source.counters.peak.load(Ordering::Relaxed) <= 1
                            })
                        );
                        assert_eq!(
                            report.observations.memory[MemoryKind::Workspace as usize].current,
                            0
                        );
                        println!(
                            "quantile-group-growth window={window} page={page} delayed={delayed} mode={mode} groups={groups} fetched={} work={}",
                            report.observations.samples_fetched, report.observations.work
                        );
                        growth.push((
                            report.observations.samples_fetched,
                            report.observations.work,
                        ));
                        provider.assert_closed();
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
    assert!(
        growth
            .chunks_exact(4)
            .all(|rows| rows[3].0 <= rows[1].0 * 8 && rows[3].1 <= rows[1].1 * 8),
        "quantile grouped inputs must avoid repeated complete reductions: {growth:?}"
    );
}

fn grouped_input_failure_checks(expression: &str) {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let mut settings = options(delayed);
            settings.parser.experimental_functions = expression.starts_with("limit");
            let query = engine
                .compile(expression.as_bytes(), settings, &Control::default())
                .unwrap();
            for cancel in [false, true] {
                let provider = local_grouped_operand_provider(page, 4);
                let control = Control::default();
                let mut sink = RecordingSink {
                    fail_after: (!cancel).then_some(1),
                    cancel: cancel.then(|| control.cancellation.clone()),
                    ..RecordingSink::default()
                };
                let report = query.execute_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 2000,
                        end_ms: 4000,
                        step_ms: 1000,
                    },
                    &control,
                    &mut sink,
                );
                if cancel {
                    assert!(matches!(
                        &report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                            Interrupted::Cancelled
                        )))
                    ));
                } else {
                    assert!(matches!(&report.result, Err(ExecutionError::Sink(bytes))
                        if &**bytes == b"sink failure"));
                    report.assert_retained_callback_error_memory();
                }
                assert!(sink.begun && sink.aborted && !sink.committed);
                provider.assert_closed();
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn quantile_grouped_inputs_keep_cold_selected_and_next_clock_failures() {
    grouped_input_failure_checks("quantile(.5,sum by(job,id)(m_total))");
}

#[test]
fn selection_grouped_inputs_keep_cold_selected_and_next_clock_failures() {
    for (operator, parameter) in [
        ("topk", "2"),
        ("bottomk", "2"),
        ("limitk", "2"),
        ("limit_ratio", "1"),
    ] {
        grouped_input_failure_checks(&format!("{operator}({parameter},sum by(job,id)(m_total))"));
    }
}

#[test]
fn completed_single_group_join_values_keep_results_and_read_growth() {
    check_completed_single_group_ratio_results(false, None);
}

#[test]
fn completed_scalar_group_values_keep_results_and_read_growth() {
    check_completed_single_group_ratio_results(true, None);
}

#[test]
fn completed_scalar_arithmetic_values_keep_results_and_read_growth() {
    check_completed_single_group_ratio_results(true, Some(false));
    check_completed_single_group_ratio_results(true, Some(true));
}

fn check_completed_single_group_ratio_results(scalar: bool, literal_left: Option<bool>) {
    let (mut complete, mut growth) = (0, [0_u64; 2]);
    for groups in [4, 16] {
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                for reverse in [false, true] {
                    let many = if scalar {
                        "counter_total"
                    } else {
                        "sum by(instance)(counter_total)"
                    };
                    let one = if scalar {
                        "scalar(sum(counter_total))"
                    } else {
                        "sum(counter_total)"
                    };
                    let one = match literal_left {
                        Some(true) => format!("(1+{one})"),
                        Some(false) => format!("({one}+1)"),
                        None => one.to_owned(),
                    };
                    let one = one.as_str();
                    let (left, right, modifier) = if reverse {
                        (one, many, "group_right()")
                    } else {
                        (many, one, "group_left()")
                    };
                    let matching = if scalar {
                        String::new()
                    } else {
                        format!("on(){modifier}")
                    };
                    let ratio = format!("{left}/{matching} {right}");
                    for (shape, expression) in [
                        ratio.clone(),
                        format!("abs(({left})/{matching} ({right}))"),
                        format!("sum({ratio})"),
                    ]
                    .iter()
                    .enumerate()
                    {
                        for request in [
                            QueryRequest::Instant { time_ms: 2000 },
                            QueryRequest::Range {
                                start_ms: 2000,
                                end_ms: 2000,
                                step_ms: 1000,
                            },
                            QueryRequest::Range {
                                start_ms: 1000,
                                end_ms: 3000,
                                step_ms: 1000,
                            },
                        ] {
                            let engine = Engine::default();
                            let control = Control::default();
                            let provider = FixtureProvider::new(4, page, groups);
                            let query = engine
                                .compile(expression.as_bytes(), options(delayed), &control)
                                .unwrap();
                            let report = query.collect_reported(&provider, request, &control);
                            let result = report.result.as_ref().unwrap();
                            let times =
                                if matches!(request, QueryRequest::Range { start_ms: 1000, .. }) {
                                    &[1000_i64, 2000, 3000][..]
                                } else {
                                    &[2000_i64][..]
                                };
                            let rows = if shape == 2 { 1 } else { groups };
                            assert!(result.scalar.is_none() && report.annotations.is_empty());
                            assert_eq!(result.series.len(), rows);
                            assert_eq!(
                                report.observations.output_samples,
                                (rows * times.len()) as u64
                            );
                            let mut seen = vec![false; groups];
                            for row in &result.series {
                                if shape == 2 {
                                    assert!(row.labels.0.is_empty());
                                } else {
                                    assert_eq!(row.labels.0.len(), if scalar { 2 } else { 1 });
                                    assert_eq!(&*row.labels.0[0].name, b"instance");
                                    if scalar {
                                        assert_eq!(&*row.labels.0[1].name, b"job");
                                        assert_eq!(&*row.labels.0[1].value, b"worker");
                                    }
                                    let ordinal: usize =
                                        std::str::from_utf8(&row.labels.0[0].value)
                                            .unwrap()
                                            .parse()
                                            .unwrap();
                                    assert!(ordinal < groups && !seen[ordinal]);
                                    seen[ordinal] = true;
                                }
                                assert_eq!(row.points.len(), times.len());
                                for (point, &time_ms) in row.points.iter().zip(times) {
                                    assert_eq!(point.time_ms, time_ms);
                                    let OwnedValue::Float(actual) = &point.value else {
                                        panic!("expected completed float ratio");
                                    };
                                    let numerator = (time_ms / 1000) as f64;
                                    let denominator = groups as f64 * numerator
                                        + f64::from(literal_left.is_some());
                                    let value = if reverse {
                                        denominator / numerator
                                    } else {
                                        numerator / denominator
                                    } * if shape == 2 { groups as f64 } else { 1.0 };
                                    assert_eq!(actual.to_bits(), value.to_bits());
                                }
                            }
                            if shape != 2 {
                                assert!(seen.into_iter().all(|value| value));
                            }
                            let fetched = report.observations.samples_fetched;
                            assert_eq!(
                                fetched,
                                provider.series[0]
                                    .source
                                    .counters
                                    .samples_returned
                                    .load(Ordering::Relaxed) as u64
                            );
                            if shape == 0
                                && !reverse
                                && !delayed
                                && page == 1
                                && if scalar {
                                    matches!(request, QueryRequest::Range { start_ms: 1000, .. })
                                } else {
                                    matches!(request, QueryRequest::Instant { .. })
                                }
                            {
                                growth[usize::from(groups == 16)] = fetched;
                            }
                            println!(
                                "single-group-result scalar={scalar} literal_left={literal_left:?} groups={groups} page={page} delayed={delayed} reverse={reverse} shape={shape} request={request:?} fetched={fetched} work={}",
                                report.observations.work
                            );
                            provider.assert_closed();
                            drop((report, query));
                            engine.accounting.snapshot().assert_memory_released();
                            complete += 1;
                        }
                    }
                }
            }
        }
    }
    assert_eq!(complete, 216);
    println!("single-group-complete results={complete}");
    println!(
        "single-group-growth groups4={} groups16={}",
        growth[0], growth[1]
    );
    assert!(growth[0] > 0 && growth[1] > 0);
    assert!(
        growth[1] <= growth[0].saturating_mul(if scalar { 6 } else { 8 }),
        "completed singleton joins must avoid quadratic raw reads"
    );
}

#[test]
fn derived_float_kind_preserves_post_preparation_read_failures() {
    let request = QueryRequest::Range {
        start_ms: 2000,
        end_ms: 3000,
        step_ms: 1000,
    };
    let acquisitions = |input: &FixtureProvider| {
        input.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed)
    };
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let compiled = engine
                .compile(
                    b"sum_over_time((counter_total or counter_total)[2s:1s])",
                    options(delayed),
                    &control,
                )
                .unwrap();
            let input = FixtureProvider::new(3, page, 1);
            let report = compiled.collect_reported(&input, request, &control);
            let output = report.result.as_ref().unwrap();
            assert_eq!(output.series.len(), 1);
            assert_eq!(
                output.series[0]
                    .labels
                    .0
                    .iter()
                    .map(|label| (label.name.to_vec(), label.value.to_vec()))
                    .collect::<Vec<_>>(),
                [
                    (b"instance".to_vec(), b"0".to_vec()),
                    (b"job".to_vec(), b"worker".to_vec())
                ]
            );
            assert_eq!(output.series[0].points.len(), 2);
            for (point, (time, value)) in output.series[0]
                .points
                .iter()
                .zip([(2000, 3.0_f64), (3000, 5.0_f64)])
            {
                assert_eq!(point.time_ms, time);
                assert_eq!(float_bits(point), value.to_bits());
            }
            assert!(report.annotations.is_empty());
            // The two occurrences on either side of OR each need one cursor.
            // Both open before either operand delivers its first page.
            let last = 2;
            assert_eq!(acquisitions(&input), last);
            input.assert_closed();
            drop(report);

            let first_input = FixtureProvider::new(3, page, 1);
            let mut first_sink = RecordingSink {
                fail_after: Some(1),
                ..RecordingSink::default()
            };
            let report =
                compiled.execute_reported(&first_input, request, &control, &mut first_sink);
            assert!(matches!(&report.result, Err(ExecutionError::Sink(bytes))
                if &**bytes == b"sink failure"));
            let first = acquisitions(&first_input);
            assert_eq!(first, last);
            first_input.assert_closed();
            report.assert_retained_callback_error_memory();
            drop(report);

            for acquisition in 1..=last {
                let mut input = FixtureProvider::new(3, page, 1);
                input.series[0].source.fail_acquisition = Some(acquisition);
                let mut sink = RecordingSink::default();
                let report = compiled.execute_reported(&input, request, &control, &mut sink);
                assert!(matches!(&report.result, Err(ExecutionError::Evaluation(
                    EvaluationError::Storage(StorageError::Provider(bytes))))
                    if &**bytes == b"injected page failure"));
                assert!(sink.begun && sink.aborted && !sink.committed);
                assert_eq!(acquisitions(&input), last);
                // Each injection fires on its cursor's first page, before OR can emit.
                assert_eq!(sink.chunks, 0);
                assert_eq!(report.observations.output_samples, sink.chunks as u64);
                assert!(report.annotations.is_empty());
                report.assert_retained_callback_error_memory();
                input.assert_closed();
            }
            drop(compiled);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn completed_single_group_join_values_preserve_actual_read_phases() {
    check_completed_single_group_read_phases(false, None);
}

#[test]
fn completed_scalar_group_values_preserve_actual_read_phases() {
    check_completed_single_group_read_phases(true, None);
}

#[test]
fn completed_scalar_arithmetic_values_preserve_actual_read_phases() {
    check_completed_single_group_read_phases(true, Some(false));
    check_completed_single_group_read_phases(true, Some(true));
}

fn check_completed_single_group_read_phases(scalar: bool, literal_left: Option<bool>) {
    for page in [1, 17, 1024] {
        for reverse in [false, true] {
            let engine = Engine::default();
            let scalar_expression = match literal_left {
                Some(true) => "(1+scalar(sum(b)))",
                Some(false) => "(scalar(sum(b))+1)",
                None => "scalar(sum(b))",
            };
            let expression = if scalar && reverse {
                format!("{scalar_expression}/a")
            } else if scalar {
                format!("a/{scalar_expression}")
            } else if reverse {
                "sum(b)/on()group_right() a".into()
            } else {
                "a/on()group_left() sum(b)".into()
            };
            let compiled = engine
                .compile(expression.as_bytes(), options(false), &Control::default())
                .unwrap();
            let control = Control::default();
            let mut provider = float_map_join_provider(page);
            for (position, series) in provider.series.iter_mut().enumerate() {
                series.source.sample = if position < 4 {
                    |index| crate::testing::samples::Sample {
                        time_ms: (index as i64 + 1) * 1000,
                        start_time_ms: 0,
                        value: crate::testing::samples::SampleValue::Float(
                            ((index + 1) * (index + 1)) as f64,
                        ),
                    }
                } else {
                    |index| crate::testing::samples::Sample {
                        time_ms: (index as i64 + 1) * 1000,
                        start_time_ms: 0,
                        value: crate::testing::samples::SampleValue::Float((index + 1) as f64),
                    }
                };
            }

            let (answer, _) = compiled
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 2000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(answer.series.len(), 4);
            for row in &answer.series {
                assert_eq!(row.points.len(), 2);
                for (index, point) in row.points.iter().enumerate() {
                    let tick = (index + 1) as f64;
                    let denominator = 4.0 * tick + f64::from(literal_left.is_some());
                    let expected = if reverse {
                        denominator / (tick * tick)
                    } else {
                        tick * tick / denominator
                    };
                    assert_eq!(float_bits(point), expected.to_bits());
                }
            }
            drop((answer, compiled));
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn empty_group_owners_keep_productive_singleton_joins_and_later_rows() {
    fn late(index: usize) -> crate::testing::samples::Sample {
        let tick = (index + 1) as f64;
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(if index < 2 {
                f64::from_bits(0x7ff0_0000_0000_0002)
            } else {
                100.0 + tick * tick
            }),
        }
    }
    for window in [false, true] {
        let m = if window {
            "rate(m_total[2s])"
        } else {
            "m_total"
        };
        let n = if window {
            "rate(n_total[2s])"
        } else {
            "n_total"
        };
        for reverse in [false, true] {
            let expression = if reverse {
                format!("sum by(job)({n}) / on(job) group_right sum by(job,id)({m})")
            } else {
                format!("sum by(job,id)({m}) / on(job) group_left sum by(job)({n})")
            };
            let expression = format!("abs({expression})");
            for page in [1, 17, 1024] {
                for later in [false, true] {
                    let mut growth = Vec::new();
                    for groups in [2_usize, 4, 8, 16] {
                        let engine = Engine::default();
                        let control = Control::default();
                        let mut provider = local_grouped_operand_provider(page, groups);
                        if later {
                            for row in &mut provider.series[..groups * 2] {
                                row.source.sample = late;
                            }
                        }
                        let query = engine
                            .compile(expression.as_bytes(), options(false), &control)
                            .unwrap();
                        let request = QueryRequest::Range {
                            start_ms: 2000,
                            end_ms: 4000,
                            step_ms: 1000,
                        };
                        let fetched_before: usize = provider
                            .series
                            .iter()
                            .map(|row| row.source.counters.samples_returned.load(Ordering::Relaxed))
                            .sum();
                        let report = query.collect_reported(&provider, request, &control);
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        assert_eq!(result.series.len(), groups);
                        let first = if later { if window { 4 } else { 3 } } else { 2 };
                        for (identity, row) in result.series.iter().enumerate() {
                            assert_eq!(row.labels.0.len(), 2);
                            assert_eq!(&*row.labels.0[0].name, b"id");
                            assert_eq!(
                                &*row.labels.0[0].value,
                                format!("{identity:06}").as_bytes()
                            );
                            assert_eq!(
                                (&*row.labels.0[1].name, &*row.labels.0[1].value),
                                (&b"job"[..], &b"worker"[..])
                            );
                            assert_eq!(row.points.len(), 5 - first);
                            for (offset, point) in row.points.iter().enumerate() {
                                let tick = (first + offset) as f64;
                                let scale = if later {
                                    2.0
                                } else if identity.is_multiple_of(2) {
                                    6.0
                                } else {
                                    24.0
                                };
                                let left = scale
                                    * if window {
                                        2.0 * tick - 1.0
                                    } else {
                                        100.0 + tick * tick
                                    };
                                let right =
                                    4.0 * groups as f64 * if window { 1.0 } else { 100.0 + tick };
                                let expected = if reverse { right / left } else { left / right };
                                assert_eq!(point.time_ms, (first + offset) as i64 * 1000);
                                assert_eq!(float_bits(point), expected.to_bits());
                            }
                        }
                        assert_eq!(
                            report.observations.output_samples,
                            (groups * (5 - first)) as u64
                        );
                        let fetched: usize = provider
                            .series
                            .iter()
                            .map(|row| {
                                assert!(row.source.counters.peak.load(Ordering::Relaxed) <= 1);
                                row.source.counters.samples_returned.load(Ordering::Relaxed)
                            })
                            .sum();
                        let points = local_group_fetches(true);
                        // Each of the two names has two members per group.
                        assert_eq!(
                            report.observations.samples_fetched,
                            (4 * groups * points) as u64
                        );
                        assert_eq!(fetched - fetched_before, 4 * groups * points);
                        println!(
                            "empty-group-singleton window={window} reverse={reverse} page={page} later={later} groups={groups} work={} fetched={}",
                            report.observations.work, report.observations.samples_fetched
                        );
                        growth.push((
                            report.observations.work,
                            report.observations.samples_fetched,
                        ));
                        provider.assert_closed();
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                    }
                    // Excluded name and clock scopes retain the ordinary reduction path.
                    assert!(growth[3].0 <= growth[1].0 * 32 && growth[3].1 <= growth[1].1 * 32);
                }
            }
        }
    }
}

#[test]
fn empty_group_owners_keep_opposite_input_and_parameter_failures() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for expression in [
                "sum by(job,id)(m_total{missing=\"yes\"}) / on(job) group_left sum by(job)(n_total)",
                "sum by(job)(n_total) / on(job) group_right sum by(job,id)(m_total{missing=\"yes\"})",
                "topk(scalar(sum(n_total)),sum by(job,id)(m_total{missing=\"yes\"}))",
                "topk(NaN,sum by(job,id)(m_total{missing=\"yes\"}) / on(job) group_left sum by(job)(n_total))",
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = local_grouped_operand_provider(page, 4);
                provider.series[8].source.fail_acquisition = Some(1);
                let query = engine
                    .compile(expression.as_bytes(), options(delayed), &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 2000,
                        end_ms: 4000,
                        step_ms: 1000,
                    },
                    &control,
                );
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(
                    EvaluationError::Storage(StorageError::Provider(bytes))))
                    if &**bytes == b"injected page failure"),
                    "{expression}: {:?}",
                    report.result
                );
                assert!(
                    provider.series[..8].iter().all(|row| row
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed)
                        == 0)
                );
                assert_eq!(
                    provider.series[8]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    1
                );
                println!(
                    "empty-group-required expression={expression:?} page={page} delayed={delayed} target=8 acquisition=1"
                );
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn quantile_grouped_inputs_keep_parameter_errors_and_invalid_q_body_reads() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for parameter in ["scalar(n_total)", "NaN", "Inf", "-Inf"] {
                let mut provider = local_grouped_operand_provider(page, 4);
                if parameter.starts_with("scalar") {
                    for row in &mut provider.series {
                        row.source.fail_acquisition = Some(1);
                    }
                } else {
                    provider.series[7].source.fail_acquisition = Some(1);
                }
                let engine = Engine::default();
                let control = Control::default();
                let expression = format!("quantile({parameter},sum by(job,id)(m_total))");
                let query = engine
                    .compile(expression.as_bytes(), options(delayed), &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 2000 },
                    &control,
                );
                assert!(matches!(&report.result, Err(ExecutionError::Evaluation(
                    EvaluationError::Storage(StorageError::Provider(bytes))))
                    if &**bytes == b"injected page failure"));
                if parameter.starts_with("scalar") {
                    assert!(
                        provider.series[..8]
                            .iter()
                            .all(|row| { row.source.counters.opened.load(Ordering::Relaxed) == 0 })
                    );
                    assert!(
                        provider.series[8..]
                            .iter()
                            .any(|row| { row.source.counters.opened.load(Ordering::Relaxed) == 1 })
                    );
                } else {
                    assert_eq!(
                        provider.series[7]
                            .source
                            .counters
                            .opened
                            .load(Ordering::Relaxed),
                        1,
                        "invalid quantile still reads the late body member"
                    );
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn selection_grouped_inputs_keep_parameter_and_late_body_error_priority() {
    for operator in ["topk", "bottomk", "limitk", "limit_ratio"] {
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                for parameter in [
                    "scalar(n_total)",
                    "0",
                    "0.5",
                    "-0.5",
                    "NaN",
                    "Inf",
                    "-Inf",
                    "9223372036854774784",
                    "-9223372036854775808",
                ] {
                    let mut provider = local_grouped_operand_provider(page, 4);
                    let parameter_fault = parameter.starts_with("scalar");
                    if parameter_fault {
                        for row in &mut provider.series {
                            row.source.fail_acquisition = Some(1);
                        }
                    } else {
                        provider.series[7].source.fail_acquisition = Some(1);
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut settings = options(delayed);
                    settings.parser.experimental_functions = operator.starts_with("limit");
                    let expression = format!("{operator}({parameter},sum by(job,id)(m_total))");
                    let query = engine
                        .compile(expression.as_bytes(), settings, &control)
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 2000 },
                        &control,
                    );
                    assert!(matches!(&report.result, Err(ExecutionError::Evaluation(
                        EvaluationError::Storage(StorageError::Provider(bytes))))
                        if &**bytes == b"injected page failure"));
                    if parameter_fault {
                        assert!(provider.series[..8].iter().all(|row| {
                            row.source.counters.opened.load(Ordering::Relaxed) == 0
                        }));
                        assert!(provider.series[8..].iter().any(|row| {
                            row.source.counters.opened.load(Ordering::Relaxed) == 1
                        }));
                    } else {
                        assert_eq!(
                            provider.series[7]
                                .source
                                .counters
                                .opened
                                .load(Ordering::Relaxed),
                            1,
                            "{operator}({parameter}) must prepare the late body member"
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

#[test]
fn selection_grouped_inputs_keep_nested_parameter_clock_and_error_order() {
    for (operator, parameter, winners) in [
        ("topk", "2", 2),
        ("bottomk", "2", 2),
        ("limitk", "2", 2),
        ("limit_ratio", "1", 4),
    ] {
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                for (points, request) in [
                    (1, QueryRequest::Instant { time_ms: 2000 }),
                    (
                        1,
                        QueryRequest::Range {
                            start_ms: 2000,
                            end_ms: 2000,
                            step_ms: 1000,
                        },
                    ),
                    (
                        3,
                        QueryRequest::Range {
                            start_ms: 2000,
                            end_ms: 4000,
                            step_ms: 1000,
                        },
                    ),
                ] {
                    for fault in [false, true] {
                        let engine = Engine::default();
                        let control = Control::default();
                        let mut provider = local_grouped_operand_provider(page, 4);
                        if fault {
                            provider.series[7].source.fail_acquisition = Some(1);
                            for row in &mut provider.series[8..] {
                                row.source.fail_acquisition = Some(1);
                            }
                        }
                        let expression = format!(
                            "sum(topk(scalar(count({operator}({parameter},sum by(job,id)(m_total)))),sum by(job,id)(n_total)))"
                        );
                        let mut settings = options(delayed);
                        settings.parser.experimental_functions = operator.starts_with("limit");
                        let query = engine
                            .compile(expression.as_bytes(), settings, &control)
                            .unwrap();
                        let report = query.collect_reported(&provider, request, &control);
                        if fault {
                            assert!(matches!(&report.result, Err(ExecutionError::Evaluation(
                                EvaluationError::Storage(StorageError::Provider(bytes))))
                                if &**bytes == b"injected page failure"));
                            assert_eq!(
                                provider.series[7]
                                    .source
                                    .counters
                                    .opened
                                    .load(Ordering::Relaxed),
                                1
                            );
                            assert!(provider.series[8..].iter().all(|row| {
                                row.source.counters.opened.load(Ordering::Relaxed) == 0
                            }));
                        } else {
                            let result = report.result.as_ref().unwrap();
                            assert!(report.annotations.is_empty());
                            assert_eq!(result.series.len(), 1);
                            let row = &result.series[0];
                            assert!(row.labels.0.is_empty());
                            assert_eq!(row.points.len(), points);
                            for (tick, point) in row.points.iter().enumerate() {
                                let expected = (winners * 4) as f64 * (102.0 + tick as f64);
                                assert_eq!(point.time_ms, (tick as i64 + 2) * 1000);
                                assert_eq!(float_bits(point), expected.to_bits());
                            }
                            assert_eq!(report.observations.output_samples, points as u64);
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

fn ordered_binary_provider(page: usize, count: usize) -> FixtureProvider {
    fn point<const SCALE: u32>(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(
                (index + 1) as f64 * f64::from(SCALE),
            ),
        }
    }
    let mut provider = FixtureProvider::new(3, page, count * 2);
    provider.filter_selectors = true;
    for (position, series) in provider.series.iter_mut().enumerate() {
        let right = position >= count;
        let identity = count - 1 - position % count;
        series.labels = vec![
            (
                b"__name__".to_vec(),
                if right { b"n" } else { b"m" }.to_vec(),
            ),
            (b"id".to_vec(), format!("{identity:06}").into_bytes()),
            (b"job".to_vec(), b"worker".to_vec()),
        ];
        series.source.sample = if right {
            point::<4>
        } else if identity.is_multiple_of(2) {
            point::<2>
        } else {
            point::<8>
        };
        series.source.counters = Default::default();
    }
    provider
}

fn grouped_subquery_provider(page: usize, groups: usize) -> FixtureProvider {
    let mut provider = ordered_binary_provider(page, groups);
    for (position, series) in provider.series.iter_mut().enumerate() {
        series.labels[0].1 = b"m_total".to_vec();
        series.labels.push((
            b"member".to_vec(),
            (position / groups).to_string().into_bytes(),
        ));
        series.source.count = 16;
    }
    provider
}

fn grouped_ratio_provider(page: usize, groups: usize) -> FixtureProvider {
    let mut provider = local_grouped_operand_provider(page, groups);
    for series in &mut provider.series {
        series.source.count = 16;
    }
    provider
}

fn grouped_histogram_provider(page: usize, groups: usize) -> FixtureProvider {
    fn point<const BUCKET: bool, const SCALE: u32>(
        index: usize,
    ) -> crate::testing::samples::Sample {
        let tick = index + 1;
        let value = if BUCKET {
            tick.min(8) * 70 + tick.saturating_sub(8) * 40
        } else {
            tick * 100
        };
        crate::testing::samples::Sample {
            time_ms: tick as i64 * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(value as f64 * f64::from(SCALE)),
        }
    }
    let mut provider = FixtureProvider::new(16, page, groups * 4);
    provider.filter_selectors = true;
    for (position, series) in provider.series.iter_mut().enumerate() {
        let bucket = position % 4 < 2;
        let member = position % 2;
        series.labels = vec![
            (b"__name__".to_vec(), b"duration_bucket".to_vec()),
            (
                b"id".to_vec(),
                format!("{:06}", groups - 1 - position / 4).into_bytes(),
            ),
            (
                b"le".to_vec(),
                if bucket {
                    b"1".as_slice()
                } else {
                    b"+Inf".as_slice()
                }
                .to_vec(),
            ),
            (b"member".to_vec(), member.to_string().into_bytes()),
        ];
        series.source.sample = match (bucket, member) {
            (true, 0) => point::<true, 1>,
            (true, _) => point::<true, 3>,
            (false, 0) => point::<false, 1>,
            (false, _) => point::<false, 3>,
        };
        series.source.counters = Default::default();
    }
    provider
}

fn grouped_map_test_expression(expression: String, wrapper: Option<&str>) -> String {
    let Some(wrapper) = wrapper else {
        return expression;
    };
    let child = expression
        .strip_prefix("max_over_time((")
        .unwrap()
        .strip_suffix(")[4s:1s])")
        .unwrap();
    let child = wrapper.replace("{child}", child);
    format!("max_over_time(({child})[4s:1s])")
}

#[test]
fn grouped_arithmetic_clocks_failures() {
    grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
        "sum",
        false,
        Some("({child}) * 100"),
    );
    grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
        "sum",
        false,
        Some("({child}) * 100"),
    );
}

#[test]
fn grouped_arithmetic_clocks_completion() {
    grouped_subquery_clocks_do_not_credit_truncated_endpoints_case(
        "sum",
        false,
        Some("({child}) * 100"),
    );
    grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
        "sum",
        false,
        Some("({child}) * 100"),
        true,
    );
}

#[test]
fn grouped_unary_float_clocks_failures() {
    for wrapper in ["-round({child},1)", "+(clamp_min(({child}),10))"] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(wrapper),
        );
    }
}

#[test]
fn grouped_unary_float_clocks_completion() {
    for wrapper in ["-round({child},1)", "+(clamp_min(({child}),10))"] {
        grouped_subquery_clocks_do_not_credit_truncated_endpoints_case("sum", false, Some(wrapper));
    }
}

#[test]
fn delayed_group_clocks_completion() {
    for aggregate in ["sum", "avg"] {
        for (cancel, fault) in [(false, false), (true, false), (false, true)] {
            grouped_clocks_completion_case_with_delayed(
                aggregate, true, None, false, cancel, fault, true,
            );
        }
    }
}

#[test]
fn delayed_group_clocks_required_delivery_failures() {
    for aggregate in ["sum", "avg"] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
            aggregate, true, None, true,
        );
    }
    for body in [
        "sum by(id)(m_total)",
        "avg without(member,__type__,__unit__)(m_total)",
    ] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
            "sum",
            true,
            Some(body),
            true,
        );
    }
}

#[test]
fn grouped_selector_clocks_results() {
    grouped_selector_clocks_results_case(false);
}

#[test]
fn nested_grouped_clocks_unequal_members() {
    fn point(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::Float((index + 1) as f64);
        sample
    }
    for page in [1, 17, 1024] {
        for groups in [4, 16] {
            for leaf in ["m_total", "rate(m_total[3s])"] {
                let engine = Engine::default();
                let control = Control::default();
                let expression =
                    format!("max_over_time((sum by(id)(sum by(id,member)({leaf})))[8s:1s])");
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let mut provider = FixtureProvider::new(16, page, groups * 3);
                provider.filter_selectors = true;
                for (position, series) in provider.series.iter_mut().enumerate() {
                    series.source.sample = point;
                    series.labels = vec![
                        (b"__name__".to_vec(), b"m_total".to_vec()),
                        (b"id".to_vec(), format!("{:06}", position / 3).into_bytes()),
                        (
                            b"member".to_vec(),
                            if position % 3 == 0 { b"a" } else { b"b" }.to_vec(),
                        ),
                        (b"replica".to_vec(), (position % 3).to_string().into_bytes()),
                    ];
                }
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 16000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), groups);
                for (identity, row) in result.series.iter().enumerate() {
                    assert_eq!(row.labels.0.len(), 1);
                    assert_eq!(&*row.labels.0[0].name, b"id");
                    assert_eq!(&*row.labels.0[0].value, format!("{identity:06}").as_bytes());
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 16000);
                    let expected: f64 = if leaf == "m_total" { 48.0 } else { 3.0 };
                    assert_eq!(float_bits(&row.points[0]), expected.to_bits());
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn projected_grouped_clocks_results() {
    for page in [1, 17, 1024] {
        for count in [4, 16] {
            for (leaf, scale) in [("m_total", 16.0), ("rate(m_total[3s])", 1.0)] {
                for call in [
                    "label_join({group},\"service\",\"\",\"id\")",
                    "label_replace({group},\"service\",\"$1\",\"id\",\"(.*)\")",
                ] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let body = call.replace("{group}", &format!("sum by(id)({leaf})"));
                    let expression = format!("max_over_time(({body})[8s:1s])");
                    let query = engine
                        .compile(expression.as_bytes(), EngineOptions::default(), &control)
                        .unwrap();
                    let provider = grouped_subquery_provider(page, count);
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 16000 },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(result.series.len(), count);
                    let mut rows = result.series.iter().collect::<Vec<_>>();
                    rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                    for (identity, row) in rows.into_iter().enumerate() {
                        let id = format!("{identity:06}");
                        assert_eq!(
                            row.labels
                                .0
                                .iter()
                                .map(|v| (&*v.name, &*v.value))
                                .collect::<Vec<_>>(),
                            vec![
                                (b"id".as_slice(), id.as_bytes()),
                                (b"service".as_slice(), id.as_bytes())
                            ]
                        );
                        assert_eq!(row.points.len(), 1);
                        assert_eq!(row.points[0].time_ms, 16000);
                        let expected: f64 = scale
                            * if identity.is_multiple_of(2) {
                                6.0
                            } else {
                                12.0
                            };
                        assert_eq!(float_bits(&row.points[0]), expected.to_bits());
                    }
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn nested_grouped_clocks_results() {
    grouped_selector_clocks_results_case(true);
}

fn grouped_selector_clocks_results_case(nested: bool) {
    for aggregate in [
        "sum", "avg", "count", "group", "min", "max", "stdvar", "stddev",
    ] {
        for page in [1, 17, 1024] {
            for count in [4, 16] {
                let engine = Engine::default();
                let control = Control::default();
                let child = if nested {
                    "max by(id,member)(m_total)"
                } else {
                    "m_total"
                };
                let expression = format!("max_over_time(({aggregate} by(id)({child}))[8s:1s])");
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let provider = grouped_subquery_provider(page, count);
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 16000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), count);
                let mut rows = result.series.iter().collect::<Vec<_>>();
                rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                for (identity, row) in rows.into_iter().enumerate() {
                    assert_eq!(row.labels.0.len(), 1);
                    assert_eq!(&*row.labels.0[0].name, b"id");
                    assert_eq!(&*row.labels.0[0].value, format!("{identity:06}").as_bytes());
                    let even = identity.is_multiple_of(2);
                    let value: f64 = match aggregate {
                        "sum" => {
                            if even {
                                96.0
                            } else {
                                192.0
                            }
                        }
                        "avg" => {
                            if even {
                                48.0
                            } else {
                                96.0
                            }
                        }
                        "count" => 2.0,
                        "group" => 1.0,
                        "min" => {
                            if even {
                                32.0
                            } else {
                                64.0
                            }
                        }
                        "max" => {
                            if even {
                                64.0
                            } else {
                                128.0
                            }
                        }
                        "stdvar" => {
                            if even {
                                256.0
                            } else {
                                1024.0
                            }
                        }
                        "stddev" => {
                            if even {
                                16.0
                            } else {
                                32.0
                            }
                        }
                        _ => unreachable!(),
                    };
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 16000);
                    assert_eq!(float_bits(&row.points[0]), value.to_bits());
                }
                assert_eq!(report.observations.output_samples, count as u64);
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    (8 * count) as u64
                );
                if count == 16 && page == 17 {
                    assert!(report.observations.samples_fetched < 100_000);
                }
                assert!(
                    provider.series.iter().all(|series| series
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed)
                        == 1)
                );
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn grouped_selector_clocks_failures() {
    for body in ["sum by(id)(m_total)", "avg without(member)(m_total)"] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(body),
        );
    }
}

#[test]
fn grouped_selector_clocks_completion() {
    for body in ["sum by(id)(m_total)", "avg without(member)(m_total)"] {
        grouped_subquery_clocks_do_not_credit_truncated_endpoints_case("sum", false, Some(body));
    }
}

#[test]
fn value_mapped_grouped_clocks_failures() {
    for wrapper in ["round({child},1)", "-({child})"] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(wrapper),
        );
        grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(wrapper),
        );
    }
}

#[test]
fn value_mapped_grouped_clocks_completion() {
    for wrapper in ["round({child},1)", "+({child})", "-({child})"] {
        grouped_subquery_clocks_do_not_credit_truncated_endpoints_case("sum", false, Some(wrapper));
    }
    for (wrapper, pair_finishes) in [
        ("round({child},1)", false),
        ("round(({child}),1)", false),
        ("+({child})", true),
        ("-({child})", true),
    ] {
        grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
            "sum",
            false,
            Some(wrapper),
            pair_finishes,
        );
    }
}

#[test]
fn value_mapped_grouped_clocks_filtering() {
    for page in [1, 17, 1024] {
        for ratio in [false, true] {
            for (template, empty) in [
                ("clamp({child},10,2)", true),
                ("clamp({child},NaN,100)", false),
                ("-clamp({child},10,2)", true),
                ("+(clamp(({child}),NaN,100))", false),
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let group = "sum by(id)(rate(m_total[3s]))";
                let child = if ratio {
                    format!("{group}/sum by(id)(rate(n_total[3s]))")
                } else {
                    group.to_owned()
                };
                let body = template.replace("{child}", &child);
                let expression = format!("last_over_time(({body})[8s:1s])");
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let provider = if ratio {
                    grouped_ratio_provider(page, 4)
                } else {
                    grouped_subquery_provider(page, 4)
                };
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 16000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), if empty { 0 } else { 4 });
                for row in &result.series {
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 16000);
                    assert!(f64::from_bits(float_bits(&row.points[0])).is_nan());
                }
                provider.assert_closed();
                drop(report);
                // An empty result does not bypass errors while preparing the vector argument.
                if empty {
                    let mut provider = if ratio {
                        grouped_ratio_provider(page, 4)
                    } else {
                        grouped_subquery_provider(page, 4)
                    };
                    provider.series[0].source.fail_acquisition = Some(1);
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 16000 },
                        &control,
                    );
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                    );
                    report.assert_retained_callback_error_memory();
                    provider.assert_closed();
                }
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn value_mapped_grouped_clocks_results() {
    // Pinned Go final-value results for direct 6/12 and quadratic-ratio 45/180.
    let cases: &[(&str, [u64; 4])] = &[
        (
            "abs({child})",
            [
                0x4018000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4066800000000000,
            ],
        ),
        (
            "round({child})",
            [
                0x4018000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4066800000000000,
            ],
        ),
        (
            "round({child},100)",
            [
                0x0000000000000000,
                0x0000000000000000,
                0x0000000000000000,
                0x4069000000000000,
            ],
        ),
        (
            "round(({child}),100)",
            [
                0x0000000000000000,
                0x0000000000000000,
                0x0000000000000000,
                0x4069000000000000,
            ],
        ),
        (
            "clamp_min({child},10)",
            [
                0x4024000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4066800000000000,
            ],
        ),
        (
            "clamp_max({child},100)",
            [
                0x4018000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4059000000000000,
            ],
        ),
        (
            "clamp({child},2,100)",
            [
                0x4018000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4059000000000000,
            ],
        ),
        (
            "year({child})",
            [
                0x409ec80000000000,
                0x409ec80000000000,
                0x409ec80000000000,
                0x409ec80000000000,
            ],
        ),
        (
            "sgn({child})",
            [
                0x3ff0000000000000,
                0x3ff0000000000000,
                0x3ff0000000000000,
                0x3ff0000000000000,
            ],
        ),
        (
            "+({child})",
            [
                0x4018000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4066800000000000,
            ],
        ),
        (
            "-({child})",
            [
                0xc018000000000000,
                0xc028000000000000,
                0xc046800000000000,
                0xc066800000000000,
            ],
        ),
    ];
    for page in [1, 17, 1024] {
        for count in [4, 16] {
            for ratio in [false, true] {
                for &(template, expected) in cases {
                    let engine = Engine::default();
                    let control = Control::default();
                    let group = "sum by(id)(rate(m_total[3s]))";
                    let child = if ratio {
                        format!("{group}/sum by(id)(rate(n_total[3s]))")
                    } else {
                        group.to_owned()
                    };
                    let body = template.replace("{child}", &child);
                    let expression = format!("last_over_time(({body})[8s:1s])");
                    let query = engine
                        .compile(expression.as_bytes(), EngineOptions::default(), &control)
                        .unwrap();
                    let provider = if ratio {
                        grouped_ratio_provider(page, count)
                    } else {
                        grouped_subquery_provider(page, count)
                    };
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 16000 },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(result.series.len(), count);
                    let mut rows = result.series.iter().collect::<Vec<_>>();
                    rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                    for (identity, row) in rows.into_iter().enumerate() {
                        let id = format!("{identity:06}");
                        assert_eq!(
                            row.labels
                                .0
                                .iter()
                                .map(|label| (&*label.name, &*label.value))
                                .collect::<Vec<_>>(),
                            [(b"id".as_slice(), id.as_bytes())]
                        );
                        assert_eq!(row.points.len(), 1);
                        assert_eq!(row.points[0].time_ms, 16000);
                        assert_eq!(
                            float_bits(&row.points[0]),
                            expected[usize::from(ratio) * 2 + identity % 2],
                            "{expression}"
                        );
                    }
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        (count * 8) as u64
                    );
                    assert_eq!(report.observations.output_samples, count as u64);
                    assert_eq!(
                        report.observations.memory[MemoryKind::Workspace as usize].current,
                        0
                    );
                    assert!(
                        provider.series.iter().all(|series| series
                            .source
                            .counters
                            .peak
                            .load(Ordering::Relaxed)
                            == 1)
                    );
                    if !ratio && count == 16 && page == 17 {
                        assert!(
                            report.observations.samples_fetched < 100_000,
                            "{expression}: {}",
                            report.observations.samples_fetched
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

#[test]
fn grouped_arithmetic_clocks_results() {
    // Pinned Go final-value results for direct 6/12 and quadratic-ratio 45/180.
    let cases: &[(&str, bool, [u64; 4])] = &[
        (
            "+",
            true,
            [
                0x4020000000000000,
                0x402c000000000000,
                0x4047800000000000,
                0x4066c00000000000,
            ],
        ),
        (
            "+",
            false,
            [
                0x4020000000000000,
                0x402c000000000000,
                0x4047800000000000,
                0x4066c00000000000,
            ],
        ),
        (
            "-",
            true,
            [
                0xc010000000000000,
                0xc024000000000000,
                0xc045800000000000,
                0xc066400000000000,
            ],
        ),
        (
            "-",
            false,
            [
                0x4010000000000000,
                0x4024000000000000,
                0x4045800000000000,
                0x4066400000000000,
            ],
        ),
        (
            "*",
            true,
            [
                0x4028000000000000,
                0x4038000000000000,
                0x4056800000000000,
                0x4076800000000000,
            ],
        ),
        (
            "*",
            false,
            [
                0x4028000000000000,
                0x4038000000000000,
                0x4056800000000000,
                0x4076800000000000,
            ],
        ),
        (
            "/",
            true,
            [
                0x3fd5555555555555,
                0x3fc5555555555555,
                0x3fa6c16c16c16c17,
                0x3f86c16c16c16c17,
            ],
        ),
        (
            "/",
            false,
            [
                0x4008000000000000,
                0x4018000000000000,
                0x4036800000000000,
                0x4056800000000000,
            ],
        ),
        (
            "%",
            true,
            [
                0x4000000000000000,
                0x4000000000000000,
                0x4000000000000000,
                0x4000000000000000,
            ],
        ),
        (
            "%",
            false,
            [
                0x0000000000000000,
                0x0000000000000000,
                0x3ff0000000000000,
                0x0000000000000000,
            ],
        ),
        (
            "^",
            true,
            [
                0x4050000000000000,
                0x40b0000000000000,
                0x42c0000000000000,
                0x4b30000000000000,
            ],
        ),
        (
            "^",
            false,
            [
                0x4042000000000000,
                0x4062000000000000,
                0x409fa40000000000,
                0x40dfa40000000000,
            ],
        ),
        (
            "atan2",
            true,
            [
                0x3fd4978fa3269ee1,
                0x3fc52397843c9add,
                0x3fa6bd9751dc4e01,
                0x3f86c12eb904e9c8,
            ],
        ),
        (
            "atan2",
            false,
            [
                0x3ff3fc176b7a8560,
                0x3ff67d8863bc99bc,
                0x3ff86c0e99b54aa8,
                0x3ff8f478f6d22344,
            ],
        ),
    ];
    for page in [1, 17, 1024] {
        for count in [4, 16] {
            for ratio in [false, true] {
                for &(operator, scalar_left, expected) in cases {
                    let engine = Engine::default();
                    let control = Control::default();
                    let group = "sum by(id)(rate(m_total[3s]))";
                    let child = if ratio {
                        format!("{group}/sum by(id)(rate(n_total[3s]))")
                    } else {
                        group.to_owned()
                    };
                    let body = if scalar_left {
                        format!("2 {operator} ({child})")
                    } else {
                        format!("({child}) {operator} 2")
                    };
                    let expression = format!("last_over_time(({body})[8s:1s])");
                    let query = engine
                        .compile(expression.as_bytes(), EngineOptions::default(), &control)
                        .unwrap();
                    let provider = if ratio {
                        grouped_ratio_provider(page, count)
                    } else {
                        grouped_subquery_provider(page, count)
                    };
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 16000 },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(result.series.len(), count);
                    let mut rows = result.series.iter().collect::<Vec<_>>();
                    rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                    for (identity, row) in rows.into_iter().enumerate() {
                        let id = format!("{identity:06}");
                        assert_eq!(
                            row.labels
                                .0
                                .iter()
                                .map(|label| (&*label.name, &*label.value))
                                .collect::<Vec<_>>(),
                            [(b"id".as_slice(), id.as_bytes())]
                        );
                        assert_eq!(row.points.len(), 1);
                        assert_eq!(row.points[0].time_ms, 16000);
                        assert_eq!(
                            float_bits(&row.points[0]),
                            expected[usize::from(ratio) * 2 + identity % 2],
                            "{expression}"
                        );
                    }
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        (count * 8) as u64
                    );
                    assert_eq!(report.observations.output_samples, count as u64);
                    assert_eq!(
                        report.observations.memory[MemoryKind::Workspace as usize].current,
                        0
                    );
                    assert!(
                        provider.series.iter().all(|series| series
                            .source
                            .counters
                            .peak
                            .load(Ordering::Relaxed)
                            == 1)
                    );
                    if count == 16 && page == 17 {
                        assert!(
                            report.observations.samples_fetched
                                < if ratio { 200_000 } else { 100_000 },
                            "{expression}: {}",
                            report.observations.samples_fetched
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

#[test]
fn grouped_arithmetic_clocks_nonfinite_samples_remain_present() {
    for page in [1, 17, 1024] {
        for ratio in [false, true] {
            for (operator, scalar_left, expected) in [
                ("/", false, f64::INFINITY),
                ("%", false, f64::NAN),
                ("*", false, 0.0),
                ("/", true, 0.0),
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let group = "sum by(id)(rate(m_total[3s]))";
                let child = if ratio {
                    format!("{group}/sum by(id)(rate(n_total[3s]))")
                } else {
                    group.to_owned()
                };
                let body = if scalar_left {
                    format!("0 {operator} ({child})")
                } else {
                    format!("({child}) {operator} 0")
                };
                let expression = format!("last_over_time(({body})[8s:1s])");
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let provider = if ratio {
                    grouped_ratio_provider(page, 4)
                } else {
                    grouped_subquery_provider(page, 4)
                };
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 16000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), 4);
                for row in &result.series {
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 16000);
                    let value = f64::from_bits(float_bits(&row.points[0]));
                    if expected.is_nan() {
                        assert!(value.is_nan());
                    } else {
                        assert_eq!(value.to_bits(), expected.to_bits());
                    }
                }
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    32
                );
                assert_eq!(report.observations.output_samples, 4);
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn grouped_comparison_clocks_failures() {
    grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
        "sum",
        false,
        Some("({child}) > bool 0"),
    );
    grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
        "sum",
        false,
        Some("({child}) > bool 0"),
    );
}

#[test]
fn grouped_comparison_clocks_completion() {
    grouped_subquery_clocks_do_not_credit_truncated_endpoints_case(
        "sum",
        false,
        Some("({child}) > bool 0"),
    );
    grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
        "sum",
        false,
        Some("({child}) > bool 0"),
        true,
    );
}

#[test]
fn grouped_comparison_clocks_results() {
    for page in [1, 17, 1024] {
        for count in [4, 16] {
            for ratio in [false, true] {
                for boolean in [false, true] {
                    for scalar_left in [false, true] {
                        let engine = Engine::default();
                        let control = Control::default();
                        let group = "sum by(id)(rate(m_total[3s]))";
                        let child = if ratio {
                            format!("{group}/sum by(id)(rate(n_total[3s]))")
                        } else {
                            group.to_string()
                        };
                        let threshold = if ratio { 100 } else { 9 };
                        let modifier = if boolean { " bool" } else { "" };
                        let comparison = if scalar_left {
                            format!("{threshold} <{modifier} ({child})")
                        } else {
                            format!("({child}) >{modifier} {threshold}")
                        };
                        let function = if boolean {
                            "sum_over_time"
                        } else {
                            "count_over_time"
                        };
                        let expression = format!("{function}(({comparison})[8s:1s])");
                        let query = engine
                            .compile(expression.as_bytes(), EngineOptions::default(), &control)
                            .unwrap();
                        let provider = if ratio {
                            grouped_ratio_provider(page, count)
                        } else {
                            grouped_subquery_provider(page, count)
                        };
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Instant { time_ms: 16000 },
                            &control,
                        );
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        assert_eq!(result.series.len(), if boolean { count } else { count / 2 });
                        let mut rows = result.series.iter().collect::<Vec<_>>();
                        rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                        for (position, row) in rows.into_iter().enumerate() {
                            let identity = if boolean { position } else { 2 * position + 1 };
                            let id = format!("{identity:06}");
                            assert_eq!(
                                row.labels
                                    .0
                                    .iter()
                                    .map(|label| (&*label.name, &*label.value))
                                    .collect::<Vec<_>>(),
                                [(b"id".as_slice(), id.as_bytes())]
                            );
                            assert_eq!(row.points.len(), 1);
                            assert_eq!(row.points[0].time_ms, 16000);
                            let value: f64 = if identity.is_multiple_of(2) {
                                0.0
                            } else if ratio {
                                7.0
                            } else {
                                8.0
                            };
                            assert_eq!(float_bits(&row.points[0]), value.to_bits(), "{expression}");
                        }
                        let expected_samples = if boolean {
                            count * 8
                        } else {
                            count / 2 * if ratio { 7 } else { 8 }
                        };
                        assert_eq!(
                            report
                                .observations
                                .statistics
                                .samples
                                .total_queryable_samples,
                            expected_samples as u64
                        );
                        assert_eq!(
                            report.observations.output_samples,
                            result.series.len() as u64
                        );
                        assert_eq!(
                            report.observations.memory[MemoryKind::Workspace as usize].current,
                            0
                        );
                        assert!(
                            provider.series.iter().all(|series| series
                                .source
                                .counters
                                .peak
                                .load(Ordering::Relaxed)
                                == 1)
                        );
                        if boolean && count == 16 && page == 17 {
                            assert!(
                                report.observations.samples_fetched
                                    < if ratio { 200_000 } else { 100_000 },
                                "{expression}: {}",
                                report.observations.samples_fetched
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

fn grouped_clock_rates(full_matrix: bool) -> &'static [(&'static str, f64)] {
    if full_matrix {
        &[("rate", 1.0), ("increase", 3.0), ("delta", 3.0)]
    } else {
        &[("rate", 1.0)]
    }
}

fn grouped_clock_pages(full_matrix: bool) -> &'static [usize] {
    if full_matrix { &[1, 17, 1024] } else { &[17] }
}

#[test]
fn ordinary_grouped_clocks_results() {
    for aggregate in ["count", "min", "max", "group", "stdvar", "stddev"] {
        grouped_histogram_discovery_preserves_changing_results_and_paged_reads_case(
            aggregate, false,
        );
        grouped_ratio_clocks_preserve_results_statistics_and_paged_reads_case(aggregate, false);
        grouped_subquery_clocks_preserve_results_statistics_and_paged_reads_case(aggregate, false);
    }
}

#[test]
fn ordinary_grouped_clocks_failures() {
    for aggregate in ["count", "min", "max", "group", "stdvar", "stddev"] {
        grouped_histogram_discovery_preserves_every_required_delivery_read_failure_case(
            aggregate, false,
        );
        grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
            aggregate, false, None,
        );
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            aggregate, false, None,
        );
    }
}

#[test]
fn ordinary_grouped_clocks_completion() {
    for aggregate in ["count", "min", "max", "group", "stdvar", "stddev"] {
        grouped_histogram_discovery_keeps_cold_completion_fresh_reads_and_clearing_case(
            aggregate, false,
        );
        grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
            aggregate, false, None, true,
        );
        grouped_subquery_clocks_do_not_credit_truncated_endpoints_case(aggregate, false, None);
    }
}

#[test]
fn grouped_histogram_discovery_preserves_changing_results_and_paged_reads() {
    for aggregate in ["sum", "avg"] {
        grouped_histogram_discovery_preserves_changing_results_and_paged_reads_case(
            aggregate, true,
        );
    }
}

fn grouped_histogram_discovery_preserves_changing_results_and_paged_reads_case(
    aggregate: &str,
    full_matrix: bool,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        for &page in grouped_clock_pages(full_matrix) {
            for &delayed in if full_matrix {
                &[false, true][..]
            } else {
                &[false][..]
            } {
                for (function, expected) in [
                    ("min", 10.0 / 11.0),
                    ("max", 1.0),
                    ("avg", (10.0 / 11.0 + 7.0) / 8.0),
                ]
                .into_iter()
                .skip(if full_matrix { 0 } else { 1 })
                .take(if full_matrix { 3 } else { 1 })
                {
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine.compile(
                        format!("{function}_over_time((histogram_quantile(.5,{aggregate} by(id,le)({rate_function}(duration_bucket[3s]))))[8s:1s])").as_bytes(),
                        options(delayed), &control,
                    ).unwrap();
                    let provider = grouped_histogram_provider(page, 2);
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 16000 },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(result.series.len(), 2);
                    let mut rows = result.series.iter().collect::<Vec<_>>();
                    rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                    for (identity, row) in rows.into_iter().enumerate() {
                        assert_eq!(row.labels.0.len(), 1);
                        assert_eq!(&*row.labels.0[0].name, b"id");
                        assert_eq!(&*row.labels.0[0].value, format!("{identity:06}").as_bytes());
                        assert_eq!(row.points.len(), 1);
                        assert_eq!(row.points[0].time_ms, 16000);
                        let value = f64::from_bits(float_bits(&row.points[0]));
                        let expected = match aggregate {
                            "count" | "group" => 0.5,
                            "stdvar" => 1.0,
                            _ => expected,
                        };
                        assert!(
                            (value - expected).abs() < 1e-14,
                            "{function}/{rate_function}: {value} != {expected}"
                        );
                    }
                    assert_eq!(report.observations.output_samples, 2);
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        16
                    );
                    assert_eq!(
                        report.observations.memory[MemoryKind::Workspace as usize].current,
                        0
                    );
                    assert!(
                        provider.series.iter().all(|row| row
                            .source
                            .counters
                            .peak
                            .load(Ordering::Relaxed)
                            == 1)
                    );
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn grouped_histogram_discovery_preserves_every_required_delivery_read_failure() {
    for aggregate in ["sum", "avg"] {
        grouped_histogram_discovery_preserves_every_required_delivery_read_failure_case(
            aggregate, true,
        );
    }
}

fn grouped_histogram_discovery_preserves_every_required_delivery_read_failure_case(
    aggregate: &str,
    full_matrix: bool,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        let request = QueryRequest::Instant { time_ms: 8000 };
        for &page in grouped_clock_pages(full_matrix) {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine.compile(
                format!("max_over_time((histogram_quantile(.5,{aggregate} by(id,le)({rate_function}(duration_bucket[3s]))))[4s:1s])").as_bytes(),
                EngineOptions::default(), &control,
            ).unwrap();
            let provider = grouped_histogram_provider(page, 2);
            let mut sink = RecordingSink::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            assert!(report.result.is_ok());
            assert!(sink.begun && sink.committed && !sink.aborted);
            let last = provider
                .series
                .iter()
                .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
                .collect::<Vec<_>>();
            provider.assert_closed();
            drop(report);
            let mut faults = 0;
            for (position, &last) in last.iter().enumerate() {
                for acquisition in 1..=last {
                    let mut provider = grouped_histogram_provider(page, 2);
                    provider.series[position].source.fail_acquisition = Some(acquisition);
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                    );
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    assert_eq!(
                        provider.series[position]
                            .source
                            .counters
                            .opened
                            .load(Ordering::Relaxed),
                        acquisition
                    );
                    report.assert_retained_callback_error_memory();
                    provider.assert_closed();
                    faults += 1;
                }
            }
            println!(
                "grouped-histogram-discovery function={rate_function} page={page} required-delivery-faults={faults}"
            );
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn grouped_histogram_discovery_keeps_cold_completion_fresh_reads_and_clearing() {
    for aggregate in ["sum", "avg"] {
        grouped_histogram_discovery_keeps_cold_completion_fresh_reads_and_clearing_case(
            aggregate, true,
        );
    }
}

fn grouped_histogram_discovery_keeps_cold_completion_fresh_reads_and_clearing_case(
    aggregate: &str,
    full_matrix: bool,
) {
    let expected = match aggregate {
        "count" | "group" => 0.5,
        "stdvar" => 1.0,
        _ => 5.0 / 7.0,
    };
    for &page in grouped_clock_pages(full_matrix) {
        let engine = Engine::default();
        let control = Control::default();
        let expression = format!(
            "max_over_time((histogram_quantile(.5,{aggregate} by(id,le)(rate(duration_bucket[3s]))))[4s:1s])"
        );
        let compiled = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = grouped_histogram_provider(page, 2);
        let (answer, _) = compiled
            .collect(&provider, QueryRequest::Instant { time_ms: 8000 }, &control)
            .unwrap();
        assert_eq!(answer.series.len(), 2);
        for series in &answer.series {
            assert_eq!(series.points.len(), 1);
            let OwnedValue::Float(value) = series.points[0].value else {
                panic!("expected quantile")
            };
            assert!((value - expected).abs() < 1e-14);
        }
        drop((answer, compiled));
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn grouped_ratio_clocks_preserve_results_statistics_and_paged_reads() {
    for aggregate in ["sum", "avg"] {
        grouped_ratio_clocks_preserve_results_statistics_and_paged_reads_case(aggregate, true);
    }
}

fn grouped_ratio_clocks_preserve_results_statistics_and_paged_reads_case(
    aggregate: &str,
    full_matrix: bool,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        for &page in grouped_clock_pages(full_matrix) {
            for &count in if full_matrix { &[4, 16][..] } else { &[2][..] } {
                for &delayed in if full_matrix {
                    &[false, true][..]
                } else {
                    &[false][..]
                } {
                    for (function, factor) in [
                        ("max_over_time", 1.0),
                        ("min_over_time", 8.0 / 15.0),
                        ("avg_over_time", 11.5 / 15.0),
                        ("sum_over_time", 92.0 / 15.0),
                    ]
                    .into_iter()
                    .take(if full_matrix { 4 } else { 1 })
                    {
                        let engine = Engine::default();
                        let control = Control::default();
                        let expression = format!(
                            "{function}(({aggregate} by(id)({rate_function}(m_total[3s])) / {aggregate} by(id)({rate_function}(n_total[3s])))[8s:1s])"
                        );
                        let query = engine
                            .compile(expression.as_bytes(), options(delayed), &control)
                            .unwrap();
                        let provider = grouped_ratio_provider(page, count);
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Instant { time_ms: 16000 },
                            &control,
                        );
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        assert_eq!(result.series.len(), count);
                        // Instant group order follows discovery; compare every label/value pair.
                        let mut rows = result.series.iter().collect::<Vec<_>>();
                        rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                        for (identity, row) in rows.into_iter().enumerate() {
                            let id = format!("{identity:06}");
                            assert_eq!(
                                row.labels
                                    .0
                                    .iter()
                                    .map(|label| (&*label.name, &*label.value))
                                    .collect::<Vec<_>>(),
                                [(b"id".as_slice(), id.as_bytes())]
                            );
                            assert_eq!(row.points.len(), 1);
                            assert_eq!(row.points[0].time_ms, 16000);
                            let even = identity.is_multiple_of(2);
                            let value: f64 = match aggregate {
                                "sum" | "avg" => {
                                    if even {
                                        45.0
                                    } else {
                                        180.0
                                    }
                                }
                                "count" | "group" => 1.0,
                                "min" => {
                                    if even {
                                        60.0
                                    } else {
                                        240.0
                                    }
                                }
                                "max" => {
                                    if even {
                                        40.0
                                    } else {
                                        160.0
                                    }
                                }
                                "stdvar" => {
                                    if even {
                                        900.0
                                    } else {
                                        14400.0
                                    }
                                }
                                "stddev" => {
                                    if even {
                                        30.0
                                    } else {
                                        120.0
                                    }
                                }
                                _ => unreachable!(),
                            };
                            assert_eq!(float_bits(&row.points[0]), (value * factor).to_bits());
                        }
                        assert_eq!(report.observations.output_samples, count as u64);
                        assert_eq!(
                            report
                                .observations
                                .statistics
                                .samples
                                .total_queryable_samples,
                            (8 * count) as u64
                        );
                        assert_eq!(
                            report.observations.memory[MemoryKind::Workspace as usize].current,
                            0
                        );
                        assert!(
                            provider.series.iter().all(|row| {
                                row.source.counters.peak.load(Ordering::Relaxed) == 1
                            })
                        );
                        if !delayed && count == 16 && page == 17 && function == "max_over_time" {
                            assert!(report.observations.samples_fetched < 200_000);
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

#[test]
fn delayed_ratio_clocks_required_delivery_failures() {
    for aggregate in ["sum", "avg"] {
        grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
            aggregate, true, None, true,
        );
    }
}

#[test]
fn delayed_ratio_clocks_completion() {
    for aggregate in ["sum", "avg"] {
        for cancel in [false, true] {
            grouped_ratio_clocks_keep_group_and_pair_completion_separate_case_with_delayed(
                aggregate, true, None, true, true, cancel,
            );
        }
    }
}

#[test]
fn grouped_ratio_clocks_preserve_every_required_delivery_read_failure() {
    for aggregate in ["sum", "avg"] {
        grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
            aggregate, true, None,
        );
    }
}

fn grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
) {
    grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
        aggregate,
        full_matrix,
        wrapper,
        false,
    );
}

fn grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    delayed: bool,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        let request = QueryRequest::Instant { time_ms: 8000 };
        for &page in grouped_clock_pages(full_matrix) {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    grouped_map_test_expression(format!("max_over_time(({aggregate} by(id)({rate_function}(m_total[3s])) / {aggregate} by(id)({rate_function}(n_total[3s])))[4s:1s])"), wrapper)
                        .as_bytes(),
                    EngineOptions { delayed_name_removal: delayed, ..EngineOptions::default() },
                    &control,
                )
                .unwrap();
            let provider = grouped_ratio_provider(page, 2);
            let mut sink = RecordingSink::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            assert!(report.result.is_ok());
            assert!(sink.begun && sink.committed && !sink.aborted);
            let last = provider
                .series
                .iter()
                .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
                .collect::<Vec<_>>();
            provider.assert_closed();
            drop(report);
            let mut faults = 0;
            for (position, &last) in last.iter().enumerate() {
                for acquisition in 1..=last {
                    let mut provider = grouped_ratio_provider(page, 2);
                    provider.series[position].source.fail_acquisition = Some(acquisition);
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                        if &**bytes == b"injected page failure")
                    );
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    assert_eq!(
                        provider.series[position]
                            .source
                            .counters
                            .opened
                            .load(Ordering::Relaxed),
                        acquisition
                    );
                    assert!(report.annotations.is_empty());
                    report.assert_retained_callback_error_memory();
                    provider.assert_closed();
                    faults += 1;
                }
            }
            println!(
                "grouped-ratio-clocks function={rate_function} page={page} required-delivery-faults={faults}"
            );
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn grouped_subquery_clocks_preserve_results_statistics_and_paged_reads() {
    for aggregate in ["sum", "avg"] {
        grouped_subquery_clocks_preserve_results_statistics_and_paged_reads_case(aggregate, true);
    }
}

fn grouped_subquery_clocks_preserve_results_statistics_and_paged_reads_case(
    aggregate: &str,
    full_matrix: bool,
) {
    for &(rate_function, rate_factor) in grouped_clock_rates(full_matrix) {
        for &page in grouped_clock_pages(full_matrix) {
            for &count in if full_matrix { &[4, 16][..] } else { &[2][..] } {
                for &delayed in if full_matrix {
                    &[false, true][..]
                } else {
                    &[false][..]
                } {
                    for (function, factor) in [
                        ("max_over_time", 1.0),
                        ("min_over_time", 1.0),
                        ("avg_over_time", 1.0),
                        ("sum_over_time", 8.0),
                    ]
                    .into_iter()
                    .take(if full_matrix { 4 } else { 1 })
                    {
                        let engine = Engine::default();
                        let control = Control::default();
                        let expression = format!(
                            "{function}(({aggregate} by(id)({rate_function}(m_total[3s])))[8s:1s])"
                        );
                        let query = engine
                            .compile(expression.as_bytes(), options(delayed), &control)
                            .unwrap();
                        let provider = grouped_subquery_provider(page, count);
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Instant { time_ms: 16000 },
                            &control,
                        );
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        assert_eq!(result.series.len(), count);
                        // Instant group order follows discovery; compare every label/value pair.
                        let mut rows = result.series.iter().collect::<Vec<_>>();
                        rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                        for (identity, row) in rows.into_iter().enumerate() {
                            let id = format!("{identity:06}");
                            assert_eq!(
                                row.labels
                                    .0
                                    .iter()
                                    .map(|label| (&*label.name, &*label.value))
                                    .collect::<Vec<_>>(),
                                [(b"id".as_slice(), id.as_bytes())]
                            );
                            assert_eq!(row.points.len(), 1);
                            assert_eq!(row.points[0].time_ms, 16000);
                            let even = identity.is_multiple_of(2);
                            let value: f64 = match aggregate {
                                "sum" => {
                                    if even {
                                        6.0
                                    } else {
                                        12.0
                                    }
                                }
                                "avg" => {
                                    if even {
                                        3.0
                                    } else {
                                        6.0
                                    }
                                }
                                "count" => 2.0,
                                "group" => 1.0,
                                "min" => {
                                    if even {
                                        2.0
                                    } else {
                                        4.0
                                    }
                                }
                                "max" => {
                                    if even {
                                        4.0
                                    } else {
                                        8.0
                                    }
                                }
                                "stdvar" => {
                                    if even {
                                        1.0
                                    } else {
                                        4.0
                                    }
                                }
                                "stddev" => {
                                    if even {
                                        1.0
                                    } else {
                                        2.0
                                    }
                                }
                                _ => unreachable!(),
                            };
                            let scale = match aggregate {
                                "count" | "group" => 1.0,
                                "stdvar" => rate_factor * rate_factor,
                                _ => rate_factor,
                            };
                            assert_eq!(
                                float_bits(&row.points[0]),
                                (value * factor * scale).to_bits()
                            );
                        }
                        assert_eq!(report.observations.output_samples, count as u64);
                        assert_eq!(
                            report
                                .observations
                                .statistics
                                .samples
                                .total_queryable_samples,
                            (8 * count) as u64
                        );
                        assert_eq!(
                            report.observations.memory[MemoryKind::Workspace as usize].current,
                            0
                        );
                        assert!(
                            provider.series.iter().all(|row| {
                                row.source.counters.peak.load(Ordering::Relaxed) == 1
                            })
                        );
                        if !delayed && count == 16 && page == 17 && function == "max_over_time" {
                            assert!(report.observations.samples_fetched < 100_000);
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

#[test]
fn dry_progress_preserves_first_final_and_later_child_failures() {
    fn make_provider(page: usize) -> FixtureProvider {
        let mut provider = FixtureProvider::new(13, page, 4);
        // Fault indices must belong to this series, rather than the fixture's shared counter.
        for row in &mut provider.series {
            row.source.counters =
                std::sync::Arc::new(crate::testing::test_storage::CursorCounts::default());
        }
        provider
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    b"quantile_over_time(.5,(sum by(instance)(counter_total))[4s:1s])",
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..Default::default()
                    },
                    &control,
                )
                .unwrap();
            let request = QueryRequest::Range {
                start_ms: 4000,
                end_ms: 12000,
                step_ms: 1000,
            };
            let provider = make_provider(page);
            let report =
                query.execute_reported(&provider, request, &control, &mut RecordingSink::default());
            assert!(report.result.is_ok());
            drop(report);
            let last = provider
                .series
                .iter()
                .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
                .collect::<Vec<_>>();
            provider.assert_closed();
            for (position, &total) in last.iter().enumerate() {
                for acquisition in 1..=total {
                    let mut provider = make_provider(page);
                    provider.series[position].source.fail_acquisition = Some(acquisition);
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    assert!(
                        matches!(&report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                        if &**bytes == b"injected page failure"),
                        "page={page} delayed={delayed} position={position} acquisition={acquisition} total={total}: {:?}",
                        report.result
                    );
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    report.assert_retained_callback_error_memory();
                    provider.assert_closed();
                }
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn grouped_subquery_clocks_preserve_every_required_delivery_read_failure() {
    for aggregate in ["sum", "avg"] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            aggregate, true, None,
        );
    }
}

fn grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
) {
    grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
        aggregate,
        full_matrix,
        wrapper,
        false,
    );
}

fn grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    delayed: bool,
) {
    grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_options(
        aggregate,
        full_matrix,
        wrapper,
        options(delayed),
    );
}

fn grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_options(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    settings: EngineOptions,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        let wrapper = wrapper.map(|value| value.replace("{rate}", rate_function));
        let wrapper = wrapper.as_deref();
        let request = QueryRequest::Instant { time_ms: 8000 };
        for &page in grouped_clock_pages(full_matrix) {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    grouped_map_test_expression(format!("max_over_time(({aggregate} by(id)({rate_function}(m_total[3s])))[4s:1s])"), wrapper)
                        .as_bytes(),
                    settings,
                    &control,
                )
                .unwrap();
            let provider = grouped_subquery_provider(page, 2);
            let mut sink = RecordingSink::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            assert!(report.result.is_ok());
            assert!(sink.begun && sink.committed && !sink.aborted);
            let last = provider
                .series
                .iter()
                .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
                .collect::<Vec<_>>();
            provider.assert_closed();
            drop(report);
            let mut faults = 0;
            for (position, &last) in last.iter().enumerate() {
                for acquisition in 1..=last {
                    let mut provider = grouped_subquery_provider(page, 2);
                    provider.series[position].source.fail_acquisition = Some(acquisition);
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                        if &**bytes == b"injected page failure")
                    );
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    assert_eq!(
                        provider.series[position]
                            .source
                            .counters
                            .opened
                            .load(Ordering::Relaxed),
                        acquisition
                    );
                    assert!(report.annotations.is_empty());
                    report.assert_retained_callback_error_memory();
                    provider.assert_closed();
                    faults += 1;
                }
            }
            println!(
                "grouped-subquery-clocks function={rate_function} page={page} required-delivery-faults={faults}"
            );
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn grouped_ratio_clocks_keep_group_and_pair_completion_separate() {
    for aggregate in ["sum", "avg"] {
        grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
            aggregate, true, None, true,
        );
    }
}

fn grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    pair_intervals: bool,
) {
    grouped_ratio_clocks_keep_group_and_pair_completion_separate_case_with_delayed(
        aggregate,
        full_matrix,
        wrapper,
        pair_intervals,
        false,
        false,
    );
}

fn grouped_ratio_clocks_keep_group_and_pair_completion_separate_case_with_delayed(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    _pair_intervals: bool,
    delayed: bool,
    cancel: bool,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        for (page, fault) in grouped_clock_pages(full_matrix)
            .iter()
            .copied()
            .flat_map(|page| [(page, "none"), (page, "right"), (page, "both")])
        {
            let engine = Engine::default();
            let control = Control::default();
            let compiled = engine
                .compile(
                    grouped_map_test_expression(format!("max_over_time(({aggregate} by(id)({rate_function}(m_total[3s])) / {aggregate} by(id)({rate_function}(n_total[3s])))[4s:1s])"), wrapper)
                        .as_bytes(),
                    EngineOptions { delayed_name_removal: delayed, ..EngineOptions::default() },
                    &control,
                )
                .unwrap();
            let mut provider = grouped_ratio_provider(page, 2);
            if fault != "none" {
                provider.series[4].source.fail_page = Some(0);
            }
            if fault == "both" {
                provider.series[0].source.fail_page = Some(0);
            }
            let request = QueryRequest::Instant { time_ms: 8000 };
            if fault != "none" {
                let report = compiled.collect_reported(&provider, request, &control);
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                );
                provider.assert_closed();
            } else if cancel {
                control.cancellation.cancel();
                assert!(matches!(
                    compiled.collect(&provider, request, &control),
                    Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                        Interrupted::Cancelled
                    )))
                ));
            } else {
                let (answer, _) = compiled.collect(&provider, request, &control).unwrap();
                assert_eq!(answer.series.len(), 2);
            }
            drop(compiled);
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn grouped_subquery_clocks_do_not_credit_truncated_endpoints() {
    for aggregate in ["sum", "avg"] {
        grouped_subquery_clocks_do_not_credit_truncated_endpoints_case(aggregate, true, None);
    }
}

fn grouped_subquery_clocks_do_not_credit_truncated_endpoints_case(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
) {
    grouped_clocks_completion_case(aggregate, full_matrix, wrapper, false, false, false);
}

#[test]
fn projected_grouped_clocks_completion() {
    for wrapper in [
        "label_join({child},\"service\",\"\",\"id\")",
        "label_replace({child},\"service\",\"$1\",\"id\",\"(.*)\")",
        "label_join(sum by(id)(m_total),\"service\",\"\",\"id\")",
        "label_replace(sum by(id)(m_total),\"service\",\"$1\",\"id\",\"(.*)\")",
    ] {
        for (cancel, fault) in [(false, false), (true, false), (false, true)] {
            grouped_clocks_completion_case("sum", false, Some(wrapper), false, cancel, fault);
        }
    }
}

#[test]
fn projected_grouped_clocks_failures() {
    for wrapper in [
        "label_join({child},\"service\",\"\",\"id\")",
        "label_replace({child},\"service\",\"$1\",\"id\",\"(.*)\")",
        "label_join(sum by(id)(m_total),\"service\",\"\",\"id\")",
        "label_replace(sum by(id)(m_total),\"service\",\"$1\",\"id\",\"(.*)\")",
    ] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(wrapper),
        );
    }
}

#[test]
fn projected_grouped_clocks_validation_errors() {
    for (body, invalid_pattern) in [
        (
            "label_replace(sum by(id)(m_total),\"id\",\"merged\",\"id\",\".*\")",
            false,
        ),
        (
            "label_replace(sum by(id)(m_total),\"service\",\"$1\",\"id\",\"[\")",
            true,
        ),
    ] {
        let engine = Engine::default();
        let control = Control::default();
        let expression = format!("max_over_time(({body})[4s:1s])");
        let compiled = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = grouped_subquery_provider(17, 2);
        if invalid_pattern {
            for row in &mut provider.series {
                row.source.fail_acquisition = Some(1);
            }
        }
        let mut sink = RecordingSink::default();
        let report = compiled.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 8000 },
            &control,
            &mut sink,
        );
        if invalid_pattern {
            assert!(
                matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Runtime(bytes)))
                if &**bytes == b"invalid regular expression in label_replace(): [")
            );
            assert!(
                provider.series.iter().all(|row| row
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed)
                    == 0)
            );
        } else {
            assert!(matches!(
                &report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                    "vector cannot contain metrics with the same labelset"
                )))
            ));
        }
        assert!(sink.begun && sink.aborted && !sink.committed);
        provider.assert_closed();
        drop((report, compiled));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn delayed_nested_clocks_completion() {
    let settings = EngineOptions {
        delayed_name_removal: true,
        ..EngineOptions::default()
    };
    for aggregate in ["sum", "avg"] {
        for (cancel, fault) in [(false, false), (true, false), (false, true)] {
            grouped_clocks_completion_case_with_options(
                aggregate, true, None, true, cancel, fault, settings,
            );
        }
    }
    for (cancel, fault) in [(false, false), (true, false), (false, true)] {
        grouped_clocks_completion_case_with_options(
            "sum",
            false,
            Some("sum by(id)(max by(id,member)(m_total))"),
            true,
            cancel,
            fault,
            settings,
        );
    }
}

#[test]
fn delayed_nested_clocks_required_delivery_failures() {
    let settings = EngineOptions {
        delayed_name_removal: true,
        ..EngineOptions::default()
    };
    for outer in ["sum", "avg"] {
        let body = format!("{outer} by(id)(max by(id,member)({{rate}}(m_total[3s])))");
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_options(
            "sum",
            true,
            Some(&body),
            settings,
        );
    }
    grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_options(
        "sum",
        false,
        Some("sum by(id)(max by(id,member)(m_total))"),
        settings,
    );
}

#[test]
fn nested_grouped_clocks_completion() {
    for cancel in [false, true] {
        grouped_clocks_completion_case("sum", true, None, true, cancel, false);
        grouped_clocks_completion_case(
            "sum",
            false,
            Some("sum by(id)(max by(id,member)(m_total))"),
            true,
            cancel,
            false,
        );
    }
}

#[test]
fn nested_grouped_clocks_first_failure_has_no_credit() {
    grouped_clocks_completion_case("sum", false, None, true, false, true);
    grouped_clocks_completion_case(
        "sum",
        false,
        Some("sum by(id)(max by(id,member)(m_total))"),
        true,
        false,
        true,
    );
}

#[test]
fn nested_grouped_clocks_failures() {
    for body in [
        "sum by(id)(max by(id,member)(m_total))",
        "sum by(id)(max by(id,member)(rate(m_total[3s])))",
    ] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(body),
        );
    }
}

fn grouped_clocks_completion_case(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    nested: bool,
    cancel: bool,
    fault: bool,
) {
    grouped_clocks_completion_case_with_delayed(
        aggregate,
        full_matrix,
        wrapper,
        nested,
        cancel,
        fault,
        false,
    );
}

fn grouped_clocks_completion_case_with_delayed(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    nested: bool,
    cancel: bool,
    fault: bool,
    delayed: bool,
) {
    grouped_clocks_completion_case_with_options(
        aggregate,
        full_matrix,
        wrapper,
        nested,
        cancel,
        fault,
        options(delayed),
    );
}

fn grouped_clocks_completion_case_with_options(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    nested: bool,
    cancel: bool,
    fault: bool,
    settings: EngineOptions,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        for &page in grouped_clock_pages(full_matrix) {
            let engine = Engine::default();
            let control = Control::default();
            let leaf = format!("{rate_function}(m_total[3s])");
            let leaf = if nested {
                format!("max by(id,member)({leaf})")
            } else {
                leaf
            };
            let compiled = engine
                .compile(
                    grouped_map_test_expression(
                        format!("max_over_time(({aggregate} by(id)({leaf}))[4s:1s])"),
                        wrapper,
                    )
                    .as_bytes(),
                    settings,
                    &control,
                )
                .unwrap();
            let mut provider = grouped_subquery_provider(page, 2);
            if fault {
                provider.series[0].source.fail_page = Some(0);
                let report = compiled.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 8000 },
                    &control,
                );
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                );
                provider.assert_closed();
            } else {
                if cancel {
                    control.cancellation.cancel();
                }
                let result =
                    compiled.collect(&provider, QueryRequest::Instant { time_ms: 8000 }, &control);
                if cancel {
                    assert!(matches!(
                        result,
                        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                            Interrupted::Cancelled
                        )))
                    ));
                } else {
                    assert_eq!(result.unwrap().0.series.len(), 2);
                }
            }
            provider.assert_closed();
            drop(compiled);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn derived_binary_completed_clocks_preserve_results_and_bounded_reads() {
    for page in [1, 17, 1024] {
        for count in [4, 16] {
            for (expression, multiplier) in [
                ("max_over_time((m/n)[8s:1s])", 1.0),
                ("max_over_time((((m/n)))[8s:1s])", 1.0),
                ("abs(max_over_time((m/n)[8s:1s]))", 1.0),
                ("sum_over_time((m/n)[8s:1s])", 8.0),
                ("max_over_time((m/n)[8s:1s] @ 16)", 1.0),
                ("max_over_time((m/n)[8s:1s] offset 1s)", 1.0),
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let mut provider = ordered_binary_provider(page, count);
                for series in &mut provider.series {
                    series.source.count = 16;
                }
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 16000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), count);
                // The fixture enumerates both operands in descending id order.
                for (identity, row) in (0..count).rev().zip(result.series.iter()) {
                    let id = format!("{identity:06}");
                    assert_eq!(
                        row.labels
                            .0
                            .iter()
                            .map(|label| (&*label.name, &*label.value))
                            .collect::<Vec<_>>(),
                        [
                            (b"id".as_slice(), id.as_bytes()),
                            (b"job".as_slice(), b"worker".as_slice())
                        ]
                    );
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 16000);
                    let value: f64 = if identity.is_multiple_of(2) { 0.5 } else { 2.0 };
                    assert_eq!(float_bits(&row.points[0]), (value * multiplier).to_bits());
                }
                assert_eq!(report.observations.output_samples, count as u64);
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    // The range function consumes eight derived values per series.
                    (8 * count) as u64
                );
                assert_eq!(
                    report.observations.memory[MemoryKind::Workspace as usize].current,
                    0
                );
                assert!(
                    provider.series.iter().all(|row| row
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed)
                        == 1)
                );
                println!(
                    "derived-binary-clocks expression={expression:?} page={page} count={count} fetched={} work={}",
                    report.observations.samples_fetched, report.observations.work
                );
                if count == 16 && page == 17 && expression == "max_over_time((m/n)[8s:1s])" {
                    // The complete result must pass before detecting the repeated full-discovery regression.
                    assert!(report.observations.samples_fetched < 100_000);
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn derived_binary_completed_clocks_preserve_required_read_failures() {
    let request = QueryRequest::Instant { time_ms: 3000 };
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(
                b"max_over_time((m/n)[2s:1s])",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let provider = ordered_binary_provider(page, 2);
        let mut sink = RecordingSink::default();
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        assert!(report.result.is_ok());
        assert!(sink.begun && sink.committed && !sink.aborted);
        provider.assert_closed();
        let last = provider
            .series
            .iter()
            .map(|series| series.source.counters.opened.load(Ordering::Relaxed))
            .collect::<Vec<_>>();
        drop(report);
        let mut faults = 0;
        for (position, &last) in last.iter().enumerate() {
            for acquisition in 1..=last {
                let mut provider = ordered_binary_provider(page, 2);
                provider.series[position].source.fail_acquisition = Some(acquisition);
                let mut sink = RecordingSink::default();
                let report = query.execute_reported(&provider, request, &control, &mut sink);
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                );
                assert!(sink.begun && sink.aborted && !sink.committed);
                assert_eq!(
                    provider.series[position]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    acquisition
                );
                assert!(report.annotations.is_empty());
                report.assert_retained_callback_error_memory();
                provider.assert_closed();
                faults += 1;
            }
        }
        println!("derived-binary-clocks page={page} post-preparation-faults={faults}");
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn ordered_binary_consumers_check_complete_results_before_bounded_reads() {
    let mut growth = Vec::new();
    let mut complete = 0;
    for (expression, grouped) in [
        ("m+n", false),
        ("m>n", false),
        ("m>bool n", false),
        ("abs(m+n)", false),
        ("sum by(job)(m+n)", true),
    ] {
        for delayed in [false, true] {
            for page in [17, 1024] {
                for count in [2, 4, 8, 16] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let provider = ordered_binary_provider(page, count);
                    let query = engine
                        .compile(
                            expression.as_bytes(),
                            EngineOptions {
                                delayed_name_removal: delayed,
                                ..EngineOptions::default()
                            },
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
                    assert!(report.annotations.is_empty());
                    let filtered = expression == "m>n";
                    let boolean = expression == "m>bool n";
                    let rows = if grouped {
                        1
                    } else if filtered {
                        count / 2
                    } else {
                        count
                    };
                    assert_eq!(result.series.len(), rows);
                    for (position, row) in result.series.iter().enumerate() {
                        let identity = if filtered { position * 2 + 1 } else { position };
                        let labels: Vec<_> = row
                            .labels
                            .0
                            .iter()
                            .map(|label| (&*label.name, &*label.value))
                            .collect();
                        let identity_label = format!("{identity:06}");
                        if grouped {
                            assert_eq!(labels, [(b"job".as_slice(), b"worker".as_slice())]);
                        } else {
                            let mut expected = Vec::new();
                            if filtered {
                                expected.push((b"__name__".as_slice(), b"m".as_slice()));
                            }
                            expected.extend([
                                (b"id".as_slice(), identity_label.as_bytes()),
                                (b"job".as_slice(), b"worker".as_slice()),
                            ]);
                            assert_eq!(labels, expected);
                        }
                        assert_eq!(row.points.len(), 3);
                        let slope = if grouped {
                            (count.div_ceil(2) * 6 + count / 2 * 12) as f64
                        } else if filtered {
                            8.0
                        } else if identity.is_multiple_of(2) {
                            6.0
                        } else {
                            12.0
                        };
                        for (tick, point) in row.points.iter().enumerate() {
                            assert_eq!(point.time_ms, (tick as i64 + 1) * 1000);
                            let value = if boolean {
                                (identity % 2) as f64
                            } else {
                                slope * (tick + 1) as f64
                            };
                            assert_eq!(float_bits(point), value.to_bits());
                        }
                    }
                    assert_eq!(report.observations.output_samples, 3 * rows as u64);
                    let fetched: usize = provider
                        .series
                        .iter()
                        .map(|row| row.source.counters.samples_returned.load(Ordering::Relaxed))
                        .sum();
                    assert_eq!(report.observations.samples_fetched, fetched as u64);
                    assert!(
                        provider
                            .series
                            .iter()
                            .all(|row| { row.source.counters.peak.load(Ordering::Relaxed) == 1 })
                    );
                    assert_eq!(
                        report.observations.memory[MemoryKind::Workspace as usize].current,
                        0
                    );
                    println!(
                        "ordered-binary-growth expression={expression:?} delayed={delayed} rows={count} page={page} fetched={} work={}",
                        report.observations.samples_fetched, report.observations.work
                    );
                    if !delayed
                        || matches!(expression, "m+n" | "m>n" | "m>bool n" | "sum by(job)(m+n)")
                    {
                        growth.push((
                            report.observations.samples_fetched,
                            report.observations.work,
                        ));
                    }
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                    complete += 1;
                }
            }
        }
    }
    assert_eq!(complete, 80);
    eprintln!("completed ordered binary controls: {complete}");
    assert!(
        growth
            .chunks_exact(4)
            .all(|rows| { rows[3].0 <= rows[1].0 * 6 && rows[3].1 <= rows[1].1 * 8 }),
        "ordered binary consumers must avoid repeated all-row reads: {growth:?}"
    );
}

#[test]
fn root_delayed_join_keeps_simultaneous_and_disjoint_name_aliases() {
    fn disjoint<const LEFT: bool>(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(if (index != 1) == LEFT {
                (index + 1) as f64
            } else {
                f64::from_bits(crate::model::value::STALE_NAN_BITS)
            }),
        }
    }
    let expression = b"{__name__=~\"m|n\"} == bool on(__name__,id,job) {__name__=~\"m|n\"}";
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for separate in [false, true] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = ordered_binary_provider(page, 2);
                if separate {
                    for (index, row) in provider.series.iter_mut().enumerate() {
                        row.source.sample = if index < 2 {
                            disjoint::<true>
                        } else {
                            disjoint::<false>
                        };
                    }
                }
                let compiled = engine
                    .compile(expression, options(delayed), &control)
                    .unwrap();
                let report = compiled.collect_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                    &control,
                );
                assert!(report.annotations.is_empty());
                if separate {
                    let result = report.result.as_ref().unwrap();
                    assert_eq!(result.series.len(), 2);
                    for (index, row) in result.series.iter().enumerate() {
                        let labels: Vec<_> = row
                            .labels
                            .0
                            .iter()
                            .map(|label| (&*label.name, &*label.value))
                            .collect();
                        let identity = format!("{index:06}");
                        assert_eq!(
                            labels,
                            [(b"id".as_slice(), identity.as_bytes()), (b"job", b"worker")]
                        );
                        assert_eq!(row.points.len(), 3);
                        for (tick, point) in row.points.iter().enumerate() {
                            assert_eq!(point.time_ms, (tick as i64 + 1) * 1000);
                            assert_eq!(float_bits(point), 1.0f64.to_bits());
                        }
                    }
                    assert_eq!(report.observations.output_samples, 6);
                } else {
                    assert!(is_duplicate(report.result.as_ref().unwrap_err()));
                }
                assert_eq!(
                    report.observations.memory[MemoryKind::Workspace as usize].current,
                    0
                );
                provider.assert_closed();
                drop((report, compiled));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn ordered_binary_inner_machines_preserve_cold_warm_and_next_clock_failures() {
    check_ordered_binary_inner_phases(
        b"sum by(job)(m+n)",
        false,
        |page| ordered_binary_provider(page, 4),
        1000,
        |identity, time| {
            (if identity.is_multiple_of(2) {
                6.0
            } else {
                12.0
            }) * (time / 1000) as f64
        },
    );
}

#[test]
fn delayed_raw_pair_preserves_cold_warm_and_next_clock_failures() {
    check_ordered_binary_inner_phases(
        b"sum by(job)(m+n)",
        true,
        |page| ordered_binary_provider(page, 4),
        1000,
        |identity, time| {
            (if identity.is_multiple_of(2) {
                6.0
            } else {
                12.0
            }) * (time / 1000) as f64
        },
    );
}

#[test]
fn local_grouped_inner_machines_preserve_member_and_clock_failures() {
    for (left_window, right_window) in [(false, false), (true, false), (false, true)] {
        let left = if left_window {
            "rate(m_total[2s])"
        } else {
            "m_total"
        };
        let right = if right_window {
            "rate(n_total[2s])"
        } else {
            "n_total"
        };
        let expression =
            format!("sum by(job)(sum by(job,id)({left}) + on(job,id) sum by(job,id)({right}))");
        check_ordered_binary_inner_phases(
            expression.as_bytes(),
            false,
            |page| local_grouped_operand_provider(page, 4),
            2000,
            |identity, time| {
                let tick = (time / 1000) as f64;
                let slope = if identity.is_multiple_of(2) {
                    6.0
                } else {
                    24.0
                };
                slope
                    * if left_window {
                        2.0 * tick - 1.0
                    } else {
                        100.0 + tick * tick
                    }
                    + 4.0 * if right_window { 1.0 } else { 100.0 + tick }
            },
        );
    }
}

fn check_ordered_binary_inner_phases(
    expression: &[u8],
    delayed: bool,
    make_provider: impl Fn(usize) -> FixtureProvider,
    start_ms: i64,
    expected_value: impl Fn(usize, i64) -> f64,
) {
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let compiled = engine
            .compile(expression, options(delayed), &Control::default())
            .unwrap();
        let provider = make_provider(page);
        let (answer, _) = compiled
            .collect(
                &provider,
                QueryRequest::Range {
                    start_ms,
                    end_ms: start_ms + 2000,
                    step_ms: 1000,
                },
                &Control::default(),
            )
            .unwrap();
        assert_eq!(answer.series.len(), 1);
        for series in &answer.series {
            assert_eq!(series.points.len(), 3);
            for point in &series.points {
                let OwnedValue::Float(value) = point.value else {
                    panic!("expected binary sum")
                };
                assert_eq!(
                    value.to_bits(),
                    (0..4)
                        .map(|id| expected_value(id, point.time_ms))
                        .sum::<f64>()
                        .to_bits()
                );
            }
        }
        drop(answer);
        provider.assert_closed();
        for cancel in [false, true] {
            let provider = make_provider(page);
            let control = Control::default();
            let mut sink = RecordingSink {
                fail_after: (!cancel).then_some(1),
                cancel: cancel.then(|| control.cancellation.clone()),
                ..RecordingSink::default()
            };
            let report = compiled.execute_reported(
                &provider,
                QueryRequest::Range {
                    start_ms,
                    end_ms: start_ms + 2000,
                    step_ms: 1000,
                },
                &control,
                &mut sink,
            );
            if cancel {
                assert!(matches!(
                    &report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                        Interrupted::Cancelled
                    )))
                ));
            } else {
                assert!(matches!(&report.result, Err(ExecutionError::Sink(bytes))
                    if &**bytes == b"sink failure"));
                report.assert_retained_callback_error_memory();
            }
            assert!(sink.begun && sink.aborted && !sink.committed);
            provider.assert_closed();
        }
        drop(compiled);
        engine.accounting.snapshot().assert_memory_released();
    }
}

fn float_map_join_provider(page: usize) -> FixtureProvider {
    let mut provider = FixtureProvider::new(3, page, 8);
    provider.filter_selectors = true;
    for (index, series) in provider.series.iter_mut().enumerate() {
        series.labels = vec![
            (
                b"__name__".to_vec(),
                if index < 4 { b"a" } else { b"b" }.to_vec(),
            ),
            (
                b"instance".to_vec(),
                [2, 0, 3, 1, 3, 1, 0, 2][index].to_string().into_bytes(),
            ),
        ];
        series.source.counters = Default::default();
    }
    provider
}

fn float_map_join_unit_provider(page: usize) -> FixtureProvider {
    let mut provider = float_map_join_provider(page);
    for series in &mut provider.series {
        series.source.sample = |index| crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(1.0),
        };
    }
    provider
}

#[test]
fn mapped_completed_windows_preserve_actual_final_read_errors_and_cancellation() {
    let request = QueryRequest::Range {
        start_ms: 4000,
        end_ms: 7000,
        step_ms: 1000,
    };
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for body in [
                "100-sum by(instance)(counter_total)",
                "2<sum by(instance)(counter_total)",
                "1000<sum by(instance)(counter_total)",
            ] {
                let expression = format!("avg_over_time(({body})[4s:1s])");
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(expression.as_bytes(), options(delayed), &control)
                    .unwrap();
                let input = FixtureProvider::new(8, page, 1);
                let report = query.collect_reported(&input, request, &control);
                assert!(report.result.is_ok());
                let last = input.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed);
                input.assert_closed();
                drop(report);
                for acquisition in 1..=last {
                    let mut input = FixtureProvider::new(8, page, 1);
                    input.series[0].source.fail_acquisition = Some(acquisition);
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(&input, request, &control, &mut sink);
                    assert!(matches!(&report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                        if &**bytes == b"injected page failure"));
                    assert!(sink.aborted && !sink.committed);
                    assert_eq!(
                        input.series[0]
                            .source
                            .counters
                            .opened
                            .load(Ordering::Relaxed),
                        acquisition
                    );
                    report.assert_retained_callback_error_memory();
                    input.assert_closed();
                }
                if !body.starts_with("1000") {
                    let input = FixtureProvider::new(8, page, 1);
                    let mut sink = RecordingSink {
                        cancel: Some(control.cancellation.clone()),
                        ..RecordingSink::default()
                    };
                    let report = query.execute_reported(&input, request, &control, &mut sink);
                    assert!(matches!(
                        &report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                            Interrupted::Cancelled
                        )))
                    ));
                    assert_eq!(sink.chunks, 2);
                    assert!(sink.aborted && !sink.committed);
                    input.assert_closed();
                }
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn computed_groups_keep_first_and_next_clock_read_errors_before_sink_failure() {
    for expression in [
        "sum by(instance)(counter_total)/on() group_left sum(counter_total)",
        "time()-max by(instance)(timestamp(counter_total))",
    ] {
        for delayed in [false, true] {
            computed_group_final_read_failures(expression, delayed);
        }
    }
}

fn computed_group_final_read_failures(expression: &str, delayed: bool) {
    fn input_provider(page: usize) -> FixtureProvider {
        let mut input = FixtureProvider::new(6, page, 4);
        for series in &mut input.series {
            series.source.counters =
                std::sync::Arc::new(crate::testing::test_storage::CursorCounts::default());
        }
        input
    }
    let request = QueryRequest::Range {
        start_ms: 2000,
        end_ms: 4000,
        step_ms: 1000,
    };
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        for position in 0..4 {
            let mut input = input_provider(page);
            input.series[position].source.fail_page = Some(0);
            let mut sink = RecordingSink {
                fail_after: Some(1),
                ..RecordingSink::default()
            };
            let report = query.execute_reported(&input, request, &control, &mut sink);
            assert!(
                matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
            );
            assert_eq!(sink.chunks, 0);
            assert!(sink.aborted && !sink.committed);
            report.assert_retained_callback_error_memory();
            input.assert_closed();
        }
        // All four rows at the first clock may share already-completed source points.
        for outputs in [4, 5] {
            let input = input_provider(page);
            let mut sink = RecordingSink {
                fail_after: Some(outputs),
                ..RecordingSink::default()
            };
            let report = query.execute_reported(&input, request, &control, &mut sink);
            assert!(
                matches!(&report.result, Err(ExecutionError::Sink(bytes)) if &**bytes == b"sink failure")
            );
            assert_eq!(sink.chunks, outputs);
            input.assert_closed();
        }
        if page > 1 {
            continue;
        }
        let position = 0;
        let mut input = input_provider(page);
        input.series[position].source.fail_position = Some(2);
        let mut sink = RecordingSink {
            fail_after: Some(5),
            ..RecordingSink::default()
        };
        let report = query.execute_reported(&input, request, &control, &mut sink);
        assert!(
            matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
        );
        assert_eq!(sink.chunks, 4);
        assert!(sink.aborted && !sink.committed);
        report.assert_retained_callback_error_memory();
        input.assert_closed();
    }
}

#[test]
fn completed_selector_pages_preserve_results_and_required_failure_boundaries() {
    fn input(page: usize, points: usize) -> FixtureProvider {
        let mut provider = FixtureProvider::new(points, page, 4);
        for series in &mut provider.series {
            series.source.counters =
                std::sync::Arc::new(crate::testing::test_storage::CursorCounts::default());
        }
        provider
    }
    fn acquisitions(provider: &FixtureProvider) -> Vec<usize> {
        provider
            .series
            .iter()
            .map(|series| series.source.counters.next_calls.load(Ordering::Relaxed))
            .collect()
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for expression in [
                "sum by(instance)(counter_total)/100",
                "time()-max by(instance)(timestamp(counter_total))",
                "sum by(instance)(counter_total)/on() group_left sum(counter_total)",
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(
                        expression.as_bytes(),
                        EngineOptions {
                            delayed_name_removal: delayed,
                            start_timestamps: true,
                            ..Default::default()
                        },
                        &control,
                    )
                    .unwrap();
                for outside in [false, true] {
                    let end = if outside { page + 2 } else { 2 };
                    let request = QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: end as i64 * 1000,
                        step_ms: (end as i64 - 1) * 1000,
                    };
                    let provider = input(page, end + 1);
                    let (actual, after) = query.collect(&provider, request, &control).unwrap();
                    assert_eq!(actual.series.len(), 4);
                    for series in &actual.series {
                        assert_eq!(series.points.len(), 2);
                        for point in &series.points {
                            let t = point.time_ms as f64 / 1000.0;
                            let expected = if expression.starts_with("time()") {
                                0.0
                            } else if expression.contains("group_left") {
                                0.25
                            } else {
                                t / 100.0
                            };
                            assert_eq!(float_bits(point), expected.to_bits());
                        }
                    }
                    assert_eq!(
                        after.statistics.samples.total_queryable_samples,
                        if expression.contains("group_left") {
                            16
                        } else {
                            8
                        }
                    );
                    provider.assert_closed();
                    drop(actual);
                    for position in 0..4 {
                        let mut provider = input(page, end + 1);
                        provider.series[position].source.fail_page = Some(0);
                        let mut sink = RecordingSink {
                            fail_after: Some(1),
                            ..Default::default()
                        };
                        let report =
                            query.execute_reported(&provider, request, &control, &mut sink);
                        assert!(
                            matches!(&report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                            if &**bytes == b"injected page failure"),
                            "{expression}, page={page}, outside={outside}, source={position}"
                        );
                        assert_eq!(sink.chunks, 0);
                        assert!(sink.aborted && !sink.committed);
                        report.assert_retained_callback_error_memory();
                        provider.assert_closed();
                    }
                    let mut landmarks = Vec::new();
                    for outputs in [4, 5] {
                        let provider = input(page, end + 1);
                        let mut sink = RecordingSink {
                            fail_after: Some(outputs),
                            ..Default::default()
                        };
                        let report =
                            query.execute_reported(&provider, request, &control, &mut sink);
                        assert!(matches!(&report.result, Err(ExecutionError::Sink(bytes))
                            if &**bytes == b"sink failure"));
                        assert_eq!(sink.chunks, outputs);
                        assert!(sink.aborted && !sink.committed);
                        landmarks.push(acquisitions(&provider));
                        provider.assert_closed();
                        report.assert_retained_callback_error_memory();
                    }
                    if outside || page == 1 {
                        let position = (0..4)
                            .find(|&position| landmarks[1][position] > landmarks[0][position])
                            .expect("clock beyond the validated page must read storage");
                        let mut provider = input(page, end + 1);
                        provider.series[position].source.fail_position = Some((end - 1) / page);
                        let mut sink = RecordingSink {
                            fail_after: Some(5),
                            ..Default::default()
                        };
                        let report =
                            query.execute_reported(&provider, request, &control, &mut sink);
                        assert!(matches!(&report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                            if &**bytes == b"injected page failure"));
                        assert_eq!(sink.chunks, 4);
                        assert!(sink.aborted && !sink.committed);
                        report.assert_retained_callback_error_memory();
                        provider.assert_closed();
                    } else {
                        assert_eq!(
                            landmarks[1], landmarks[0],
                            "completed next clock needs no new source acquisition: {expression}, page={page}"
                        );
                    }
                }
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn wrapped_join_preparation_retains_moved_and_copied_input_eligibility() {
    let request = QueryRequest::Range {
        start_ms: 2000,
        end_ms: 3000,
        step_ms: 1000,
    };
    for page in [1, 17, 1024] {
        for (expression, rows, _admitted) in [
            ("abs(a_total / on(instance,member) b_total)", 4, true),
            (
                "abs(sum by(instance)(a_total) / on(instance) sum by(instance)(b_total))",
                2,
                true,
            ),
            (
                "abs((a_total*2) / on(instance,member) abs(b_total))",
                4,
                true,
            ),
            (
                "(sum by(instance)(a_total) / on(instance) sum by(instance)(b_total))",
                2,
                true,
            ),
            (
                "abs(sum by(instance)(rate(a_total[3s])) / on(instance) sum by(instance)(rate(b_total[3s])))",
                2,
                true,
            ),
            (
                "abs(sum by(instance)(sum_over_time(a_total[3s])) / on(instance) sum by(instance)(sum_over_time(b_total[3s])))",
                2,
                true,
            ),
            (
                "clamp_min((a_total / on(instance,member) b_total),scalar(vector(time())))",
                4,
                true,
            ),
            (
                "abs(sum by(instance)(a_total @ 2) / on(instance) sum by(instance)(b_total))",
                2,
                false,
            ),
        ] {
            for delayed in [false, true] {
                let engine = Engine::default();
                let control = Control::default();
                let compiled = engine
                    .compile(
                        expression.as_bytes(),
                        EngineOptions {
                            delayed_name_removal: delayed,
                            ..EngineOptions::default()
                        },
                        &control,
                    )
                    .unwrap();
                let mut provider = float_map_join_unit_provider(page);
                for (index, row) in provider.series.iter_mut().enumerate() {
                    row.labels[0].1 = if index < 4 { b"a_total" } else { b"b_total" }.to_vec();
                    row.labels[1].1 = ((index % 4) / 2).to_string().into_bytes();
                    row.labels
                        .push((b"member".to_vec(), (index % 2).to_string().into_bytes()));
                }
                let report = compiled.collect_reported(&provider, request, &control);
                assert_eq!(
                    report.result.as_ref().unwrap().series.len(),
                    rows,
                    "{expression}"
                );
                if expression.starts_with("clamp_min(") {
                    assert!(report.annotations.is_empty());
                    let result = report.result.as_ref().unwrap();
                    assert_eq!(result.series.len(), 4);
                    for row in &*result.series {
                        assert_eq!(row.points.len(), 2);
                        for (index, point) in row.points.iter().enumerate() {
                            assert_eq!(point.time_ms, (index as i64 + 2) * 1000);
                            assert_eq!(float_bits(point), (index as f64 + 2.0).to_bits());
                        }
                    }
                    provider.assert_closed();
                }
                drop((report, compiled));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}
fn assert_source_page_failure(
    query: &CompiledQuery,
    mut input: FixtureProvider,
    request: QueryRequest,
    member: usize,
    page: usize,
    prior: u64,
) {
    input.series[member].source.fail_position = Some(page);
    let mut sink = RecordingSink::default();
    let report = query.execute_reported(&input, request, &Control::default(), &mut sink);
    assert!(
        matches!(&report.result,Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes==b"injected page failure")
    );
    assert_eq!(report.observations.output_samples, prior);
    assert!(sink.begun && sink.aborted && !sink.committed);
    report.assert_retained_callback_error_memory();
    input.assert_closed();
}
fn window_join_failures(function: &str, normalize_fold: bool) {
    let request = QueryRequest::Range {
        start_ms: 2000,
        end_ms: 3000,
        step_ms: 1000,
    };
    let _acquisitions = |input: &FixtureProvider| {
        input
            .series
            .iter()
            .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
            .collect::<Vec<_>>()
    };
    let provider = |page| {
        let mut input = float_map_join_unit_provider(page);
        for (index, row) in input.series.iter_mut().enumerate() {
            row.labels[0].1 = if index < 4 { b"a_total" } else { b"b_total" }.to_vec();
        }
        input
    };
    for page in [1, 17, 1024] {
        for (template, selected) in [
            ("clamp_min(rate(a_total[3s]),0) / on(instance) b_total", 5),
            (
                "abs(clamp_min(rate(a_total[3s]),-time())) / on(instance) b_total",
                5,
            ),
            ("a_total / on(instance) abs(rate(b_total[3s]))", 3),
            ("a_total / on(instance) (100*+rate(b_total[3s]))", 3),
        ] {
            let expression = if normalize_fold {
                template
                    .replace("rate(a_total[3s])", &format!("({function}(a_total[3s])*0)"))
                    .replace("rate(b_total[3s])", &format!("({function}(b_total[3s])*0)"))
            } else {
                template.replace("rate(", &format!("{function}("))
            };
            let engine = Engine::default();
            let control = Control::default();
            let mut options = EngineOptions::default();
            options.parser.experimental_functions = normalize_fold;
            let compiled = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            for outputs in [1, 2] {
                let input = provider(page);
                let mut sink = RecordingSink {
                    fail_after: Some(outputs),
                    ..RecordingSink::default()
                };
                let report = compiled.execute_reported(&input, request, &control, &mut sink);
                assert!(matches!(&report.result, Err(ExecutionError::Sink(bytes))
                    if &**bytes == b"sink failure"));
                assert!(sink.begun && sink.aborted && !sink.committed);
                assert_eq!(sink.chunks, outputs);
                assert_eq!(report.observations.output_samples, outputs as u64 - 1);
                report.assert_retained_callback_error_memory();
                input.assert_closed();
            }
            for target in [7, selected] {
                assert_source_page_failure(&compiled, provider(page), request, target, 0, 0);
                if page == 1 {
                    assert_source_page_failure(&compiled, provider(page), request, target, 2, 4);
                }
            }
            let input = provider(page);
            let report = compiled.collect_reported(&input, request, &control);
            let result = report.result.as_ref().unwrap();
            assert_eq!(result.series.len(), 4);
            for (index, row) in result.series.iter().enumerate() {
                assert_eq!(row.labels.0.len(), 1);
                assert_eq!(&*row.labels.0[0].name, b"instance");
                assert_eq!(&*row.labels.0[0].value, index.to_string().as_bytes());
                assert_eq!(row.points.len(), 2);
                for (tick, point) in row.points.iter().enumerate() {
                    assert_eq!(point.time_ms, (tick as i64 + 2) * 1000);
                    let OwnedValue::Float(value) = point.value else {
                        panic!("mapped rate join must return a float");
                    };
                    let expected: f64 = if selected == 5 { 0.0 } else { f64::INFINITY };
                    assert_eq!(value.to_bits(), expected.to_bits());
                }
            }
            assert_eq!(report.observations.output_samples, 8);
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                28
            );
            assert!(report.annotations.is_empty());
            input.assert_closed();
            drop((report, compiled));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn mapped_rate_join_preserves_cold_suffix_and_warm_selected_failures() {
    window_join_failures("rate", false);
}

#[test]
fn range_rate_joins_preserve_cold_suffix_and_warm_selected_failures() {
    for function in ["increase", "delta", "irate", "idelta"] {
        window_join_failures(function, false);
    }
}

#[test]
fn per_series_fold_joins_preserve_cold_suffix_and_warm_selected_failures() {
    for function in crate::frontend::functions::FUNCTIONS {
        if function.name != "absent_over_time"
            && matches!(
                RangeFunction::parse(function.name),
                Some(RangeFunction::Fold(_))
            )
        {
            window_join_failures(function.name, true);
        }
    }
}

#[test]
fn grouped_aggregate_joins_keep_cold_nonmember_and_warm_selected_errors() {
    let request = QueryRequest::Range {
        start_ms: 2000,
        end_ms: 3000,
        step_ms: 1000,
    };
    let provider = |page| {
        let mut input = float_map_join_unit_provider(page);
        for (index, row) in input.series.iter_mut().enumerate() {
            row.labels[0].1 = if index < 4 { b"a_total" } else { b"b_total" }.to_vec();
            row.labels[1].1 = ((index % 4) / 2).to_string().into_bytes();
            row.labels
                .push((b"member".to_vec(), (index % 2).to_string().into_bytes()));
        }
        input
    };
    let _acquisitions = |input: &FixtureProvider| {
        input
            .series
            .iter()
            .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
            .collect::<Vec<_>>()
    };
    for operator in [
        "sum", "avg", "count", "min", "max", "group", "stdvar", "stddev",
    ] {
        for (left_template, right_template, selected, window_side) in [
            (
                "{op} by(instance)({metric})",
                "{op} by(instance)({metric})",
                7,
                0,
            ),
            (
                "{op} without(member)(rate({metric}[3s]))",
                "{op} by(instance)({metric})",
                7,
                1,
            ),
            (
                "{op} by(instance)({metric})",
                "{op} without(member)(rate({metric}[3s]))",
                3,
                2,
            ),
            (
                "clamp_min({op} by(instance)(abs({metric})),0)",
                "clamp_min({op} by(instance)(abs({metric})),0)",
                7,
                0,
            ),
            (
                "sum by(instance)({op} by(instance,member)({metric}))",
                "sum by(instance)({op} by(instance,member)({metric}))",
                7,
                0,
            ),
        ] {
            let left = left_template
                .replace("{op}", operator)
                .replace("{metric}", "a_total");
            let right = right_template
                .replace("{op}", operator)
                .replace("{metric}", "b_total");
            let expression = format!("({left}+1) / on(instance) ({right}+1)");
            for page in [1, 17, 1024] {
                let engine = Engine::default();
                let control = Control::default();
                let compiled = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                for outputs in [1, 2] {
                    let input = provider(page);
                    let mut sink = RecordingSink {
                        fail_after: Some(outputs),
                        ..RecordingSink::default()
                    };
                    let report = compiled.execute_reported(&input, request, &control, &mut sink);
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Sink(bytes)) if &**bytes == b"sink failure")
                    );
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    assert_eq!(sink.chunks, outputs);
                    assert_eq!(report.observations.output_samples, outputs as u64 - 1);
                    report.assert_retained_callback_error_memory();
                    input.assert_closed();
                }
                for target in [7, selected] {
                    assert_source_page_failure(&compiled, provider(page), request, target, 0, 0);
                    if page == 1 {
                        assert_source_page_failure(
                            &compiled,
                            provider(page),
                            request,
                            target,
                            2,
                            2,
                        );
                    }
                }
                {
                    let input = provider(page);
                    let cancelled = Control::default();
                    let mut sink = RecordingSink {
                        cancel: Some(cancelled.cancellation.clone()),
                        ..RecordingSink::default()
                    };
                    let report = compiled.execute_reported(&input, request, &cancelled, &mut sink);
                    assert!(matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                            Interrupted::Cancelled
                        )))
                    ));
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    assert_eq!(sink.chunks, 2);
                    input.assert_closed();
                }
                let input = provider(page);
                let report = compiled.collect_reported(&input, request, &control);
                let result = report.result.as_ref().unwrap();
                let raw: f64 = match operator {
                    "sum" | "count" => 2.0,
                    "stdvar" | "stddev" => 0.0,
                    _ => 1.0,
                };
                let window: f64 = match operator {
                    "count" => 2.0,
                    "group" => 1.0,
                    _ => 0.0,
                };
                let expected: f64 = match window_side {
                    1 => (window + 1.0) / (raw + 1.0),
                    2 => (raw + 1.0) / (window + 1.0),
                    _ => 1.0,
                };
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), 2);
                assert_eq!(report.observations.output_samples, 4);
                for (ordinal, series) in result.series.iter().enumerate() {
                    assert_eq!(series.labels.0.len(), 1);
                    assert_eq!(&*series.labels.0[0].name, b"instance");
                    assert_eq!(&*series.labels.0[0].value, ordinal.to_string().as_bytes());
                    assert_eq!(series.points.len(), 2);
                    for (tick, point) in series.points.iter().enumerate() {
                        assert_eq!(point.time_ms, (tick as i64 + 2) * 1000);
                        assert!(
                            matches!(point.value, OwnedValue::Float(value) if value.to_bits() == expected.to_bits())
                        );
                    }
                }
                input.assert_closed();
                drop((report, compiled));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn completed_float_map_join_preserves_cold_pair_and_warm_selected_failures() {
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 3000,
        step_ms: 1000,
    };
    for page in [1, 17, 1024] {
        for (template, native, _direct) in [
            ("abs({x})", false, true),
            ("ceil({x})", false, true),
            ("round({x})", false, true),
            ("year({x})", false, true),
            ("round({x}, .5)", false, true),
            ("clamp_min({x}, 0)", false, true),
            ("clamp_max({x}, 4)", false, true),
            ("clamp({x}, 0, 4)", false, true),
            ("round(abs({x}), .5)", false, false),
            ("abs(({x}*1))", false, false),
            ("abs(timestamp(+{x}))", false, false),
            (
                "abs(label_join({x}, \"instance\", \"\", \"source\"))",
                false,
                false,
            ),
            ("abs(histogram_count({x}))", true, false),
            ("round(histogram_sum({x}), .5)", true, false),
            ("clamp(histogram_avg({x}), 0, Inf)", true, false),
            ("({x}*100)", false, false),
            ("(100*{x})", false, false),
            ("(-{x})", false, false),
            ("(+{x})", false, false),
            (
                "label_join({x}, \"instance\", \"\", \"source\")",
                false,
                false,
            ),
            ("timestamp(+{x})", false, false),
            ("histogram_count({x})", true, false),
            ("histogram_sum({x})", true, false),
            ("histogram_avg({x})", true, false),
        ] {
            for route in ["left", "right", "both"] {
                // A rewritten left identity keeps the existing right-side failure landmark distinct.
                if template.contains("label_join") && route != "left" {
                    continue;
                }
                let _bare_label = template.starts_with("label_join(");
                let left_wrapped = route != "right";
                let right_wrapped = route != "left";
                let left = if left_wrapped {
                    template.replace("{x}", "a")
                } else {
                    "a".into()
                };
                let right = if right_wrapped {
                    template.replace("{x}", "b")
                } else {
                    "b".into()
                };
                let provider = || {
                    let mut input = float_map_join_provider(page);
                    for (index, row) in input.series.iter_mut().enumerate() {
                        let source = [3, 1, 0, 2, 0, 2, 1, 3][index].to_string().into_bytes();
                        row.labels.push((b"source".to_vec(), source));
                        if native && ((index < 4 && left_wrapped) || (index >= 4 && right_wrapped))
                        {
                            row.source.sample = |index| crate::testing::samples::Sample {
                                time_ms: (index as i64 + 1) * 1000,
                                start_time_ms: 0,
                                value: crate::testing::samples::SampleValue::FloatHistogram(
                                    crate::histogram::FloatHistogram {
                                        count: 1.0,
                                        sum: 1.0,
                                        zero_count: 1.0,
                                        zero_threshold: 1.0,
                                        ..crate::histogram::FloatHistogram::default()
                                    },
                                ),
                            };
                        }
                    }
                    input
                };
                let expression = format!("{left} / on(instance) {right}");
                let engine = Engine::default();
                let control = Control::default();
                let compiled = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                for (phase, target) in [("none", 0), ("left", 2), ("right", 7)] {
                    let mut input = provider();
                    if phase != "none" {
                        input.series[target].source.fail_page = Some(0);
                    }
                    let mut sink = RecordingSink::default();
                    let report = compiled.execute_reported(&input, request, &control, &mut sink);
                    if phase == "none" {
                        report.result.as_ref().unwrap();
                        assert!(sink.committed && !sink.aborted);
                        assert_eq!(sink.chunks, 12);
                        assert_eq!(report.observations.output_samples, 12);
                        assert_eq!(
                            report
                                .observations
                                .statistics
                                .samples
                                .total_queryable_samples,
                            // Native histogram samples use the pinned eleven-unit weight.
                            12 * (if native && left_wrapped { 11 } else { 1 }
                                + if native && right_wrapped { 11 } else { 1 })
                        );
                    } else {
                        assert!(
                            matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                        );
                        assert!(sink.begun && sink.aborted && !sink.committed);
                        assert_eq!(sink.chunks, 0);
                        assert_eq!(report.observations.output_samples, 0);
                        report.assert_retained_callback_error_memory();
                    }
                    assert!(report.annotations.is_empty());
                    input.assert_closed();
                    drop(report);
                }
                drop(compiled);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn completed_float_map_join_preserves_empty_populated_empty_scopes_and_nan_presence() {
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 3000,
        step_ms: 1000,
    };
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for (expression, expected) in [
                (
                    "round(clamp(a, 0, .5-(time()-2)^2), .5) / on(instance) b",
                    [(2000, 0.5)].as_slice(),
                ),
                (
                    "round(clamp(a, NaN, .5-(time()-2)^2), .5) > bool on(instance) b",
                    [(1000, 0.0), (2000, 0.0), (3000, 0.0)].as_slice(),
                ),
                (
                    "clamp(a, 0, .5-(time()-2)^2) / on(instance) b",
                    [(2000, 0.5)].as_slice(),
                ),
                (
                    "clamp(a, NaN, .5-(time()-2)^2) > bool on(instance) b",
                    [(1000, 0.0), (2000, 0.0), (3000, 0.0)].as_slice(),
                ),
                (
                    "clamp(a, 0, NaN) > bool on(instance) b",
                    [(1000, 0.0), (2000, 0.0), (3000, 0.0)].as_slice(),
                ),
                (
                    "(a > .5+(time()-2)^2) / on(instance) b",
                    [(2000, 1.0)].as_slice(),
                ),
                (
                    "((.5+(time()-2)^2) < a) / on(instance) b",
                    [(2000, 1.0)].as_slice(),
                ),
                (
                    "(a > bool .5+(time()-2)^2) / on(instance) b",
                    [(1000, 0.0), (2000, 1.0), (3000, 0.0)].as_slice(),
                ),
                (
                    "((.5+(time()-2)^2) < bool a) / on(instance) b",
                    [(1000, 0.0), (2000, 1.0), (3000, 0.0)].as_slice(),
                ),
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let input = float_map_join_unit_provider(page);
                let compiled = engine
                    .compile(expression.as_bytes(), options(delayed), &control)
                    .unwrap();
                let report = compiled.collect_reported(&input, request, &control);
                let output = report.result.as_ref().unwrap();
                assert_eq!(output.series.len(), 4, "{expression} page{page}");
                for (id, row) in output.series.iter().enumerate() {
                    assert_eq!(row.labels.0.len(), 1);
                    assert_eq!(&*row.labels.0[0].name, b"instance");
                    assert_eq!(&*row.labels.0[0].value, id.to_string().as_bytes());
                    assert_eq!(row.points.len(), expected.len());
                    for (point, &(time_ms, value)) in row.points.iter().zip(expected) {
                        assert_eq!(point.time_ms, time_ms);
                        let OwnedValue::Float(actual) = point.value else {
                            panic!("{expression} must emit a float");
                        };
                        assert_eq!(actual.to_bits(), f64::to_bits(value), "{expression}");
                    }
                }
                assert_eq!(
                    report.observations.output_samples,
                    4 * expected.len() as u64
                );
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    24
                );
                assert!(report.annotations.is_empty());
                input.assert_closed();
                drop((report, compiled));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn completed_float_map_join_preserves_faults_across_empty_scope_replacement() {
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 3000,
        step_ms: 1000,
    };
    for page in [1, 17, 1024] {
        for expression in [
            "clamp(a, 0, .5-(time()-2)^2) / on(instance) b",
            "round(clamp(a, 0, .5-(time()-2)^2), .5) / on(instance) b",
            "(a > .5+(time()-2)^2) / on(instance) b",
            "((.5+(time()-2)^2) < a) / on(instance) b",
        ] {
            let engine = Engine::default();
            let control = Control::default();
            let compiled = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            for fail_after in [Some(1), Some(4), None] {
                let input = float_map_join_unit_provider(page);
                let mut sink = RecordingSink {
                    fail_after,
                    ..RecordingSink::default()
                };
                let report = compiled.execute_reported(&input, request, &control, &mut sink);
                if let Some(outputs) = fail_after {
                    assert!(matches!(&report.result, Err(ExecutionError::Sink(bytes))
                    if &**bytes == b"sink failure"));
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    assert_eq!(sink.chunks, outputs);
                    assert_eq!(report.observations.output_samples, outputs as u64 - 1);
                } else {
                    report.result.as_ref().unwrap();
                    assert!(sink.committed && !sink.aborted);
                    assert_eq!(sink.chunks, 4);
                    assert_eq!(report.observations.output_samples, 4);
                }
                assert!(report.annotations.is_empty());
                report.assert_retained_callback_error_memory();
                input.assert_closed();
                drop(report);
            }
            for target in [2, 7] {
                assert_source_page_failure(
                    &compiled,
                    float_map_join_unit_provider(page),
                    request,
                    target,
                    0,
                    0,
                );
                if page == 1 {
                    assert_source_page_failure(
                        &compiled,
                        float_map_join_unit_provider(page),
                        request,
                        target,
                        2,
                        4,
                    );
                }
            }
            drop(compiled);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn nested_sort_prefix_preserves_preparation_reset_suffix_and_selected_failures() {
    fn provider(page: usize) -> FixtureProvider {
        fn sample(value: f64) -> crate::testing::samples::Sample {
            crate::testing::samples::Sample {
                time_ms: 1000,
                start_time_ms: 0,
                value: crate::testing::samples::SampleValue::Float(value),
            }
        }
        let values: [fn(usize) -> crate::testing::samples::Sample; 4] = [
            |_| sample(2.0),
            |_| sample(4.0),
            |_| sample(1.0),
            |_| sample(3.0),
        ];
        let mut input = FixtureProvider::new(1, page, 4);
        for (series, generator) in input.series.iter_mut().zip(values) {
            series.source.sample = generator;
            series.source.counters = Default::default();
        }
        input
    }
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 1001,
        step_ms: 1000,
    };
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let control = Control::default();
        let compiled = engine
            .compile(
                b"abs(sort(counter_total))",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        for (phase, target) in [("none", 0), ("first", 2), ("suffix", 3)] {
            let mut input = provider(page);
            if phase != "none" {
                input.series[target].source.fail_page = Some(0);
            }
            let account = compiled.execution_accounting();
            let mut sink = RecordingSink::default();
            let mut report =
                compiled.execute_reported_in(&input, request, &control, &mut sink, &account);
            if phase == "none" {
                report.result.as_ref().unwrap();
                assert!(sink.begun && sink.committed && !sink.aborted);
                assert_eq!(sink.chunks, 5);
                assert_eq!(report.observations.output_samples, 4);
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    4
                );
                let output = compiled.collect_reported(&provider(page), request, &control);
                let result = output.result.as_ref().unwrap();
                assert_eq!(result.series.len(), 4);
                for ((row, value), id) in
                    result.series.iter().zip([2.0_f64, 4.0, 1.0, 3.0]).zip(0..4)
                {
                    assert_eq!(row.labels.0.len(), 2);
                    assert_eq!(&*row.labels.0[0].name, b"instance");
                    assert_eq!(&*row.labels.0[0].value, id.to_string().as_bytes());
                    assert_eq!(&*row.labels.0[1].name, b"job");
                    assert_eq!(&*row.labels.0[1].value, b"worker");
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 1000);
                    assert_eq!(float_bits(&row.points[0]), value.to_bits());
                }
            } else {
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                );
                assert!(sink.begun && sink.aborted && !sink.committed);
                assert_eq!(report.observations.output_samples, 0);
                drop(std::mem::take(&mut report.annotations));
                report.observations = account.snapshot();
                report.assert_retained_callback_error_memory();
            }
            input.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
        drop(compiled);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn completed_sort_emission_preserves_first_suffix_and_warm_selected_failures() {
    for page in [1, 17, 1024] {
        for descending in [false, true] {
            for phase in ["none", "suffix", "selected"] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(3, page, 43);
                for (index, series) in provider.series.iter_mut().enumerate() {
                    series.labels[1].1 = format!("{index:02}").into_bytes();
                    series.labels.push((
                        b"order".to_vec(),
                        format!("{:02}", if descending { 42 - index } else { index }).into_bytes(),
                    ));
                    series.source.counters = Default::default();
                }
                if phase == "selected" && page > 1 {
                    continue;
                }
                if phase != "none" {
                    provider.series[42].source.fail_position =
                        Some(usize::from(phase == "selected"));
                }
                let expression = if descending {
                    b"sort_by_label_desc(counter_total,\"order\")".as_slice()
                } else {
                    b"sort_by_label(counter_total,\"order\")".as_slice()
                };
                let mut options = EngineOptions::default();
                options.parser.experimental_functions = true;
                let query = engine.compile(expression, options, &control).unwrap();
                let mut sink = RecordingSink::default();
                let account = query.execution_accounting();
                let mut report = query.execute_reported_in(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                    &control,
                    &mut sink,
                    &account,
                );
                if phase == "none" {
                    report.result.as_ref().unwrap();
                    assert!(sink.committed && !sink.aborted);
                    assert_eq!(sink.chunks, 130);
                    assert_eq!(report.annotations.len(), 1);
                    assert_eq!(report.observations.output_samples, 129);
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        129
                    );
                } else {
                    assert!(matches!(
                        &report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(
                            StorageError::Provider(bytes)
                        ))) if &**bytes == b"injected page failure"
                    ));
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    let preceding = if phase == "selected" { 43 } else { 0 };
                    assert_eq!(sink.chunks, preceding);
                    assert_eq!(report.observations.output_samples, preceding as u64);
                    drop(std::mem::take(&mut report.annotations));
                    report.observations = account.snapshot();
                    report.assert_retained_callback_error_memory();
                }
                println!(
                    "{{\"sort_emit_phase\":\"{phase}\",\"descending\":{descending},\"page_size\":{page},\"chunks\":{},\"first_acquisitions\":{},\"last_acquisitions\":{}}}",
                    sink.chunks,
                    provider.series[0]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    provider.series[42]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed)
                );
                provider.assert_closed();
                drop((report, query));
                account.snapshot().assert_memory_released();
                drop(account);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn sort_child_and_comparator_failures_precede_pending_duplicate_publication() {
    for page in [1, 17, 1024] {
        for function in ["sort", "sort_desc", "sort_by_label", "sort_by_label_desc"] {
            for phase in ["distinct-alias", "duplicate", "scan"] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(1, page, 43);
                for (index, series) in provider.series.iter_mut().enumerate() {
                    let value = if index < 2 {
                        crate::testing::test_storage::FULL_LABEL_HASH_COLLISION_VALUES
                            [if phase == "distinct-alias" { index } else { 0 }]
                        .to_vec()
                    } else {
                        format!("unique{index}").into_bytes()
                    };
                    series.labels = vec![(b"a".to_vec(), value)];
                    // Separate counters establish each source's actual acquisition phase.
                    series.source.counters = Default::default();
                }
                // A point failure in the last child must beat a pending sort-output duplicate.
                if phase == "scan" {
                    provider.series[42].source.fail_position = Some(0);
                }
                let expression = if function.contains("by_label") {
                    format!("{function}({{a=~\".+\"}},\"a\")")
                } else {
                    format!("{function}({{a=~\".+\"}})")
                };
                let mut settings = EngineOptions::default();
                settings.parser.experimental_functions = true;
                let query = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let mut sink = RecordingSink::default();
                let report = query.execute_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 1000 },
                    &control,
                    &mut sink,
                );
                if phase == "distinct-alias" {
                    assert!(report.result.is_ok());
                    assert_eq!(report.observations.output_samples, 43);
                    assert!(sink.committed && !sink.aborted);
                } else {
                    if phase == "duplicate" {
                        assert!(is_duplicate(report.result.as_ref().unwrap_err()));
                    } else {
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(bytes)
                            ))) if &**bytes == b"injected page failure"
                        ));
                    }
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    assert_eq!(report.observations.output_samples, 0);
                    report.assert_retained_callback_error_memory();
                }
                // Sorting uses current-tick values. Each reached child has exactly one point.
                for (i, series) in provider.series.iter().enumerate() {
                    assert_eq!(
                        series
                            .source
                            .counters
                            .samples_returned
                            .load(Ordering::Relaxed),
                        usize::from(phase != "scan" || i != 42)
                    );
                }
                assert!(report.annotations.is_empty());
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn empty_raw_matrices_and_passthroughs_do_not_replay_a_missing_clock() {
    // Pinned engine.go:2316,2515 skips every range body on an empty roster. At equal endpoints
    // rangeEval returns the first callback result (1578-1593), including timestamp (2728).
    let raw = "predict_linear(m[1ms],time())";
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let provider = FixtureProvider::new(0, page, 0);
            for source in [
                raw.to_owned(),
                format!("-({raw})"),
                format!("label_join({raw},\"x\",\"-\",\"id\")"),
                format!("label_replace({raw},\"x\",\"y\",\"x\",\".*\")"),
                format!("abs({raw})"),
                format!("scalar({raw})"),
                "timestamp(m)".to_owned(),
            ] {
                let scalar = source.starts_with("scalar(");
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let (result, observations) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 0,
                            end_ms: 0,
                            step_ms: i64::MAX,
                        },
                        &control,
                    )
                    .unwrap();
                assert!(result.annotations.is_empty(), "{source}");
                assert_eq!(result.series.len(), usize::from(scalar), "{source}");
                if scalar {
                    assert_eq!(result.series[0].points.len(), 1);
                    assert_eq!(result.series[0].points[0].time_ms, 0);
                    assert_eq!(
                        float_bits(&result.series[0].points[0]),
                        0x7ff8_0000_0000_0001
                    );
                }
                assert_eq!(
                    observations.memory[MemoryKind::Workspace as usize].current,
                    0
                );
                provider.assert_closed();
            }
            drop(provider);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn anchored_transition_history_keeps_constant_workspace_and_linear_raw_work() {
    for (source, changes) in [
        (b"changes(counter_total[200000s] anchored)".as_slice(), true),
        (b"resets(counter_total[200000s] anchored)".as_slice(), false),
    ] {
        let mut prior = None;
        for count in [1024, 100_000] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(count, 1, 1);
            let mut settings = EngineOptions::default();
            settings.parser.extended_range_selectors = true;
            let query = engine.compile(source, settings, &control).unwrap();
            let request = QueryRequest::Instant {
                time_ms: count as i64 * 1000,
            };
            let report = query.collect_reported(&provider, request, &control);
            let output = report.result.as_ref().unwrap();
            assert_eq!(output.series.len(), 1);
            assert_eq!(output.series[0].points.len(), 1);
            assert_eq!(
                float_bits(&output.series[0].points[0]),
                (if changes { (count - 1) as f64 } else { 0.0 }).to_bits()
            );
            let workspace = report.observations.memory[MemoryKind::Workspace as usize];
            assert_eq!(workspace.current, 0);
            if let Some((peak, work)) = prior {
                assert_eq!(workspace.peak, peak);
                assert!(report.observations.work <= work * 100);
            }
            prior = Some((workspace.peak, report.observations.work));
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .peak
                    .load(Ordering::Relaxed),
                1
            );
            provider.assert_closed();
            drop(report);
            if count == 100_000 {
                let account = query.execution_accounting();
                // The history spans multiple pages. Cancel while acquiring its second page.
                provider.series[0].source.cancel_position = Some(1);
                let report = query.collect_reported_in(&provider, request, &control, &account);
                assert!(matches!(
                    &report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Interrupted(Interrupted::Cancelled)
                    )))
                ));
                provider.assert_closed();
                drop(report);
                account.snapshot().assert_memory_released();
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn anchored_transition_folds_select_one_anchor_across_widened_pages() {
    fn sample(index: usize) -> crate::testing::samples::Sample {
        let (time_ms, value) = [
            (-2500, 9.0),
            (-2000, 8.0),
            (-1000, 5.0),
            (0, 2.0),
            (1000, 3.0),
        ][index];
        crate::testing::samples::Sample {
            time_ms,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(value),
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for count in [3, 5] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(count, page, 1);
                provider.series[0].source.sample = sample;
                provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
                let mut settings = options(delayed);
                settings.parser.extended_range_selectors = true;
                settings.lookback_ms = 1500;
                for (source, values) in [
                    (b"changes(m[1s] anchored)".as_slice(), [1.0, 1.0, 1.0]),
                    (b"resets(m[1s] anchored)".as_slice(), [1.0, 1.0, 0.0]),
                ] {
                    let query = engine.compile(source, settings, &control).unwrap();
                    for request in [
                        QueryRequest::Instant { time_ms: 0 },
                        QueryRequest::Range {
                            start_ms: 0,
                            end_ms: 1000,
                            step_ms: 500,
                        },
                    ] {
                        let (output, _) = query.collect(&provider, request, &control).unwrap();
                        if count == 3 {
                            assert!(output.series.is_empty());
                        } else {
                            assert_eq!(output.series.len(), 1);
                            let points = &output.series[0].points;
                            let expected = if matches!(request, QueryRequest::Instant { .. }) {
                                &values[..1]
                            } else {
                                &values[..]
                            };
                            assert_eq!(points.len(), expected.len());
                            for (point, &value) in points.iter().zip(expected) {
                                assert_eq!(float_bits(point), f64::to_bits(value));
                            }
                        }
                        assert!(output.annotations.is_empty());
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
fn extended_rates_preserve_boundary_interpolation_and_reset_correction() {
    fn sample(index: usize) -> crate::testing::samples::Sample {
        let (time_ms, value) = [
            (-2500, 9.0),
            (-2000, 8.0),
            (-1000, 5.0),
            (0, 2.0),
            (1000, 3.0),
        ][index];
        crate::testing::samples::Sample {
            time_ms,
            start_time_ms: -3000,
            value: crate::testing::samples::SampleValue::Float(value),
        }
    }
    fn native(index: usize) -> crate::testing::samples::Sample {
        let mut sample = sample(index);
        let crate::testing::samples::SampleValue::Float(value) = sample.value else {
            unreachable!()
        };
        sample.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram {
                count: value,
                sum: value,
                zero_count: value,
                reset_hint: if (1..4).contains(&index) {
                    crate::histogram::COUNTER_RESET
                } else {
                    crate::histogram::NOT_RESET
                },
                ..crate::histogram::FloatHistogram::default()
            },
        );
        sample
    }
    for page_size in [1, 17, 1024] {
        for histograms in [false, true] {
            for delayed in [false, true] {
                for smoothed in [false, true] {
                    let mut settings = EngineOptions::default();
                    settings.parser.extended_range_selectors = true;
                    settings.lookback_ms = 1500;
                    settings.start_timestamps = true;
                    settings.delayed_name_removal = delayed;
                    for function in ["rate", "increase", "delta"] {
                        let source = format!(
                            "{function}(counter_total[1s] {})",
                            if smoothed { "smoothed" } else { "anchored" }
                        );
                        let expected: [f64; 3] = match (function, smoothed) {
                            ("delta", false) => [-3.0, -3.0, 1.0],
                            ("delta", true) => [-3.0, -1.0, 1.0],
                            (_, false) => [2.0, 2.0, 1.0],
                            (_, true) => [2.0, 1.5, 1.0],
                        };
                        let engine = Engine::default();
                        let control = Control::default();
                        let mut provider = FixtureProvider::new(5, page_size, 1);
                        provider.series[0].source.sample = if histograms { native } else { sample };
                        let query = engine
                            .compile(source.as_bytes(), settings, &control)
                            .unwrap();
                        let (output, _) = query
                            .collect(
                                &provider,
                                QueryRequest::Range {
                                    start_ms: 0,
                                    end_ms: 1000,
                                    step_ms: 500,
                                },
                                &control,
                            )
                            .unwrap();
                        assert_eq!(output.series.len(), 1, "{source}");
                        let points = &output.series[0].points;
                        assert_eq!(points.len(), expected.len(), "{source}");
                        for (index, (point, value)) in points.iter().zip(expected).enumerate() {
                            assert_eq!(point.time_ms, index as i64 * 500);
                            match &point.value {
                                OwnedValue::Float(actual) => {
                                    assert!(!histograms);
                                    assert_eq!(actual.to_bits(), value.to_bits(), "{source}");
                                }
                                OwnedValue::Histogram(actual) => {
                                    assert!(histograms);
                                    let actual = actual.as_ref();
                                    assert_eq!(actual.count.to_bits(), value.to_bits(), "{source}");
                                    assert_eq!(actual.sum.to_bits(), value.to_bits(), "{source}");
                                    assert_eq!(
                                        actual.zero_count.to_bits(),
                                        value.to_bits(),
                                        "{source}"
                                    );
                                    assert_eq!(actual.reset_hint, crate::histogram::GAUGE);
                                }
                            }
                        }
                        provider.assert_closed();
                        drop(output);
                        drop(query);
                        engine.accounting.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
}

#[test]
fn bare_smoothed_selectors_preserve_interpolation_and_direct_clock_delegation() {
    fn sample(index: usize) -> crate::testing::samples::Sample {
        let (time_ms, value) = [(-1500, 10.0), (-500, 5.0), (500, 2.0), (1500, 4.0)][index];
        crate::testing::samples::Sample {
            time_ms,
            start_time_ms: -2000,
            value: crate::testing::samples::SampleValue::Float(value),
        }
    }
    fn native(index: usize) -> crate::testing::samples::Sample {
        let mut sample = sample(index);
        let crate::testing::samples::SampleValue::Float(value) = sample.value else {
            unreachable!()
        };
        sample.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram {
                count: value,
                sum: value,
                zero_count: value,
                reset_hint: if (1..3).contains(&index) {
                    crate::histogram::COUNTER_RESET
                } else {
                    crate::histogram::NOT_RESET
                },
                ..crate::histogram::FloatHistogram::default()
            },
        );
        sample
    }
    fn gauge(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native(index);
        let crate::testing::samples::SampleValue::FloatHistogram(value) = &mut sample.value else {
            unreachable!()
        };
        value.reset_hint = crate::histogram::GAUGE;
        sample
    }
    for page_size in [1, 17, 1024] {
        for mode in 0..3 {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(4, page_size, 1);
            provider.series[0].source.sample = match mode {
                0 => sample,
                1 => native,
                _ => gauge,
            };
            let mut settings = EngineOptions::default();
            settings.parser.extended_range_selectors = true;
            settings.lookback_ms = 1500;
            settings.start_timestamps = true;
            settings.parser.experimental_functions = true;
            let cases: [(&[u8], [f64; 3]); 4] = [
                (
                    b"counter_total smoothed".as_slice(),
                    if mode == 1 {
                        [1.0, 2.0, 3.0]
                    } else {
                        [3.5, 2.0, 3.0]
                    },
                ),
                (b"timestamp(counter_total smoothed)", [-0.5, 0.5, 0.5]),
                (b"timestamp(abs(counter_total smoothed))", [0.0, 0.5, 1.0]),
                (b"start_timestamp(counter_total smoothed)", [-2.0; 3]),
            ];
            for (source, expected) in cases {
                if mode != 0 && source == b"timestamp(abs(counter_total smoothed))" {
                    continue;
                }
                let query = engine.compile(source, settings, &control).unwrap();
                let (output, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 0,
                            end_ms: 1000,
                            step_ms: 500,
                        },
                        &control,
                    )
                    .unwrap();
                assert!(output.annotations.is_empty());
                assert_eq!(output.series.len(), 1, "{source:?}");
                let row = &output.series[0];
                assert_eq!(row.points.len(), 3, "{source:?}");
                if source == b"counter_total smoothed" {
                    assert!(row.labels.0.iter().any(|label| {
                        &*label.name == b"__name__" && &*label.value == b"counter_total"
                    }));
                }
                for (index, (point, expected)) in row.points.iter().zip(expected).enumerate() {
                    assert_eq!(point.time_ms, index as i64 * 500);
                    match &point.value {
                        OwnedValue::Float(value) => {
                            assert_eq!(value.to_bits(), expected.to_bits(), "{source:?}");
                        }
                        OwnedValue::Histogram(value) => {
                            assert_eq!(source, b"counter_total smoothed");
                            let value = value.as_ref();
                            assert_eq!(value.count.to_bits(), expected.to_bits());
                            assert_eq!(value.sum.to_bits(), expected.to_bits());
                            assert_eq!(value.zero_count.to_bits(), expected.to_bits());
                        }
                    }
                }
                provider.assert_closed();
                drop(output);
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
            for source in [
                b"(counter_total @ 0 smoothed)[1s:500ms]".as_slice(),
                b"counter_total @ 0 smoothed[1s:500ms]",
            ] {
                let query = engine.compile(source, settings, &control).unwrap();
                let (output, _) = query
                    .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                    .unwrap();
                let expected: f64 = if mode == 1 { 1.0 } else { 3.5 };
                assert_eq!(output.series.len(), 1);
                assert_eq!(output.series[0].points.len(), 2);
                for (index, point) in output.series[0].points.iter().enumerate() {
                    assert_eq!(point.time_ms, (index as i64 + 1) * 500);
                    match &point.value {
                        OwnedValue::Float(value) => {
                            assert_eq!(value.to_bits(), expected.to_bits())
                        }
                        OwnedValue::Histogram(value) => {
                            assert_eq!(value.as_ref().count.to_bits(), expected.to_bits());
                        }
                    }
                }
                provider.assert_closed();
                drop(output);
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn bare_smoothed_history_keeps_constant_workspace_and_releases_cancelled_queries() {
    fn native(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        let value = index as f64 + 1.0;
        sample.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram {
                count: value,
                sum: value,
                zero_count: value,
                reset_hint: crate::histogram::NOT_RESET,
                ..crate::histogram::FloatHistogram::default()
            },
        );
        sample
    }
    for page_size in [1, 1024] {
        for histograms in [false, true] {
            let mut prior = None;
            for count in [1024, 100_000] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(count, page_size, 1);
                if histograms {
                    provider.series[0].source.sample = native;
                }
                let mut settings = EngineOptions::default();
                settings.parser.extended_range_selectors = true;
                settings.lookback_ms = 200_000_000;
                let query = engine
                    .compile(b"counter_total smoothed", settings, &control)
                    .unwrap();
                let request = QueryRequest::Instant {
                    time_ms: (count as i64 + 1) * 1000,
                };
                let report = query.collect_reported(&provider, request, &control);
                let output = report.result.as_ref().unwrap();
                assert_eq!(output.series.len(), 1);
                assert_eq!(output.series[0].points.len(), 1);
                let expected = (count as f64).to_bits();
                match &output.series[0].points[0].value {
                    OwnedValue::Float(value) => {
                        assert!(!histograms);
                        assert_eq!(value.to_bits(), expected);
                    }
                    OwnedValue::Histogram(value) => {
                        assert!(histograms);
                        let value = value.as_ref();
                        assert_eq!(value.count.to_bits(), expected);
                        assert_eq!(value.sum.to_bits(), expected);
                        assert_eq!(value.zero_count.to_bits(), expected);
                        assert_eq!(value.reset_hint, crate::histogram::UNKNOWN_RESET);
                    }
                }
                let workspace = report.observations.memory[MemoryKind::Workspace as usize];
                assert_eq!(workspace.current, 0);
                if let Some((peak, work)) = prior {
                    assert_eq!(
                        workspace.peak, peak,
                        "page={page_size}, native={histograms}"
                    );
                    assert!(report.observations.work <= work * 100);
                }
                prior = Some((workspace.peak, report.observations.work));
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    1
                );
                provider.assert_closed();
                drop(report);
                if count == 100_000 {
                    let account = query.execution_accounting();
                    // The history spans multiple pages. Cancel while acquiring its second page.
                    provider.series[0].source.cancel_position = Some(1);
                    let report = query.collect_reported_in(&provider, request, &control, &account);
                    assert!(matches!(
                        &report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(
                            StorageError::Interrupted(Interrupted::Cancelled)
                        )))
                    ));
                    provider.assert_closed();
                    drop(report);
                    account.snapshot().assert_memory_released();
                }
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn bare_smoothed_mixed_warnings_survive_empty_rows_and_derived_parents() {
    fn sample(index: usize) -> crate::testing::samples::Sample {
        let value = (index + 1) as f64;
        crate::testing::samples::Sample {
            time_ms: index as i64 * 1000 - 1500,
            start_time_ms: 0,
            value: if index.is_multiple_of(2) {
                crate::testing::samples::SampleValue::Float(value)
            } else {
                crate::testing::samples::SampleValue::FloatHistogram(
                    crate::histogram::FloatHistogram {
                        count: value,
                        sum: value,
                        zero_count: value,
                        reset_hint: crate::histogram::NOT_RESET,
                        ..crate::histogram::FloatHistogram::default()
                    },
                )
            },
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(4, page, 1);
            provider.series[0].source.sample = sample;
            let mut settings = options(delayed);
            settings.parser.extended_range_selectors = true;
            settings.lookback_ms = 1500;
            for source in [
                b"counter_total smoothed".as_slice(),
                b"abs(counter_total smoothed)",
                b"scalar(abs(counter_total smoothed))",
                b"(counter_total smoothed)[1s:500ms]",
                b"sum_over_time(counter_total smoothed[1s:500ms])",
            ] {
                let query = engine.compile(source, settings, &control).unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 0 },
                    &control,
                );
                let output = report.result.as_ref().unwrap();
                let notes: Vec<_> = report.annotations.iter().collect();
                assert_eq!(notes.len(), 1, "{source:?}");
                assert_eq!(
                    notes[0].kind,
                    crate::model::annotations::AnnotationKind::MixedFloatsHistograms
                );
                if source == b"scalar(abs(counter_total smoothed))" {
                    assert!(output.series.is_empty());
                    let (time, value) = output.scalar.unwrap();
                    assert_eq!(time, 0);
                    assert_eq!(value.to_bits(), 0x7ff8_0000_0000_0001);
                } else {
                    assert!(output.series.is_empty(), "{source:?}");
                }
                provider.assert_closed();
                drop(report);
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn extended_matrices_stream_history_with_constant_workspace_and_abort_partial_output() {
    for page in [1, 1024] {
        for source in [
            b"counter_total[200000s] anchored".as_slice(),
            b"counter_total[200000s] smoothed",
        ] {
            let mut prior = None;
            for count in [1024, 100_000] {
                let engine = Engine::default();
                let control = Control::default();
                let provider = FixtureProvider::new(count, page, 1);
                let mut settings = EngineOptions::default();
                settings.parser.extended_range_selectors = true;
                settings.lookback_ms = 1000;
                let query = engine.compile(source, settings, &control).unwrap();
                let request = QueryRequest::Instant {
                    time_ms: (count as i64 + 1) * 1000,
                };
                let mut sink = RecordingSink::default();
                let report = query.execute_reported(&provider, request, &control, &mut sink);
                assert!(report.result.is_ok(), "{source:?}");
                assert!(report.annotations.is_empty());
                assert!(sink.begun && sink.committed && !sink.aborted);
                assert_eq!(sink.chunks, count + 2);
                assert_eq!(report.observations.output_samples, (count + 2) as u64);
                let peaks = [
                    MemoryKind::Workspace,
                    MemoryKind::ProviderHeld,
                    MemoryKind::BorrowedView,
                ]
                .map(|kind| {
                    let memory = report.observations.memory[kind as usize];
                    assert_eq!(memory.current, 0);
                    memory.peak
                });
                if let Some((prior_peaks, work)) = prior {
                    assert_eq!(peaks, prior_peaks, "{source:?}, page {page}");
                    assert!(report.observations.work <= work * 100);
                }
                prior = Some((peaks, report.observations.work));
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    1
                );
                provider.assert_closed();
                drop(report);
                if count == 100_000 {
                    for fail in [false, true] {
                        let control = Control::default();
                        let mut sink = RecordingSink {
                            fail_after: fail.then_some(2),
                            cancel: (!fail).then(|| control.cancellation.clone()),
                            ..RecordingSink::default()
                        };
                        let report =
                            query.execute_reported(&provider, request, &control, &mut sink);
                        if fail {
                            assert!(matches!(&report.result,
                                Err(ExecutionError::Sink(message)) if &**message == b"sink failure"
                            ));
                        } else {
                            assert!(matches!(
                                report.result,
                                Err(ExecutionError::Evaluation(
                                    EvaluationError::Interrupted(Interrupted::Cancelled)
                                        | EvaluationError::Storage(StorageError::Interrupted(
                                            Interrupted::Cancelled
                                        ))
                                ))
                            ));
                        }
                        assert_eq!(sink.chunks, 2);
                        assert!(sink.begun && sink.aborted && !sink.committed);
                        provider.assert_closed();
                        drop((report, sink, control));
                    }
                }
                drop((query, sink, control));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn extended_matrices_preserve_scalar_boundaries_and_histogram_error_phases() {
    fn sample(index: usize) -> crate::testing::samples::Sample {
        let (time_ms, value) = [(-1500, 10.0), (-500, 5.0), (500, 2.0), (1500, 4.0)][index];
        crate::testing::samples::Sample {
            time_ms,
            start_time_ms: -2000,
            value: crate::testing::samples::SampleValue::Float(value),
        }
    }
    fn native(index: usize) -> crate::testing::samples::Sample {
        let mut sample = sample(index);
        sample.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram {
                count: 1.0,
                sum: 1.0,
                zero_count: 1.0,
                ..crate::histogram::FloatHistogram::default()
            },
        );
        sample
    }
    fn stale(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native(index);
        let crate::testing::samples::SampleValue::FloatHistogram(value) = &mut sample.value else {
            unreachable!()
        };
        value.sum = f64::from_bits(crate::model::value::STALE_NAN_BITS);
        sample
    }
    type MatrixCase<'a> = (&'a [u8], &'a [(i64, f64)]);
    let cases: &[MatrixCase<'_>] = &[
        (
            b"counter_total[1s] anchored",
            &[(-1000, 10.0), (-500, 5.0), (0, 5.0)],
        ),
        (
            b"counter_total[1s] smoothed",
            &[(-1000, 7.5), (-500, 5.0), (0, 3.5)],
        ),
        (b"counter_total[0.0005] smoothed", &[(0, 3.5), (0, 3.5)]),
    ];
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let control = Control::default();
        let mut provider = FixtureProvider::new(4, page, 1);
        provider.series[0].source.sample = sample;
        let mut settings = EngineOptions::default();
        settings.parser.extended_range_selectors = true;
        settings.lookback_ms = 1500;
        for (source, expected) in cases {
            let query = engine.compile(source, settings, &control).unwrap();
            let (output, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 0 }, &control)
                .unwrap();
            assert_eq!(output.series.len(), 1, "{source:?}");
            assert!(output.annotations.is_empty());
            let points = &output.series[0].points;
            assert_eq!(points.len(), expected.len(), "{source:?}");
            for (point, (time, value)) in points.iter().zip(*expected) {
                assert_eq!(point.time_ms, *time);
                assert_eq!(float_bits(point), value.to_bits(), "{source:?}");
            }
            provider.assert_closed();
            drop(output);
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
        for generator in [
            native as fn(usize) -> crate::testing::samples::Sample,
            stale,
        ] {
            provider.series[0].source.sample = generator;
            for (source, expected) in [
                (
                    b"counter_total[1s] anchored".as_slice(),
                    b"anchored modifier is not supported with histograms".as_slice(),
                ),
                (
                    b"counter_total[1s] smoothed".as_slice(),
                    b"smoothed modifier is not supported with histograms".as_slice(),
                ),
            ] {
                let query = engine.compile(source, settings, &control).unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 0 },
                    &control,
                );
                let Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) =
                    &report.result
                else {
                    panic!("expected histogram prohibition: {:?}", report.result)
                };
                assert_eq!(&**message, expected);
                assert!(report.annotations.is_empty());
                provider.assert_closed();
                drop(report);
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
        let mut provider = FixtureProvider::new(4, 1, 2);
        provider.series[0].source.sample = stale;
        provider.series[1].source.fail_page = Some(0);
        provider.series[1].source.counters =
            std::sync::Arc::new(crate::testing::test_storage::CursorCounts::default());
        let query = engine
            .compile(b"counter_total[1s] smoothed", settings, &control)
            .unwrap();
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 0 }, &control);
        assert!(matches!(&report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
            if &**message == b"smoothed modifier is not supported with histograms"
        ));
        assert_eq!(
            provider.series[1]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            0
        );
        provider.assert_closed();
        drop(report);
        provider.series[0].source.fail_page = Some(2);
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 0 }, &control);
        assert!(matches!(
            &report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Provider(_)
            )))
        ));
        provider.assert_closed();
        drop(report);
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn parenthesized_extended_matrices_in_parameters_reject_histograms_in_the_widened_window() {
    // An aggregation parameter is not preprocessed, so `(h[1s] anchored)` stays parenthesized: the
    // call has no matrix argument and Go's matrixSelector reads the window widened by the
    // lookback (and past the end for smoothed), failing on a histogram there (engine.go
    // 2906-2942) before the function's nil-matrix call. h holds histograms at 1s to 3s, n holds
    // 1, 2, 3; lookback 1s. Expected values: Prometheus v0.315.0 through the oracle.
    use crate::testing::samples::{Sample, SampleValue};
    fn native(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: index as f64 + 1.0,
                sum: (index as f64 + 1.0) * 2.0,
                ..Default::default()
            }),
        }
    }
    let mut settings = EngineOptions::default();
    settings.parser.extended_range_selectors = true;
    settings.lookback_ms = 1000;
    let rate_error = "unexpected error: interface conversion: parser.Expr is *parser.ParenExpr, not *parser.MatrixSelector";
    // (query, time, runtime error; None: a NaN row)
    let cases: [(&str, i64, Option<(bool, &str)>); 4] = [
        (
            "quantile(scalar(sum_over_time((h[2s] anchored))), n @ 2)",
            2000,
            Some((false, "anchored modifier is not supported with histograms")),
        ),
        // Only the smoothed window reaches the histogram at 1s.
        (
            "quantile(scalar(sum_over_time((h[1s] smoothed))), n @ 2)",
            500,
            Some((false, "smoothed modifier is not supported with histograms")),
        ),
        (
            "quantile(scalar(sum_over_time((h[1s] anchored))), n @ 2)",
            500,
            None,
        ),
        (
            "quantile(scalar(rate((h[1s] anchored))), n @ 2)",
            500,
            Some((true, rate_error)),
        ),
    ];
    let engine = Engine::default();
    let control = Control::default();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(3, page, 2);
        provider.filter_selectors = true;
        provider.series[0].labels = vec![
            (b"__name__".to_vec(), b"h".to_vec()),
            (b"job".to_vec(), b"a".to_vec()),
        ];
        provider.series[0].source.sample = native;
        provider.series[1].labels = vec![(b"__name__".to_vec(), b"n".to_vec())];
        for (source, time_ms, expected) in cases {
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            let report =
                query.collect_reported(&provider, QueryRequest::Instant { time_ms }, &control);
            match (expected, &report.result) {
                (
                    Some((false, text)),
                    Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))),
                )
                | (
                    Some((true, text)),
                    Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(message))),
                ) => assert_eq!(&**message, text.as_bytes(), "{source}/{page}"),
                (None, Ok(output)) => {
                    assert_eq!(output.series.len(), 1, "{source}/{page}");
                    let points = &output.series[0].points;
                    assert_eq!(points.len(), 1, "{source}/{page}");
                    assert!(f64::from_bits(float_bits(&points[0])).is_nan());
                }
                (_, result) => panic!("{source}/{page}: {result:?}"),
            }
            provider.assert_closed();
            drop(report);
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn parenthesized_extended_matrices_in_parameters_count_the_extended_window() {
    // Inside an aggregation parameter Go's matrixSelector counts len(extendFloats(...)): the
    // points strictly inside the window and its two boundary points, a real point at the end
    // replaced by one (engine.go 2934-2941, 4946-4993). m and n hold 1..6 at 1s..6s; lookback 1s.
    // A step-invariant query (n @ 4) counts its single evaluation at every step (engine.go
    // 2621-2644). Totals: Prometheus v0.315.0 through the oracle.
    let mut settings = EngineOptions::default();
    settings.parser.extended_range_selectors = true;
    settings.lookback_ms = 1000;
    let instant = |time_ms| QueryRequest::Instant { time_ms };
    let range = QueryRequest::Range {
        start_ms: 3000,
        end_ms: 5000,
        step_ms: 1000,
    };
    let cases = [
        // A sample at the window end: one boundary point replaces it.
        (
            "quantile(scalar(sum_over_time((m[2s] anchored))), n)",
            instant(4000),
            4,
        ),
        (
            "quantile(scalar(sum_over_time((m[2s] anchored))), n)",
            instant(4500),
            5,
        ),
        (
            "quantile(scalar(sum_over_time((m[2s] smoothed))), n)",
            instant(4000),
            4,
        ),
        (
            "quantile(scalar(sum_over_time((m[2s] smoothed))), n)",
            instant(4500),
            5,
        ),
        (
            "quantile(scalar(sum_over_time((m[2s] anchored))), n @ 4)",
            range,
            12,
        ),
        (
            "quantile(scalar(sum_over_time((m[2s] smoothed))), n @ 4)",
            range,
            12,
        ),
        // Without a modifier the plain window counts.
        (
            "quantile(scalar(sum_over_time((m[2s]))), n)",
            instant(4500),
            3,
        ),
    ];
    let engine = Engine::default();
    let control = Control::default();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(6, page, 2);
        provider.filter_selectors = true;
        provider.series[0].labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (b"job".to_vec(), b"a".to_vec()),
        ];
        provider.series[1].labels = vec![(b"__name__".to_vec(), b"n".to_vec())];
        for (source, request, total) in cases {
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            let report = query.collect_reported(&provider, request, &control);
            assert!(
                report.result.is_ok(),
                "{source}/{page}: {:?}",
                report.result
            );
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                total,
                "{source}/{page}"
            );
            provider.assert_closed();
            drop(report);
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn extended_rates_keep_constant_history_workspace_and_release_cancelled_queries() {
    fn native(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        let value = index as f64 + 1.0;
        sample.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram {
                count: value,
                sum: value,
                zero_count: value,
                reset_hint: crate::histogram::NOT_RESET,
                ..crate::histogram::FloatHistogram::default()
            },
        );
        sample
    }
    for page_size in [1, 1024] {
        for histograms in [false, true] {
            for smoothed in [false, true] {
                let source = if smoothed {
                    b"increase(counter_total[200000s] smoothed)".as_slice()
                } else {
                    b"increase(counter_total[200000s] anchored)".as_slice()
                };
                let mut prior = None;
                for count in [1024, 100_000] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut provider = FixtureProvider::new(count, page_size, 1);
                    if histograms {
                        provider.series[0].source.sample = native;
                    }
                    let mut settings = EngineOptions::default();
                    settings.parser.extended_range_selectors = true;
                    let query = engine.compile(source, settings, &control).unwrap();
                    let request = QueryRequest::Instant {
                        time_ms: count as i64 * 1000,
                    };
                    let report = query.collect_reported(&provider, request, &control);
                    let output = report.result.as_ref().unwrap();
                    assert_eq!(output.series.len(), 1);
                    assert_eq!(output.series[0].points.len(), 1);
                    let expected = ((count - 1) as f64).to_bits();
                    match &output.series[0].points[0].value {
                        OwnedValue::Float(value) => {
                            assert!(!histograms);
                            assert_eq!(value.to_bits(), expected);
                        }
                        OwnedValue::Histogram(value) => {
                            assert!(histograms);
                            let value = value.as_ref();
                            assert_eq!(value.count.to_bits(), expected);
                            assert_eq!(value.sum.to_bits(), expected);
                            assert_eq!(value.zero_count.to_bits(), expected);
                        }
                    }
                    let workspace = report.observations.memory[MemoryKind::Workspace as usize];
                    assert_eq!(workspace.current, 0);
                    if let Some((peak, work)) = prior {
                        assert_eq!(
                            workspace.peak, peak,
                            "page={page_size}, native={histograms}, smoothed={smoothed}, count={count}"
                        );
                        assert!(report.observations.work <= work * 100);
                    }
                    prior = Some((workspace.peak, report.observations.work));
                    assert_eq!(
                        provider.series[0]
                            .source
                            .counters
                            .peak
                            .load(Ordering::Relaxed),
                        1
                    );
                    provider.assert_closed();
                    drop(report);
                    if count == 100_000 {
                        let account = query.execution_accounting();
                        // The history spans multiple pages. Cancel while acquiring its second page.
                        provider.series[0].source.cancel_position = Some(1);
                        let report =
                            query.collect_reported_in(&provider, request, &control, &account);
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Interrupted(Interrupted::Cancelled)
                            )))
                        ));
                        provider.assert_closed();
                        drop(report);
                        account.snapshot().assert_memory_released();
                    }
                    drop(query);
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn extended_modifier_rejection_follows_parameters_before_raw_acquisition() {
    let cases = [
        (
            b"predict_linear(m[5s] anchored,0)".as_slice(),
            b"anchored modifier can only be used with: changes, delta, increase, rate, resets - not with predict_linear".as_slice(),
        ),
        (
            b"quantile_over_time(0.5,m[5s] smoothed)".as_slice(),
            b"smoothed modifier can only be used with: delta, increase, rate - not with quantile_over_time".as_slice(),
        ),
        (
            b"predict_linear(m[5s] anchored,scalar(histogram_quantile(-1,vector(1))))".as_slice(),
            b"anchored modifier can only be used with: changes, delta, increase, rate, resets - not with predict_linear".as_slice(),
        ),
        (
            b"count(count_over_time(m[5s] anchored)) and m".as_slice(),
            b"anchored modifier can only be used with: changes, delta, increase, rate, resets - not with count_over_time".as_slice(),
        ),
        (
            b"count(count_over_time(m[5s] smoothed)) and m".as_slice(),
            b"smoothed modifier can only be used with: delta, increase, rate - not with count_over_time".as_slice(),
        ),
    ];
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for count in [0, 1] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(count, page, 1);
                provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
                provider.series[0].source.fail_page = Some(0);
                let mut settings = options(delayed);
                settings.parser.extended_range_selectors = true;
                for (source, expected) in cases {
                    let query = engine.compile(source, settings, &control).unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 0 },
                        &control,
                    );
                    let Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) =
                        &report.result
                    else {
                        panic!("expected the modifier error: {:?}", report.result)
                    };
                    assert_eq!(&**message, expected);
                    assert!(report.annotations.is_empty());
                    assert_eq!(
                        provider.series[0]
                            .source
                            .counters
                            .opened
                            .load(Ordering::Relaxed),
                        0
                    );
                    provider.assert_closed();
                    drop(report);
                    drop(query);
                    engine.accounting.snapshot().assert_memory_released();
                }
                let query = engine.compile(
                    b"predict_linear(m[5s] anchored,scalar(label_replace(vector(1),\"x\",\"y\",\"x\",\"(\")))",
                    settings,
                    &control,
                ).unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 0 },
                    &control,
                );
                let Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) =
                    &report.result
                else {
                    panic!("expected the scalar regex error: {:?}", report.result)
                };
                assert_eq!(
                    &**message,
                    b"invalid regular expression in label_replace(): ("
                );
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    0
                );
                provider.assert_closed();
                drop(report);
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn bare_anchored_selectors_preserve_ordinary_owned_results() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let provider = FixtureProvider::new(3, page, 1);
            let mut settings = options(delayed);
            settings.parser.extended_range_selectors = true;
            let ordinary = engine
                .compile(b"counter_total", settings, &control)
                .unwrap();
            let anchored = engine
                .compile(b"counter_total anchored", settings, &control)
                .unwrap();
            for request in [
                QueryRequest::Instant { time_ms: 2000 },
                QueryRequest::Range {
                    start_ms: 0,
                    end_ms: 2000,
                    step_ms: 1000,
                },
            ] {
                let (expected, _) = ordinary.collect(&provider, request, &control).unwrap();
                let (actual, _) = anchored.collect(&provider, request, &control).unwrap();
                assert_eq!(actual.series.len(), expected.series.len());
                for (left, right) in actual.series.iter().zip(expected.series.iter()) {
                    assert_eq!(left.labels.0.len(), right.labels.0.len());
                    for (left, right) in left.labels.0.iter().zip(right.labels.0.iter()) {
                        assert_eq!(&*left.name, &*right.name);
                        assert_eq!(&*left.value, &*right.value);
                    }
                    assert_eq!(left.points.len(), right.points.len());
                    for (left, right) in left.points.iter().zip(right.points.iter()) {
                        assert_eq!(left.time_ms, right.time_ms);
                        assert_eq!(float_bits(left), float_bits(right));
                    }
                }
                assert!(actual.annotations.is_empty() && expected.annotations.is_empty());
                provider.assert_closed();
            }
            drop(ordinary);
            drop(anchored);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn initial_raw_read_errors_follow_scalar_indexing_and_empty_range_acquisition() {
    // Pinned engine.go:2330-2331 resets before step 0. Lines 2365-2378 skip matrix reads
    // for a zero-width range; the second scalar index at 2359 still fails.
    fn sample(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(2.0),
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for mode in 0..3 {
                for empty_range in [false, true] {
                    for ranged in [false, true] {
                        let engine = Engine::default();
                        let control = Control::default();
                        let mut provider = FixtureProvider::new(usize::from(mode != 0), page, 1);
                        provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
                        provider.series[0].source.sample = sample;
                        provider.series[0].source.fail_page = (mode == 2).then_some(0);
                        let source = if empty_range {
                            b"predict_linear(m[0.0005],time())".as_slice()
                        } else {
                            b"predict_linear(m[1ms],time())"
                        };
                        let query = engine.compile(source, options(delayed), &control).unwrap();
                        let request = if ranged {
                            QueryRequest::Range {
                                start_ms: 0,
                                end_ms: 0,
                                step_ms: i64::MAX,
                            }
                        } else {
                            QueryRequest::Instant { time_ms: 0 }
                        };
                        let report = query.collect_reported(&provider, request, &control);
                        if mode == 2 && !empty_range {
                            let Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(bytes),
                            ))) = &report.result
                            else {
                                panic!("expected the initial read error: {:?}", report.result)
                            };
                            assert_eq!(&**bytes, b"injected page failure");
                        } else if ranged {
                            let Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(
                                bytes,
                            ))) = &report.result
                            else {
                                panic!(
                                    "expected scalar indexing after initialization: {:?}",
                                    report.result
                                )
                            };
                            assert_eq!(
                                &**bytes,
                                b"unexpected error: runtime error: index out of range [1] with length 1"
                            );
                        } else {
                            assert!(report.result.as_ref().unwrap().series.is_empty());
                        }
                        assert!(report.annotations.is_empty());
                        provider.assert_closed();
                        drop((report, query, provider));
                        engine.accounting.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
}

#[test]
fn raw_initialization_is_series_major_even_when_eof_precedes_scalar_errors() {
    // Pinned engine.go:2316,2330-2331,2351-2359 completes the first series before opening the second.
    use std::sync::atomic::Ordering;
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(0, page, 2);
            for (index, series) in provider.series.iter_mut().enumerate() {
                series.source.counters =
                    std::sync::Arc::new(crate::testing::test_storage::CursorCounts::default());
                series.labels = vec![
                    (b"__name__".to_vec(), b"m".to_vec()),
                    (b"id".to_vec(), index.to_string().into_bytes()),
                ];
            }
            let query = engine
                .compile(
                    b"predict_linear(m[0.0005],time())",
                    options(delayed),
                    &control,
                )
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 0,
                    end_ms: 0,
                    step_ms: i64::MAX,
                },
                &control,
            );
            let Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(bytes))) =
                &report.result
            else {
                panic!("expected the first series's scalar index error")
            };
            assert_eq!(
                &**bytes,
                b"unexpected error: runtime error: index out of range [1] with length 1"
            );
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1
            );
            assert_eq!(
                provider.series[1]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                0
            );
            provider.assert_closed();
            drop((report, query, provider));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn raw_initialization_closes_before_scalar_replay_and_output_failure_cleanup() {
    use std::sync::atomic::Ordering;
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for mode in 0..4 {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(5, page, 2);
                for (series, name) in provider.series.iter_mut().zip([b"m".as_slice(), b"other"]) {
                    series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
                    series.source.counters = Default::default();
                }
                let query = engine
                    .compile(
                        b"predict_linear(m[3s],scalar(other))",
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let mut sink = RecordingSink {
                    fail_after: (mode == 1).then_some(2),
                    cancel: (mode == 2).then(|| control.cancellation.clone()),
                    panic_after: (mode == 3).then_some(2),
                    ..RecordingSink::default()
                };
                let report = query.execute_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 2000,
                        end_ms: 5000,
                        step_ms: 1000,
                    },
                    &control,
                    &mut sink,
                );
                assert_eq!(report.result.is_ok(), mode == 0);
                assert_eq!(sink.committed, mode == 0);
                assert_eq!(sink.aborted, mode != 0);
                if mode == 2 {
                    assert!(matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                            Interrupted::Cancelled
                        )))
                    ));
                } else if mode == 3 {
                    assert!(matches!(report.result, Err(ExecutionError::Internal)));
                }
                // The window and scalar operand each keep one cursor for their own series.
                assert!(
                    provider
                        .series
                        .iter()
                        .all(|s| s.source.counters.peak.load(Ordering::Relaxed) == 1)
                );
                provider.assert_closed();
                assert_eq!(engine.accounting.snapshot().active_executions, 0);
                drop((report, query, provider, sink));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn direct_timestamp_keeps_the_generic_singleton_shortcut() {
    fn predecessor(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: -2,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(7.0),
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(1, page, 1);
        provider.series[0].source.sample = predecessor;
        for expression in [
            b"timestamp(counter_total)[1ms:]".as_slice(),
            b"timestamp((counter_total))[1ms:]",
        ] {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    expression,
                    EngineOptions {
                        no_step_subquery_interval_ms: 1,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let (output, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 0 }, &control)
                .unwrap();
            assert_eq!(output.series.len(), 1);
            assert_eq!(output.series[0].points.len(), 1);
            assert_eq!(output.series[0].points[0].time_ms, 0);
            assert_eq!(
                float_bits(&output.series[0].points[0]),
                (-0.002_f64).to_bits()
            );
            provider.assert_closed();
            drop((output, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn empty_absence_reaches_its_late_negative_output_capacity() {
    // Pinned engine.go:2262 expands first. At 2473-2496 steps = 1 + (2 - 0) / -1 = -1
    // and the empty result reserves steps minus zero points.
    let provider = FixtureProvider::new(0, 1, 0);
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(
            b"absent_over_time(counter_total[1ms])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let failure = query
        .collect(
            &provider,
            QueryRequest::Range {
                start_ms: 0,
                end_ms: 2,
                step_ms: i64::MAX,
            },
            &control,
        )
        .unwrap_err();
    assert!(matches!(&failure,
        ExecutionError::Evaluation(EvaluationError::WrappedRuntime(bytes))
            if &**bytes == b"unexpected error: runtime error: makeslice: cap out of range"));
    assert_eq!(provider.counts.series_opened.load(Ordering::Relaxed), 0);
    provider.assert_closed();
    drop((failure, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn range_helper_errors_follow_series_before_step_order() {
    use crate::testing::samples::{Sample, SampleValue};
    fn late(_: usize) -> Sample {
        Sample {
            time_ms: 5000,
            start_time_ms: 0,
            value: SampleValue::Float(7.0),
        }
    }
    fn early(index: usize) -> Sample {
        Sample {
            time_ms: 1000,
            ..late(index)
        }
    }
    for page in [1, 17, 1024] {
        for late_first in [true, false] {
            let mut provider = FixtureProvider::new(1, page, 2);
            provider.series[0].source.sample = if late_first { late } else { early };
            provider.series[1].source.sample = if late_first { early } else { late };
            let engine = Engine::default();
            let control = Control::default();
            let options = EngineOptions {
                parser: ParserOptions {
                    experimental_functions: true,
                    ..ParserOptions::default()
                },
                ..EngineOptions::default()
            };
            for (parameters, factor, name) in [
                ("time(),0.5", "sf", "smoothing"),
                ("0.5,time()", "tf", "trend"),
                ("time(),time()", "sf", "smoothing"),
                (
                    "1.1-time()/10,time()",
                    if late_first { "tf" } else { "sf" },
                    if late_first { "trend" } else { "smoothing" },
                ),
            ] {
                let expression =
                    format!("double_exponential_smoothing(counter_total[500ms],{parameters})");
                let query = engine
                    .compile(expression.as_bytes(), options, &control)
                    .unwrap();
                let error = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap_err();
                let ExecutionError::Evaluation(EvaluationError::Runtime(message)) = &error else {
                    panic!("{error:?}");
                };
                let expected = format!(
                    "invalid {name} factor. Expected: 0 < {factor} < 1, got: {:.6}",
                    if late_first { 5.0 } else { 1.0 }
                );
                assert_eq!(&message[..], expected.as_bytes());
                drop(error);
                drop(query);
                provider.assert_closed();
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn grouped_count_and_reports_every_cursor_open_failure() {
    set_discovery_final_acquisitions_with_count(
        "count by(instance)(count_over_time(m_total[2s])) and on(instance) count by(instance)(n_total)",
        4,
    );
}

#[test]
fn grouped_count_and_native_results_and_cancellation() {
    let expression = "count by(instance)(count_over_time(counter_total[2s])) and on(instance) count by(instance)(counter_total)";
    let request = QueryRequest::Range {
        start_ms: 2000,
        end_ms: 4000,
        step_ms: 1000,
    };
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for cancel in [false, true] {
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(expression.as_bytes(), options(delayed), &control)
                    .unwrap();
                let provider = native_group_provider::<true>(page, 4);
                if cancel {
                    let mut sink = RecordingSink {
                        cancel: Some(control.cancellation.clone()),
                        ..RecordingSink::default()
                    };
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    assert!(matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                            Interrupted::Cancelled
                        )))
                    ));
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    assert_eq!(sink.chunks, 2);
                } else {
                    let report = query.collect_reported(&provider, request, &control);
                    assert!(report.annotations.is_empty());
                    let result = report.result.as_ref().unwrap();
                    assert_eq!(result.series.len(), 4);
                    for (group, row) in result.series.iter().enumerate() {
                        assert_eq!(row.labels.0.len(), 1);
                        assert_eq!(&*row.labels.0[0].name, b"instance");
                        assert_eq!(&*row.labels.0[0].value, format!("g{group:04}").as_bytes());
                        assert_eq!(row.points.len(), 3);
                        for (tick, point) in row.points.iter().enumerate() {
                            assert_eq!(point.time_ms, (tick as i64 + 2) * 1000);
                            assert_eq!(float_bits(point), 2.0_f64.to_bits());
                        }
                    }
                }
                provider.assert_closed();
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

fn comparison_set_provider(page: usize) -> FixtureProvider {
    let mut provider = FixtureProvider::new(5, page, 8);
    provider.filter_selectors = true;
    for (index, series) in provider.series.iter_mut().enumerate() {
        series.labels[0].1 = if index < 4 { b"m_total" } else { b"n_total" }.to_vec();
        series.labels[1].1 = (index % 4).to_string().into_bytes();
        series.source.counters = Default::default();
        if index < 4 {
            series.source.sample = |index| {
                let mut sample = crate::testing::test_storage::counter(index);
                sample.value = crate::testing::samples::SampleValue::Float(if index % 2 == 0 {
                    1.0
                } else {
                    -1.0
                });
                sample
            };
        }
    }
    provider
}

#[test]
fn comparison_set_discovery_preserves_filtered_and_bool_values() {
    for page in [1, 17, 1024] {
        for (expression, boolean) in [
            ("(m_total > 0) and on(instance) n_total", false),
            ("(m_total > bool 0) and on(instance) n_total", true),
            ("(0 < m_total) unless on(instance) (n_total < 0)", false),
            ("(0 < bool m_total) or on(instance) (n_total < 0)", true),
        ] {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = comparison_set_provider(page);
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 5000,
                    step_ms: 1000,
                },
                &control,
            );
            let result = report.result.as_ref().unwrap();
            assert!(report.annotations.is_empty());
            assert_eq!(result.series.len(), 4);
            for (index, row) in result.series.iter().enumerate() {
                let identity = index.to_string();
                let mut expected = vec![
                    (b"instance".as_slice(), identity.as_bytes()),
                    (b"job".as_slice(), b"worker".as_slice()),
                ];
                if !boolean {
                    expected.insert(0, (b"__name__".as_slice(), b"m_total".as_slice()));
                }
                assert_eq!(
                    row.labels
                        .0
                        .iter()
                        .map(|label| (&*label.name, &*label.value))
                        .collect::<Vec<_>>(),
                    expected
                );
                let ticks: &[i64] = if boolean {
                    &[1, 2, 3, 4, 5]
                } else {
                    &[1, 3, 5]
                };
                assert_eq!(row.points.len(), ticks.len());
                for (point, tick) in row.points.iter().zip(ticks) {
                    assert_eq!(point.time_ms, tick * 1000);
                    assert_eq!(
                        float_bits(point),
                        if tick % 2 == 0 { 0_f64 } else { 1_f64 }.to_bits()
                    );
                }
            }
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn comparison_set_discovery_keeps_required_final_acquisitions() {
    set_discovery_final_acquisitions("(m_total > bool 0) and on(instance) n_total");
}

#[test]
fn grouped_fixed_ranking_keeps_required_final_acquisitions() {
    for count in [2, 4] {
        set_discovery_final_acquisitions_with_count(
            &format!(
                "sum by(instance)(m_total) and on(instance) topk({count},sum by(instance)(n_total @ end()))"
            ),
            count,
        );
    }
}

#[test]
fn window_set_discovery_keeps_required_final_acquisitions() {
    for expression in [
        "(rate(m_total[3s]) > bool 0) and on(instance) n_total",
        "sum_over_time(m_total[2s]) and on(instance) n_total",
    ] {
        set_discovery_final_acquisitions(expression);
    }
}

fn set_discovery_final_acquisitions(expression: &str) {
    set_discovery_final_acquisitions_with_count(expression, 4);
}

fn set_discovery_final_acquisitions_with_count(expression: &str, expected_count: usize) {
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 3000,
        step_ms: 1000,
    };
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let healthy = comparison_set_provider(page);
        let report = query.collect_reported(&healthy, request, &control);
        assert_eq!(report.result.as_ref().unwrap().series.len(), expected_count);
        let complete: Vec<_> = healthy
            .series
            .iter()
            .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
            .collect();
        drop(report);
        healthy.assert_closed();
        let mut faults = 0;
        for (index, &end) in complete.iter().enumerate() {
            for acquisition in 1..=end {
                let mut input = comparison_set_provider(page);
                input.series[index].source.fail_acquisition = Some(acquisition);
                let account = query.execution_accounting();
                let mut sink = RecordingSink::default();
                let report =
                    query.execute_reported_in(&input, request, &control, &mut sink, &account);
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure"),
                    "page={page},series={index},acquisition={acquisition}"
                );
                assert!(sink.begun && sink.aborted && !sink.committed);
                assert_eq!(
                    input.series[index]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    acquisition
                );
                faults += 1;
                input.assert_closed();
                drop(report);
                account.snapshot().assert_memory_released();
            }
        }
        assert_eq!(faults, complete.iter().sum::<usize>());
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn window_set_discovery_preserves_sparse_values_and_zero_members() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for (expression, ticks, values) in [
                (
                    "sum_over_time(m_total[2s]) and on(instance) n_total",
                    &[1, 2, 4, 5][..],
                    &[1.0_f64, 1.0, 4.0, 9.0][..],
                ),
                (
                    "(rate(m_total[2s]) > bool 0) and on(instance) n_total",
                    &[5][..],
                    &[1.0][..],
                ),
                (
                    "resets(m_total[2s]) unless on(instance) (n_total < 0)",
                    &[1, 2, 4, 5][..],
                    &[0.0, 0.0, 0.0, 0.0][..],
                ),
                (
                    "(resets(m_total[2s]) > bool 0) or on(instance) (n_total < 0)",
                    &[1, 2, 4, 5][..],
                    &[0.0, 0.0, 0.0, 0.0][..],
                ),
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(expression.as_bytes(), options(delayed), &control)
                    .unwrap();
                let mut provider = comparison_set_provider(page);
                for row in &mut provider.series[..4] {
                    row.source.sample = |index| {
                        let mut sample = crate::testing::test_storage::counter(index);
                        if matches!(index, 1 | 2) {
                            sample.value = crate::testing::samples::SampleValue::Float(
                                f64::from_bits(0x7ff0000000000002),
                            );
                        }
                        sample
                    };
                }
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 5000,
                        step_ms: 1000,
                    },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), 4);
                for (index, row) in result.series.iter().enumerate() {
                    let identity = index.to_string();
                    assert_eq!(
                        row.labels
                            .0
                            .iter()
                            .map(|label| (&*label.name, &*label.value))
                            .collect::<Vec<_>>(),
                        vec![
                            (b"instance".as_slice(), identity.as_bytes()),
                            (b"job".as_slice(), b"worker".as_slice())
                        ]
                    );
                    assert_eq!(row.points.len(), ticks.len(), "{expression}");
                    for ((point, tick), value) in row.points.iter().zip(ticks).zip(values) {
                        assert_eq!(point.time_ms, tick * 1000);
                        assert_eq!(
                            float_bits(point),
                            value.to_bits(),
                            "{expression} tick={tick}"
                        );
                    }
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn scheduled_projection_follows_sorted_ordinals_to_distinct_source_values() {
    fn scaled<const FACTOR: i32>(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value =
            crate::testing::samples::SampleValue::Float((index + 1) as f64 * f64::from(FACTOR));
        sample
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut provider = FixtureProvider::new(4, page, 2);
            provider.series[0].source.sample = scaled::<-2>;
            provider.series[1].source.sample = scaled::<-3>;
            provider.series.reverse();
            let engine = Engine::default();
            let control = Control::default();
            let query = engine.compile(
                b"(label_join(round(abs(counter_total),0.5),\"row\",\"-\",\"instance\"))[4s:1s]",
                EngineOptions { delayed_name_removal: delayed, ..EngineOptions::default() }, &control,
            ).unwrap();
            let (result, observed) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 4000 }, &control)
                .unwrap();
            assert_eq!(result.series.len(), 2);
            for series in &result.series {
                let instance = series
                    .labels
                    .0
                    .iter()
                    .find(|label| &label.name[..] == b"instance")
                    .unwrap();
                let factor = if &instance.value[..] == b"0" {
                    2.0
                } else {
                    3.0
                };
                let row = series
                    .labels
                    .0
                    .iter()
                    .find(|label| &label.name[..] == b"row")
                    .unwrap();
                assert_eq!(&row.value[..], &instance.value[..]);
                assert_eq!(series.points.len(), 4);
                for (index, point) in series.points.iter().enumerate() {
                    assert_eq!(point.time_ms, (index + 1) as i64 * 1000);
                    assert_eq!(float_bits(point), ((index + 1) as f64 * factor).to_bits());
                }
            }
            assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
            provider.assert_closed();
            drop((result, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn range_metadata_failure_precedes_raw_cursor_open_and_helper_errors() {
    use std::sync::atomic::Ordering;
    for expression in [
        &b"rate(counter_total[1s])"[..],
        &b"sum_over_time(counter_total[1s])"[..],
        &b"double_exponential_smoothing(counter_total[1s],5,5)"[..],
    ] {
        let mut provider = FixtureProvider::new(2, 1, 2);
        provider.series[0].source.fail_page = Some(0);
        let duplicate = provider.series[1].labels[0].clone();
        provider.series[1].labels.push(duplicate);
        let engine = Engine::default();
        let control = Control::default();
        let compiled = engine
            .compile(
                expression,
                EngineOptions {
                    parser: ParserOptions {
                        experimental_functions: true,
                        ..ParserOptions::default()
                    },
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let error = compiled
            .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
            .unwrap_err();
        assert!(matches!(
            error,
            ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Invalid(
                "label names are not unique and sorted"
            )))
        ));
        assert!(
            provider
                .series
                .iter()
                .all(|series| { series.source.counters.opened.load(Ordering::Relaxed) == 0 })
        );
        provider.assert_closed();
        drop(compiled);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn fixed_direct_clocks_freeze_wrapped_lookups_at_the_scope_start() {
    use crate::testing::samples::{Sample, SampleValue};
    fn sample<const TIME: i64>(_: usize) -> Sample {
        Sample {
            time_ms: TIME,
            start_time_ms: TIME - 1000,
            value: SampleValue::Float(7.0),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for negative in [false, true] {
                let mut provider = FixtureProvider::new(1, page, 1);
                provider.series[0].source.sample = if negative {
                    sample::<-18_446_744_073_709>
                } else {
                    sample::<18_446_744_073_709>
                };
                let mut settings = options(delayed);
                settings.parser.experimental_functions = delayed;
                for function in ["timestamp", "start_timestamp"] {
                    if function == "start_timestamp" && !delayed {
                        continue;
                    }
                    for parenthesized in [false, true] {
                        let argument = format!(
                            "counter_total @{}18446744073.709",
                            if negative { "-" } else { "" }
                        );
                        let source = if parenthesized {
                            format!("{function}(({argument}))")
                        } else {
                            format!("{function}({argument})")
                        };
                        let query = engine
                            .compile(source.as_bytes(), settings, &control)
                            .unwrap();
                        let (result, observations) = query
                            .collect(
                                &provider,
                                QueryRequest::Range {
                                    start_ms: if negative { 0 } else { -1000 },
                                    end_ms: if negative { 1000 } else { 0 },
                                    step_ms: 1000,
                                },
                                &control,
                            )
                            .unwrap();
                        // Source StepInvariant performs the first wrapped lookup only.
                        assert!(result.series.is_empty(), "{source}");
                        assert!(result.string.is_none());
                        assert!(result.annotations.is_empty());
                        for kind in [
                            MemoryKind::Workspace,
                            MemoryKind::ProviderHeld,
                            MemoryKind::BorrowedView,
                        ] {
                            assert_eq!(observations.memory[kind as usize].current, 0);
                        }
                        provider.assert_closed();
                    }
                }
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn count_values_preserves_distinct_text_and_changing_output_identities() {
    use crate::testing::samples::{Sample, SampleValue};
    fn first(index: usize) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float([0.0, 1.0, -0.0][index]),
        }
    }
    fn second(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float([1.0, 1.0, f64::from_bits(0xfff8_0000_0000_0042)][index]),
            ..first(index)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(3, page, 2);
        provider.series[0].source.sample = first;
        provider.series[1].source.sample = second;
        for delayed in [false, true] {
            let query = engine
                .compile(
                    b"count_values((\"v\"), counter_total)",
                    options(delayed),
                    &control,
                )
                .unwrap();
            let (result, observations) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 0,
                        end_ms: 2000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            let actual: std::collections::BTreeMap<_, _> = result
                .series
                .iter()
                .map(|series| {
                    let labels: Vec<_> = series
                        .labels
                        .0
                        .iter()
                        .map(|label| (label.name.to_vec(), label.value.to_vec()))
                        .collect();
                    let points: Vec<_> = series
                        .points
                        .iter()
                        .map(|point| (point.time_ms, float_bits(point)))
                        .collect();
                    (labels, points)
                })
                .collect();
            let expected: std::collections::BTreeMap<_, _> = [
                (b"-0".as_slice(), vec![(2000, 1.0_f64.to_bits())]),
                (b"0", vec![(0, 1.0_f64.to_bits())]),
                (
                    b"1",
                    vec![(0, 1.0_f64.to_bits()), (1000, 2.0_f64.to_bits())],
                ),
                (b"NaN", vec![(2000, 1.0_f64.to_bits())]),
            ]
            .into_iter()
            .map(|(value, points)| (vec![(b"v".to_vec(), value.to_vec())], points))
            .collect();
            assert_eq!(actual, expected);
            assert_eq!(result.series.len(), expected.len());
            assert!(result.string.is_none());
            assert!(result.annotations.is_empty());
            for kind in [
                MemoryKind::Workspace,
                MemoryKind::ProviderHeld,
                MemoryKind::BorrowedView,
            ] {
                assert_eq!(observations.memory[kind as usize].current, 0);
            }
            provider.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn count_values_invalid_name_precedes_child_expansion_and_retains_quoted_bytes() {
    let engine = Engine::default();
    let control = Control::default();
    let provider = FixtureProvider::new(1, 1, 1);
    for (source, expected) in [
        (
            b"count_values(\"\",counter_total)".as_slice(),
            b"invalid label name \"\"".as_slice(),
        ),
        (
            b"count_values(\"a\\xc5z\",counter_total)",
            b"invalid label name \"a\\xc5z\"",
        ),
    ] {
        let selected = provider.counts.selections_opened.load(Ordering::SeqCst);
        let query = engine
            .compile(source, EngineOptions::default(), &control)
            .unwrap();
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 0 }, &control);
        let Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) = &report.result
        else {
            panic!("expected byte-preserving name error: {:?}", report.result);
        };
        assert_eq!(&**message, expected);
        // Source selections open upfront; name validation precedes their expansion.
        assert_eq!(
            provider.counts.selections_opened.load(Ordering::SeqCst),
            selected + 1
        );
        assert_eq!(provider.counts.series_opened.load(Ordering::SeqCst), 0);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::SeqCst),
            0
        );
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn count_values_preserves_raw_custom_histogram_fields_until_string_evaluation() {
    use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn zero(_: usize) -> Sample {
        Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                schema: CUSTOM_BUCKETS_SCHEMA,
                count: 1.0,
                sum: 1.0,
                zero_count: 1.0,
                ..FloatHistogram::default()
            }),
        }
    }
    fn nan(_: usize) -> Sample {
        let mut result = zero(0);
        let SampleValue::FloatHistogram(histogram) = &mut result.value else {
            unreachable!()
        };
        histogram.zero_count = f64::from_bits(0xfff8_0000_0000_0042);
        result
    }
    fn negative(_: usize) -> Sample {
        let mut result = zero(0);
        let SampleValue::FloatHistogram(histogram) = &mut result.value else {
            unreachable!()
        };
        histogram.zero_count = 0.0;
        histogram.negative_spans = Some(
            vec![Span {
                offset: 1,
                length: 1,
            }]
            .into(),
        );
        histogram.negative_buckets = Some(vec![0.0].into());
        result
    }
    let engine = Engine::default();
    let control = Control::default();
    for page in [1, 17, 1024] {
        for settings in [options(false), options(true)] {
            for (sample, expected) in [
                (
                    zero as fn(usize) -> Sample,
                    b"histograms with custom buckets have no zero bucket".as_slice(),
                ),
                (nan, b"histograms with custom buckets have no zero bucket"),
                (
                    negative,
                    b"index 1 out of bounds for custom bounds of length 0",
                ),
            ] {
                let mut provider = FixtureProvider::new(1, page, 1);
                provider.series[0].source.sample = sample;
                let query = engine
                    .compile(b"count_values(\"v\",counter_total)", settings, &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 0 },
                    &control,
                );
                let Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) =
                    &report.result
                else {
                    panic!("expected source custom-field error: {:?}", report.result);
                };
                assert_eq!(&**message, expected);
                provider.assert_closed();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn count_values_plural_results_precede_lookup_work_bound() {
    use crate::testing::samples::{Sample, SampleValue};
    use std::collections::BTreeMap;
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(if index == 1 { 8.0 } else { 7.0 }),
        }
    }
    let mut growth = Vec::new();
    let mut complete = 0;
    println!(
        "count-values-layout plan={} cache={} step={} index={} boxed_index={} optional_index={}",
        size_of::<crate::functions::aggregate::count_values::Plan>(),
        size_of::<crate::functions::aggregate::count_values::Cache>(),
        size_of::<crate::functions::aggregate::count_values::Step<'_>>(),
        size_of::<crate::support::position_index::PositionIndex>(),
        AccountedBox::<crate::support::position_index::PositionIndex>::allocation_bytes(),
        size_of::<Option<AccountedBox<crate::support::position_index::PositionIndex>>>(),
    );
    for count in [0, 1, 2, 16, 64, 128, 256] {
        for delayed in [false, true] {
            for range in [false, true] {
                for (family, expression) in [
                    ("plural", "count_values by(id)(\"value\",m)"),
                    ("repeat", "count_values(\"value\",m)"),
                    (
                        "nested",
                        "count_values by(id)(\"outer\",count_values by(id)(\"value\",m))",
                    ),
                ] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut provider = FixtureProvider::new(3, 17, count);
                    for (index, series) in provider.series.iter_mut().enumerate() {
                        series.labels = vec![
                            (b"__name__".to_vec(), b"m".to_vec()),
                            (b"id".to_vec(), index.to_string().into_bytes()),
                        ];
                        series.source.sample = sample;
                    }
                    let query = engine
                        .compile(
                            expression.as_bytes(),
                            EngineOptions {
                                lookback_ms: 1,
                                delayed_name_removal: delayed,
                                ..EngineOptions::default()
                            },
                            &control,
                        )
                        .unwrap();
                    let request = if range {
                        QueryRequest::Range {
                            start_ms: 0,
                            end_ms: 2000,
                            step_ms: 1000,
                        }
                    } else {
                        QueryRequest::Instant { time_ms: 1000 }
                    };
                    let (result, observed) = query.collect(&provider, request, &control).unwrap();
                    let mut expected = BTreeMap::<Vec<(Vec<u8>, Vec<u8>)>, Vec<(i64, u64)>>::new();
                    for time in if range {
                        vec![0, 1000, 2000]
                    } else {
                        vec![1000]
                    } {
                        for index in 0..if family == "repeat" {
                            usize::from(count != 0)
                        } else {
                            count
                        } {
                            let value = if family == "nested" {
                                b"1".to_vec()
                            } else if time == 1000 {
                                b"8".to_vec()
                            } else {
                                b"7".to_vec()
                            };
                            let labels = if family == "repeat" {
                                vec![(b"value".to_vec(), value)]
                            } else {
                                vec![
                                    (b"id".to_vec(), index.to_string().into_bytes()),
                                    (
                                        if family == "nested" {
                                            b"outer".to_vec()
                                        } else {
                                            b"value".to_vec()
                                        },
                                        value,
                                    ),
                                ]
                            };
                            expected.entry(labels).or_default().push((
                                time,
                                (if family == "repeat" {
                                    count as f64
                                } else {
                                    1.0
                                })
                                .to_bits(),
                            ));
                        }
                    }
                    let mut actual: Vec<_> = result
                        .series
                        .iter()
                        .map(|row| {
                            let labels: Vec<_> = row
                                .labels
                                .0
                                .iter()
                                .map(|label| (label.name.to_vec(), label.value.to_vec()))
                                .collect();
                            let points: Vec<_> = row
                                .points
                                .iter()
                                .map(|point| {
                                    let OwnedValue::Float(value) = point.value else {
                                        panic!("float count")
                                    };
                                    (point.time_ms, value.to_bits())
                                })
                                .collect();
                            (labels, points)
                        })
                        .collect();
                    // Go emits instant count_values groups by iterating a map.
                    // Range matrices are sorted by labels by the query result owner.
                    if !range {
                        actual.sort_by(|left, right| left.0.cmp(&right.0));
                    }
                    assert_eq!(
                        actual,
                        expected.into_iter().collect::<Vec<_>>(),
                        "count={count} delayed={delayed} range={range} family={family}"
                    );
                    assert!(result.annotations.is_empty());
                    let points: usize = result.series.iter().map(|row| row.points.len()).sum();
                    assert_eq!(observed.output_samples, points as u64);
                    assert_eq!(
                        observed.statistics.samples.total_queryable_samples,
                        (count * if range { 3 } else { 1 }) as u64
                    );
                    assert!(!observed.counter_overflowed);
                    provider.assert_closed();
                    if count != 0 {
                        // Each source member has one live selector cursor at the tick.
                        assert_eq!(
                            provider.series[0]
                                .source
                                .counters
                                .peak
                                .load(Ordering::SeqCst),
                            provider.series.len()
                        );
                    }
                    println!(
                        "{{\"count_values_lookup\":\"result\",\"count\":{count},\"delayed\":{delayed},\"range\":{range},\"family\":\"{family}\",\"work\":{},\"fetched\":{},\"logical\":{},\"owned_peak\":{},\"workspace_peak\":{}}}",
                        observed.work,
                        observed.samples_fetched,
                        observed.statistics.samples.total_queryable_samples,
                        observed.statistics.samples.peak_samples,
                        observed.memory[MemoryKind::Workspace as usize].peak,
                    );
                    if count == 256 && !range && family != "repeat" {
                        growth.push((family, observed.work));
                    }
                    drop((result, query));
                    engine.accounting.snapshot().assert_memory_released();
                    complete += 1;
                }
            }
        }
    }
    assert_eq!(complete, 84);
    println!("count-values complete-results-and-release={complete}");
    for (family, work) in growth {
        assert!(
            work <= if family == "plural" { 300_000 } else { 700_000 },
            "plural count_values lookup must avoid repeated metadata walks: family={family}, work={work}"
        );
    }
}

#[test]
fn nested_count_values_reads_each_child_once_per_activation() {
    let engine = Engine::default();
    let control = Control::default();
    for metrics in [32, 64] {
        for depth in [1, 2, 4, 8] {
            let provider = FixtureProvider::new(1, 1, metrics);
            let mut source = "counter_total".to_owned();
            for level in 0..depth {
                source = format!("count_values(\"v{level}\",{source})");
            }
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let (result, observations) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(result.series[0].labels.0.len(), 1);
            assert_eq!(
                &*result.series[0].labels.0[0].name,
                format!("v{}", depth - 1).as_bytes()
            );
            let expected_label = match depth {
                1 => "1".to_owned(),
                2 => metrics.to_string(),
                _ => "1".to_owned(),
            };
            assert_eq!(
                &*result.series[0].labels.0[0].value,
                expected_label.as_bytes()
            );
            assert_eq!(result.series[0].points.len(), 1);
            let OwnedValue::Float(value) = result.series[0].points[0].value else {
                unreachable!()
            };
            assert_eq!(value, if depth == 1 { metrics as f64 } else { 1.0 });
            let counts = &provider.series[0].source.counters;
            assert!(
                counts.opened.load(Ordering::SeqCst) <= metrics * (depth + 3),
                "depth={depth}"
            );
            // All nested aggregations share the one leaf over metrics members.
            assert_eq!(counts.peak.load(Ordering::SeqCst), metrics);
            assert!(
                observations.samples_fetched <= (metrics * (depth + 3)) as u64,
                "depth={depth}"
            );
            assert!(result.annotations.is_empty());
            provider.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn fixed_direct_clocks_copy_productive_first_steps_across_wrapped_time() {
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(_: usize) -> Sample {
        Sample {
            time_ms: 0,
            start_time_ms: -1000,
            value: SampleValue::Float(7.0),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(1, page, 2);
        for (series, name) in provider.series.iter_mut().zip([b"m".as_slice(), b"anchor"]) {
            series.source.sample = sample;
            series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
        }
        for delayed in [false, true] {
            let mut settings = options(delayed);
            settings.parser.experimental_functions = delayed;
            for negative in [false, true] {
                for function in ["timestamp", "start_timestamp"] {
                    if function == "start_timestamp" && !delayed {
                        continue;
                    }
                    for parenthesized in [false, true] {
                        let argument =
                            format!("m @{}18446744073.709", if negative { "-" } else { "" });
                        let clock = if parenthesized {
                            format!("{function}(({argument}))")
                        } else {
                            format!("{function}({argument})")
                        };
                        let source = format!("{clock} + scalar(anchor @0)*0");
                        let query = engine
                            .compile(source.as_bytes(), settings, &control)
                            .unwrap();
                        let (result, observations) = query
                            .collect(
                                &provider,
                                QueryRequest::Range {
                                    start_ms: 0,
                                    end_ms: 1000,
                                    step_ms: 1000,
                                },
                                &control,
                            )
                            .unwrap();
                        assert_eq!(result.series.len(), 1, "{source}");
                        assert!(result.series[0].labels.0.is_empty());
                        assert_eq!(result.series[0].points.len(), 2);
                        for (point, time_ms) in result.series[0].points.iter().zip([0, 1000]) {
                            assert_eq!(point.time_ms, time_ms);
                            let value = if function == "timestamp" {
                                0.0_f64
                            } else {
                                -1.0
                            };
                            assert_eq!(float_bits(point), value.to_bits(), "{source}");
                        }
                        assert!(result.string.is_none());
                        assert!(result.annotations.is_empty());
                        for kind in [
                            MemoryKind::Workspace,
                            MemoryKind::ProviderHeld,
                            MemoryKind::BorrowedView,
                        ] {
                            assert_eq!(observations.memory[kind as usize].current, 0);
                        }
                        provider.assert_closed();
                    }
                }
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn extreme_fixed_time_uses_source_query_bounds_and_timestamp_offset_arithmetic() {
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(_: usize) -> Sample {
        Sample {
            time_ms: 0,
            start_time_ms: -1000,
            value: SampleValue::Float(7.0),
        }
    }
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = sample;
    let engine = Engine::default();
    let control = Control::default();
    let options = EngineOptions {
        start_timestamps: true,
        ..EngineOptions::default()
    };
    for (expression, expected) in [
        (
            b"count_over_time(counter_total[10s] @start())".as_slice(),
            1.0_f64,
        ),
        (b"timestamp(counter_total @start())".as_slice(), 0.0),
    ] {
        let query = engine.compile(expression, options, &control).unwrap();
        let (output, _) = query
            .collect(
                &provider,
                QueryRequest::Instant { time_ms: i64::MIN },
                &control,
            )
            .unwrap();
        assert_eq!(
            output.series.len(),
            1,
            "{}",
            String::from_utf8_lossy(expression)
        );
        assert_eq!(output.series[0].points.len(), 1);
        assert_eq!(output.series[0].points[0].time_ms, 0);
        assert!(
            matches!(output.series[0].points[0].value, OwnedValue::Float(value) if value.to_bits() == expected.to_bits())
        );
    }
    engine.accounting.snapshot().assert_memory_released();
}

fn mixed_alias_provider(page: usize) -> FixtureProvider {
    use crate::histogram::FloatHistogram;
    use crate::testing::samples::{Sample, SampleValue};
    fn float(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(if index == 0 {
                1.0
            } else {
                f64::from_bits(0x7ff0_0000_0000_0002)
            }),
        }
    }
    fn histogram(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: 8.0,
                sum: 7.0,
                ..FloatHistogram::default()
            }),
        }
    }
    let mut provider = FixtureProvider::new(3, page, 2);
    for (index, name) in [b"a", b"b"].into_iter().enumerate() {
        provider.series[index].labels = vec![
            (b"__name__".to_vec(), name.to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
    }
    provider.series[0].source.sample = float;
    provider.series[1].source.sample = histogram;
    provider
}

#[test]
fn mixed_aliases_keep_typed_matrix_lists_and_distinct_vector_consumption() {
    for page in [1, 17, 1024] {
        let provider = mixed_alias_provider(page);
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            let mut settings = options(delayed);
            settings.lookback_ms = 500;
            for expression in ["-({job=\"x\"})", "+(-({job=\"x\"}))", "-(-({job=\"x\"}))"] {
                let query = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let (instant, _) = query
                    .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                    .unwrap();
                assert_eq!(instant.series.len(), 1, "{expression}/{delayed}");
                assert_eq!(instant.series[0].points.len(), 1);
                assert!(matches!(
                    instant.series[0].points[0].value,
                    OwnedValue::Histogram(_)
                ));
                let (range, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(range.series.len(), 1);
                assert_eq!(range.series[0].points.len(), 4);
                assert_eq!(
                    range.series[0]
                        .points
                        .iter()
                        .filter(|p| matches!(p.value, OwnedValue::Float(_)))
                        .count(),
                    1
                );
            }
            for (expression, eager_count, delayed_count) in [
                ("histogram_count(-({job=\"x\"}))", 0, 3),
                ("(-({job=\"x\"})) * 2", 1, 4),
                ("scalar(-({job=\"x\"}))", 3, 3),
            ] {
                let query = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let (range, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(
                    range.series.iter().map(|s| s.points.len()).sum::<usize>(),
                    if delayed { delayed_count } else { eager_count },
                    "{expression}/{delayed}"
                );
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn highest_invariant_boundary_checks_a_mixed_row_after_enclosing_consumers() {
    for page in [1, 17, 1024] {
        let provider = mixed_alias_provider(page);
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            for source in [
                "-({job=\"x\"} @ 1)",
                "+(-({job=\"x\"} @ 1))",
                "-(-({job=\"x\"} @ 1))",
                "-({job=\"x\"} @ start())",
                "(-({job=\"x\"} @ 1))*time()",
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                for request in [
                    QueryRequest::Instant { time_ms: 1000 },
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 1000,
                        step_ms: 1000,
                    },
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                ] {
                    let result = query.collect(&provider, request, &control);
                    if delayed {
                        assert!(result.is_ok(), "{source}/{request:?}");
                    } else {
                        assert!(
                            matches!(
                                result,
                                Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                                    "unexpected number of samples"
                                )))
                            ),
                            "{source}/{request:?}"
                        );
                    }
                }
            }
            for (source, empty) in [
                ("histogram_count(-({job=\"x\"} @ 1))", !delayed),
                ("(-({job=\"x\"} @ 1))*2", false),
                ("scalar(-({job=\"x\"} @ 1))", false),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let (result, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(result.series.is_empty(), empty, "{source}/{delayed}");
            }
            let query = engine
                .compile(b"timestamp(-({job=\"x\"} @ 1))", options(delayed), &control)
                .unwrap();
            let error = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap_err();
            if delayed {
                assert!(is_duplicate(&error));
            } else {
                assert!(matches!(
                    error,
                    ExecutionError::Evaluation(EvaluationError::Invalid(
                        "unexpected number of samples"
                    ))
                ));
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn vector_consumers_keep_histograms_before_the_first_collision_and_block_later_heads() {
    use crate::testing::samples::{Sample, SampleValue};
    fn float(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 - 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(if index == 1 {
                1.0
            } else {
                f64::from_bits(0x7ff0_0000_0000_0002)
            }),
        }
    }
    fn histogram(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 - 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 8.0,
                sum: 7.0,
                ..crate::histogram::FloatHistogram::default()
            }),
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = mixed_alias_provider(page);
        provider.series[0].source.sample = float;
        provider.series[1].source.sample = histogram;
        let engine = Engine::default();
        let control = Control::default();
        let mut settings = options(false);
        settings.lookback_ms = 500;
        for (source, times, values) in [
            ("histogram_count(-({job=\"x\"}))", &[-1000][..], &[-8.0][..]),
            (
                "timestamp(-({job=\"x\"}))",
                &[-1000, 0][..],
                &[-1.0, 0.0][..],
            ),
        ] {
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            let (result, _) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: -1000,
                        end_ms: 1000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(
                result.series[0]
                    .points
                    .iter()
                    .map(|point| point.time_ms)
                    .collect::<Vec<_>>(),
                times
            );
            for (point, expected) in result.series[0].points.iter().zip(values) {
                let OwnedValue::Float(value) = point.value else {
                    unreachable!()
                };
                assert_eq!(value, *expected);
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn native_maps_preserve_results_and_apply_source_copy_between_operators() {
    use crate::histogram::{FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                schema: -53,
                count: 3.0,
                sum: 5.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 2,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0, 2.0].into()),
                custom_values: Some(vec![1.0].into()),
                ..FloatHistogram::default()
            }),
        }
    }
    // Pinned Go Copy canonicalizes custom zero_count before each arithmetic operator.
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(3, page, 1);
        provider.series[0].source.sample = sample;
        provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            for (source, zero, count, sum) in [
                ("m / 0", f64::NAN, f64::INFINITY, f64::INFINITY),
                ("+(m / 0)", f64::NAN, f64::INFINITY, f64::INFINITY),
                ("(m / 0) * -1", -0.0, f64::NEG_INFINITY, f64::NEG_INFINITY),
                ("-(m / 0)", -0.0, f64::NEG_INFINITY, f64::NEG_INFINITY),
                ("m * 0", 0.0, 0.0, 0.0),
                ("m * -1", -0.0, -3.0, -5.0),
                ("-m", -0.0, -3.0, -5.0),
                ("-(-m)", -0.0, 3.0, 5.0),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                for request in [
                    QueryRequest::Instant { time_ms: 3500 },
                    QueryRequest::Range {
                        start_ms: 1500,
                        end_ms: 3500,
                        step_ms: 1000,
                    },
                ] {
                    let (result, _) = query.collect(&provider, request, &control).unwrap();
                    assert!(result.annotations.is_empty());
                    assert_eq!(result.series.len(), 1);
                    assert!(result.series[0].labels.0.is_empty());
                    for point in result.series[0].points.iter() {
                        let OwnedValue::Histogram(value) = &point.value else {
                            unreachable!()
                        };
                        let value = value.as_ref();
                        if zero.is_nan() {
                            assert!(value.zero_count.is_nan(), "{source}");
                        } else {
                            assert_eq!(value.zero_count.to_bits(), zero.to_bits(), "{source}");
                        }
                        assert_eq!(value.count.to_bits(), count.to_bits(), "{source}");
                        assert_eq!(value.sum.to_bits(), sum.to_bits(), "{source}");
                    }
                }
            }
            for (source, message) in [
                (
                    "m == bool 1",
                    "PromQL info: incompatible sample types encountered for binary operator \"==\": histogram == float (1:1)",
                ),
                (
                    "0 / m",
                    "PromQL info: incompatible sample types encountered for binary operator \"/\": float / histogram (1:1)",
                ),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let (result, _) = query
                    .collect(&provider, QueryRequest::Instant { time_ms: 3500 }, &control)
                    .unwrap();
                assert!(result.series.is_empty());
                assert_eq!(result.annotations.len(), 1);
                assert_eq!(
                    result.annotations.iter().next().unwrap().message,
                    message.as_bytes()
                );
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn native_projections_filter_floats_and_preserve_source_metadata_policy() {
    use crate::histogram::{FloatHistogram, HistogramBounds, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: if index == 1 {
                SampleValue::Float(12.0)
            } else {
                SampleValue::FloatHistogram(FloatHistogram {
                    schema: -53,
                    count: 2.0,
                    sum: if index == 3 {
                        f64::from_bits(0x7ff0_0000_0000_0002)
                    } else {
                        4.0
                    },
                    positive_spans: Some(
                        vec![Span {
                            offset: 1,
                            length: 2,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![1.0, 1.0].into()),
                    custom_values: Some(HistogramBounds::from(vec![0.0, 2.0, 4.0])),
                    ..FloatHistogram::default()
                })
            },
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(4, page, 1);
        provider.series[0].source.sample = sample;
        provider.series[0].labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (b"__type__".to_vec(), b"histogram".to_vec()),
            (b"__unit__".to_vec(), b"seconds".to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
        for delayed in [false, true] {
            for (function, expected) in [
                ("histogram_count", 2.0f64),
                ("histogram_sum", 4.0),
                ("histogram_avg", 2.0),
                ("histogram_stdvar", 1.0),
                ("histogram_stddev", 1.0),
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("{function}(m)").as_bytes(),
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                for time_ms in [1000, 2000, 3500, 4000] {
                    let (result, observations) = query
                        .collect(&provider, QueryRequest::Instant { time_ms }, &control)
                        .unwrap();
                    assert!(result.annotations.is_empty());
                    assert_eq!(
                        result.series.len(),
                        usize::from(time_ms == 1000 || time_ms == 3500)
                    );
                    if let Some(series) = result.series.first() {
                        assert_eq!(float_bits(&series.points[0]), expected.to_bits());
                        assert_eq!(series.labels.0.len(), if delayed { 1 } else { 3 });
                        assert!(
                            series
                                .labels
                                .0
                                .iter()
                                .all(|label| label.name.as_ref() != b"__name__")
                        );
                    }
                    assert_eq!(
                        observations.memory[MemoryKind::Workspace as usize].current,
                        0
                    );
                }
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
            let engine = Engine::default();
            let control = Control::default();
            for (source, expected) in [
                ("timestamp(m)", 3.0f64),
                ("timestamp(m @ 2)", 2.0),
                ("timestamp(m offset 1s)", 2.0),
                ("timestamp(timestamp(m))", 3.5),
                ("timestamp(histogram_sum(m))", 3.5),
                ("timestamp(last_over_time((m[3s])))", 3.5),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let (result, _) = query
                    .collect(&provider, QueryRequest::Instant { time_ms: 3500 }, &control)
                    .unwrap();
                assert_eq!(result.series.len(), 1);
                assert_eq!(
                    float_bits(&result.series[0].points[0]),
                    expected.to_bits(),
                    "{source}"
                );
                assert_eq!(result.series[0].labels.0.len(), 1);
            }
            engine.accounting.snapshot().assert_memory_released();
        }
        provider.assert_closed();
    }
}

#[test]
fn fixed_timestamp_offsets_preserve_lookup_and_original_storage_scopes() {
    for page in [1, 17, 1024] {
        let provider = FixtureProvider::new(6, page, 1);
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            let options = EngineOptions {
                lookback_ms: 2000,
                ..options(delayed)
            };
            for (source, expected) in [
                ("timestamp(counter_total @ end() offset (step()+1ms))", None),
                (
                    "timestamp(counter_total @ end() offset (-step()-1ms))",
                    Some(4.0f64),
                ),
                ("timestamp(counter_total @ 4 offset 1701ms)", None),
                (
                    "timestamp(counter_total @ start() offset -1701ms)",
                    Some(4.0),
                ),
                (
                    "timestamp(counter_total @ end() offset (step()+1ms)) + scalar(counter_total @ end()) * 0",
                    Some(4.0),
                ),
                (
                    "timestamp((counter_total @ end() offset (step()+1ms))*1)",
                    Some(4.0),
                ),
                (
                    "timestamp((counter_total @ end() offset (-step()-1ms)))",
                    Some(4.0),
                ),
                ("timestamp(counter_total offset 1701ms)", Some(2.0)),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options, &control)
                    .unwrap();
                let (result, observations) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 4000,
                            end_ms: 4000,
                            step_ms: 1700,
                        },
                        &control,
                    )
                    .unwrap();
                assert!(result.annotations.is_empty(), "{source}");
                assert_eq!(
                    result.series.len(),
                    usize::from(expected.is_some()),
                    "{source}"
                );
                if let Some(value) = expected {
                    let points = &result.series[0].points;
                    assert_eq!(points.len(), 1, "{source}");
                    assert_eq!(points[0].time_ms, 4000, "{source}");
                    assert_eq!(float_bits(&points[0]), value.to_bits(), "{source}");
                }
                assert_eq!(
                    observations.memory[MemoryKind::Workspace as usize].current,
                    0
                );
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn parenthesized_cleanup_checks_the_retained_root_matrix() {
    // Pinned engine.go cleans the complete matrix after transparent parentheses.
    for page_size in [1, 17, 1024] {
        let engine = Engine::default();
        let control = Control::default();
        let mut provider = FixtureProvider::new(2, page_size, 2);
        for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
            series.labels = vec![
                (b"__name__".to_vec(), name.to_vec()),
                (b"tag".to_vec(), b"x".to_vec()),
            ];
        }
        for expression in [
            "-{tag=\"x\"}",
            "abs({tag=\"x\"})",
            "{tag=\"x\"} * 1",
            "-{tag=\"x\"} @1",
            "abs({tag=\"x\"} @1)",
            "{tag=\"x\"} @1 * 1",
        ] {
            for wrappers in 0..=2 {
                let source = format!(
                    "{}{}{}",
                    "(".repeat(wrappers),
                    expression,
                    ")".repeat(wrappers)
                );
                let query = engine
                    .compile(source.as_bytes(), options(true), &control)
                    .unwrap();
                for request in [
                    QueryRequest::Instant { time_ms: 1000 },
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 1000,
                        step_ms: 1000,
                    },
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 2000,
                        step_ms: 1000,
                    },
                ] {
                    let result = query.collect(&provider, request, &control);
                    assert!(result.as_ref().is_err_and(is_duplicate), "{source}");
                    provider.assert_closed();
                }
            }
        }
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn pointwise_calls_check_output_duplicates_in_both_query_modes() {
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[1].labels = provider.series[0].labels.clone();
    provider.series[0].labels[0].1 = b"a".to_vec();
    provider.series[1].labels[0].1 = b"b".to_vec();
    for delayed in [false, true] {
        let query = engine
            .compile(b"timestamp({job=\"worker\"})", options(delayed), &control)
            .unwrap();
        assert!(matches!(
            query.collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control),
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                "vector cannot contain metrics with the same labelset"
            )))
        ));
        assert!(matches!(
            query.collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 2000,
                    step_ms: 1000
                },
                &control
            ),
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                "vector cannot contain metrics with the same labelset"
            )))
        ));
    }
    provider.assert_closed();
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn numeric_map_parameters_keep_history_independent_working_memory() {
    fn sample(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::Float(-13.7);
        sample
    }
    for page in [1, 17, 1024] {
        let mut peaks = Vec::new();
        for count in [2048, 100_000] {
            let mut provider = FixtureProvider::new(count, page, 1);
            provider.series[0].source.sample = sample;
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    b"round(abs(counter_total),scalar(vector(0.5)))",
                    EngineOptions {
                        lookback_ms: 200_000_000,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let (result, observations) = query
                .collect(
                    &provider,
                    QueryRequest::Instant {
                        time_ms: count as i64 * 1000,
                    },
                    &control,
                )
                .unwrap();
            assert!(result.annotations.is_empty());
            assert_eq!(result.series.len(), 1);
            assert_eq!(float_bits(&result.series[0].points[0]), 13.5f64.to_bits());
            assert!(
                result.series[0]
                    .labels
                    .0
                    .iter()
                    .all(|label| !metadata(&label.name))
            );
            let cursor = &provider.series[0].source.counters;
            assert_eq!(cursor.peak.load(std::sync::atomic::Ordering::Relaxed), 1);
            assert!(observations.samples_fetched >= count as u64);
            peaks.push(observations.memory[MemoryKind::Workspace as usize].peak);
            provider.assert_closed();
            drop(result);
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(peaks[0], peaks[1]);
    }
}

#[test]
fn failed_compilation_releases_prior_matchers_and_retains_regex_error_bytes() {
    let engine = Engine::default();
    let error = engine
        .compile(
            b"counter_total{good=~\"a[^0-9]+c\",bad=~\"(\"}",
            EngineOptions::default(),
            &Control::default(),
        )
        .err()
        .unwrap();
    let CompileError::Parse(errors) = &error else {
        panic!("expected parse error")
    };
    assert_eq!(errors.len(), 1);
    assert!(errors[0].message.starts_with(b"error parsing regexp:"));
    let observed = engine.accounting.snapshot();
    let compiled = observed.memory[MemoryKind::Compiled as usize];
    assert_eq!(
        compiled.current,
        (errors.capacity() * size_of::<crate::frontend::ast::ParseError>()
            + errors
                .iter()
                .map(|error| error.message.capacity())
                .sum::<usize>()) as u64
    );
    assert!(compiled.peak > compiled.current);
    let estimated = observed.memory[MemoryKind::RegexEstimate as usize];
    assert!(estimated.peak > 0);
    assert_eq!(estimated.current, 0);
    drop(error);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn empty_selector_validation_observes_matcher_search_and_releases_the_plan() {
    let engine = Engine::default();
    assert!(matches!(
        engine.compile(
            b"{l=~\"a*\"}",
            EngineOptions::default(),
            &Control::default()
        ),
        Err(CompileError::Parse(_))
    ));
    let observed = engine.accounting.snapshot();
    // Empty-label validation needs the match, without exporting capture ranges.
    assert_eq!(observed.memory[MemoryKind::Workspace as usize].peak, 0);
    assert!(observed.memory[MemoryKind::RegexEstimate as usize].peak > 0);
    observed.assert_memory_released();
}

#[test]
fn parse_error_clone_retains_only_its_message_after_engine_and_list_release() {
    let engine = Engine::default();
    let observer = engine.accounting.clone();
    let error = engine
        .compile(b"sum()", EngineOptions::default(), &Control::default())
        .err()
        .unwrap();
    let CompileError::Parse(errors) = &error else {
        panic!("expected parse error")
    };
    assert_eq!(errors.len(), 1);
    assert_eq!(
        errors[0].message.as_ref(),
        b"no arguments for aggregate expression provided"
    );
    let retained = errors[0].clone();
    let bytes = retained.message.capacity() as u64;
    drop(error);
    drop(engine);
    let observed = observer.snapshot();
    assert_eq!(
        observed.memory[MemoryKind::Compiled as usize].current,
        bytes
    );
    assert_eq!(
        observed.memory[MemoryKind::Accounting as usize].current,
        EngineAccounting::allocation_bytes() + QueryAccounting::allocation_bytes()
    );
    assert!(observed.memory[MemoryKind::Compiled as usize].released > 0);
    drop(retained);
    observer.snapshot().assert_memory_released();
}

#[test]
fn narrow_selection_retains_only_matches_from_a_large_unfiltered_catalog() {
    use std::sync::atomic::Ordering;
    for wanted in ["000000", "absent"] {
        let mut peaks = Vec::new();
        for metrics in [100, 100_000] {
            let engine = Engine::default();
            let mut provider = FixtureProvider::new(1, 1, metrics);
            for (index, series) in provider.series.iter_mut().enumerate() {
                series.labels[1].1 = format!("{index:06}").into_bytes();
                if index != 0 || wanted == "absent" {
                    series.source.fail_page = Some(0);
                }
            }
            let source = format!("counter_total{{instance=\"{wanted}\"}}");
            let control = Control::default();
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let (result, observed) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            let expected = usize::from(wanted != "absent");
            assert_eq!(result.series.len(), expected);
            if expected == 1 {
                assert_eq!(result.series[0].points.len(), 3);
                assert_eq!(float_bits(&result.series[0].points[0]), 1.0f64.to_bits());
            }
            assert_eq!(
                provider.counts.series_opened.load(Ordering::Relaxed),
                metrics
            );
            assert_eq!(provider.counts.selections_opened.load(Ordering::Relaxed), 1);
            let cursors = provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed);
            assert_eq!(cursors != 0, expected != 0);
            peaks.push(observed.memory[MemoryKind::Workspace as usize].peak);
            drop(result);
            drop(query);
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(
            peaks[0], peaks[1],
            "nonmatching metadata must not remain in the query catalog"
        );
    }
}

#[test]
fn provider_and_core_regex_filtering_use_the_execution_owner() {
    for filter in [false, true] {
        let engine = Engine::default();
        let mut provider = FixtureProvider::new(1, 1, 4);
        provider.filter_selectors = filter;
        for (series, instance) in provider.series.iter_mut().zip([
            b"a\xffbc".as_slice(),
            b"a\xff9c",
            b"unrelated",
            b"abc",
        ]) {
            series.labels[1].1 = instance.to_vec();
        }
        let control = Control::default();
        let query = engine
            .compile(
                b"counter_total{instance=~\"a[^0-9]+c\"}",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let compiled = query.accounting.snapshot();
        let (result, observed) = query
            .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .unwrap();
        assert_eq!(result.series.len(), 2);
        for series in &*result.series {
            assert_eq!(series.points.len(), 1);
            assert_eq!(float_bits(&series.points[0]), 1.0f64.to_bits());
        }
        assert_eq!(query.accounting.snapshot(), compiled);
        for kind in [
            MemoryKind::Workspace,
            MemoryKind::RegexEstimate,
            MemoryKind::ProviderHeld,
        ] {
            assert!(
                observed.memory[kind as usize].peak > 0,
                "{kind:?} filter {filter}"
            );
            assert_eq!(observed.memory[kind as usize].current, 0);
        }
        assert_eq!(observed.memory[MemoryKind::Compiled as usize].acquired, 0);
        provider.assert_closed();
        drop(query);
        drop(provider);
        let retained = engine.accounting.snapshot();
        assert_eq!(retained.memory[MemoryKind::Compiled as usize].current, 0);
        assert_eq!(
            retained.memory[MemoryKind::RegexEstimate as usize].current,
            0
        );
        assert!(retained.memory[MemoryKind::Result as usize].current > 0);
        drop(result);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn interrupted_provider_matcher_copy_releases_bytes_before_open_publication() {
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.filter_selectors = true;
    let compile_control = Control::default();
    let source = [b"m{l=\"".as_slice(), &vec![b'a'; 400_000], b"\"}"].concat();
    let query = engine
        .compile(&source, EngineOptions::default(), &compile_control)
        .unwrap();
    let baseline = query.accounting.snapshot();
    let Expr::Selector(selector) = &query.expression.arena[query.expression.root].expression else {
        panic!("expected selector")
    };
    let account = engine.accounting.query();
    let control = Control::default();
    let bounds = TimeBounds {
        start_ms: 0,
        end_ms: 1000,
    };
    let scope = provider.open(bounds, &control).unwrap();
    let selection = crate::testing::test_storage::interrupt_during(&account, &control, || {
        scope.select(
            crate::storage::SelectionRequest {
                matchers: &selector.matchers,
                bounds,
                hints: crate::storage::SelectionHints::default(),
                accounting: Some(&account),
            },
            &control,
        )
    });
    assert!(matches!(
        selection,
        Err(StorageError::Interrupted(Interrupted::Cancelled))
    ));
    assert_eq!(
        provider
            .counts
            .selections_opened
            .load(std::sync::atomic::Ordering::Relaxed),
        0
    );
    assert_eq!(
        provider
            .counts
            .selections_closed
            .load(std::sync::atomic::Ordering::Relaxed),
        0
    );
    assert_eq!(query.accounting.snapshot(), baseline);
    assert!(account.snapshot().memory[MemoryKind::ProviderHeld as usize].peak > 0);
    drop(selection);
    drop(scope);
    provider.assert_closed();
    account.snapshot().assert_memory_released();
    drop(account);
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn complete_grouped_rate_threshold_pages_and_owned_release() {
    for page_size in [1, 17, 1024] {
        let provider = FixtureProvider::new(10_000, page_size, 2);
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(
                b"sum by(job)(rate(counter_total[10000s])) >= bool 2",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let (result, observations) = query
            .collect(
                &provider,
                QueryRequest::Instant {
                    time_ms: 10_000_000,
                },
                &control,
            )
            .unwrap();
        provider.assert_closed();
        // Both members supply the one rate operand at this tick.
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .peak
                .load(Ordering::Relaxed),
            2
        );
        assert_eq!(
            observations.samples_fetched,
            provider.series[0]
                .source
                .counters
                .samples_returned
                .load(Ordering::Relaxed) as u64
        );
        assert_eq!(
            observations.memory[MemoryKind::Workspace as usize].current,
            0
        );
        assert_eq!(
            observations.memory[MemoryKind::ProviderHeld as usize].current,
            0
        );
        assert_eq!(result.series.len(), 1);
        assert_eq!(result.series[0].labels.0.len(), 1);
        assert_eq!(&*result.series[0].labels.0[0].name, b"job");
        assert_eq!(&*result.series[0].labels.0[0].value, b"worker");
        assert!(matches!(
            result.series[0].points[0].value,
            OwnedValue::Float(0.0)
        ));
        drop(query);
        drop(provider);
        assert_eq!(
            engine.accounting.snapshot().memory[MemoryKind::Compiled as usize].current,
            0
        );
        assert!(engine.accounting.snapshot().memory[MemoryKind::Result as usize].current > 0);
        assert_eq!(&*result.series[0].labels.0[0].value, b"worker");
        drop(result);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[derive(Default)]
struct RecordingSink {
    begun: bool,
    chunks: usize,
    committed: bool,
    aborted: bool,
    fail_after: Option<usize>,
    cancel: Option<crate::storage::Cancellation>,
    panic_after: Option<usize>,
    reference_accounting: Option<EngineAccounting>,
    fail_begin: bool,
    fail_commit: bool,
    panic_abort: bool,
}
impl RecordingSink {
    fn assert_reference_live(&self) {
        if let Some(accounting) = &self.reference_accounting {
            let observed = accounting.snapshot().cancellation_references;
            assert!(observed.engine_owned.current + observed.external.current > 0);
        }
    }
}
impl OutputSink for RecordingSink {
    fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
        self.assert_reference_live();
        self.begun = true;
        if self.fail_begin {
            return Err(b"sink begin failure".to_vec().into());
        }
        Ok(())
    }
    fn chunk(&mut self, _: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
        self.assert_reference_live();
        self.chunks += 1;
        assert_ne!(self.panic_after, Some(self.chunks), "injected output panic");
        if let Some(cancel) = &self.cancel
            && self.chunks == 2
        {
            cancel.cancel();
        }
        if self.fail_after == Some(self.chunks) {
            return Err(b"sink failure".to_vec().into());
        }
        Ok(())
    }
    fn commit(&mut self, observations: &QueryObservations) -> Result<(), AccountedVec<u8>> {
        self.assert_reference_live();
        if self.reference_accounting.is_some() {
            let refs = observations.cancellation_references;
            assert_eq!(refs.engine_owned.current + refs.external.current, 1);
            assert_eq!(
                observations.memory[MemoryKind::Accounting as usize].current,
                QueryAccounting::allocation_bytes()
            );
        }
        if self.fail_commit {
            return Err(b"sink commit failure".to_vec().into());
        }
        self.committed = true;
        Ok(())
    }
    fn abort(&mut self) {
        self.assert_reference_live();
        self.committed = false;
        self.aborted = true;
        assert!(!self.panic_abort, "synthetic sink abort panic");
    }
}

#[test]
fn control_references_survive_sink_failures_and_release_before_final_reports() {
    for owned in [false, true] {
        for stage in 0..7 {
            let engine = Engine::default();
            let provider = FixtureProvider::new(10, 1, 1);
            let control = Control {
                cancellation: if owned {
                    engine.cancellation()
                } else {
                    crate::storage::Cancellation::default()
                },
                deadline: None,
            };
            let query = engine
                .compile(b"counter_total", EngineOptions::default(), &control)
                .unwrap();
            let mut sink = RecordingSink {
                reference_accounting: Some(engine.accounting.clone()),
                fail_begin: stage == 1,
                fail_after: (stage == 2 || stage == 5).then_some(1),
                fail_commit: stage == 3,
                panic_after: (stage == 4).then_some(1),
                panic_abort: stage == 5,
                cancel: (stage == 6).then(|| control.cancellation.clone()),
                ..RecordingSink::default()
            };
            let report = query.execute_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 10000,
                    step_ms: 1000,
                },
                &control,
                &mut sink,
            );
            assert_eq!(report.result.is_ok(), stage == 0);
            assert_eq!(sink.aborted, stage != 0);
            if stage == 4 || stage == 5 {
                assert!(matches!(report.result, Err(ExecutionError::Internal)));
            }
            report.assert_retained_callback_error_memory();
            let refs = report.observations.cancellation_references;
            let entry = if owned {
                refs.engine_owned
            } else {
                refs.external
            };
            assert!(entry.acquired > 0);
            assert_eq!(entry.acquired, entry.released);
            provider.assert_closed();
            drop((query, control, sink, report));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn compile_and_invalid_execution_return_balanced_control_references() {
    let engine = Engine::default();
    let control = Control {
        cancellation: engine.cancellation(),
        deadline: None,
    };
    let current = engine.accounting.snapshot().memory[MemoryKind::Accounting as usize].current;
    assert!(matches!(
        engine.compile(b"(", EngineOptions::default(), &control),
        Err(CompileError::Parse(_))
    ));
    let query = engine
        .compile(b"counter_total", EngineOptions::default(), &control)
        .unwrap();
    assert_eq!(
        query
            .accounting
            .snapshot()
            .cancellation_references
            .engine_owned
            .current,
        0
    );
    control.cancellation.cancel();
    assert!(matches!(
        engine.compile(b"(", EngineOptions::default(), &control),
        Err(CompileError::Interrupted(Interrupted::Cancelled))
    ));
    let provider = FixtureProvider::new(1, 1, 1);
    for request in [
        QueryRequest::Range {
            start_ms: 2000,
            end_ms: 1000,
            step_ms: 1000,
        },
        QueryRequest::Range {
            start_ms: 0,
            end_ms: 1000,
            step_ms: 0,
        },
    ] {
        let report = query.collect_reported(&provider, request, &control);
        assert!(matches!(
            report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                "invalid range query times"
            )))
        ));
        report.observations.assert_memory_released();
        assert_eq!(
            report
                .observations
                .cancellation_references
                .engine_owned
                .acquired,
            1
        );
    }
    let report =
        query.collect_reported(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
    assert!(matches!(
        report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
            Interrupted::Cancelled
        )))
    ));
    report.observations.assert_memory_released();
    provider.assert_closed();
    drop(query);
    assert_eq!(
        engine.accounting.snapshot().memory[MemoryKind::Accounting as usize].current,
        current
    );
    let refs = engine
        .accounting
        .snapshot()
        .cancellation_references
        .engine_owned;
    assert_eq!(refs.current, 0);
    assert_eq!(refs.acquired, refs.released);
    drop(control);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn empty_and_populated_results_retain_their_query_roots_after_engine_close() {
    for expression in [
        b"1".as_slice(),
        b"counter_total > 1000000",
        b"counter_total",
    ] {
        let engine = Engine::default();
        let observer = engine.accounting.clone();
        let provider = FixtureProvider::new(1, 1, 1);
        let control = Control {
            cancellation: engine.cancellation(),
            deadline: None,
        };
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let (result, observed) = query
            .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .unwrap();
        assert_eq!(
            observed.memory[MemoryKind::Accounting as usize].current,
            QueryAccounting::allocation_bytes()
        );
        assert_eq!(observed.cancellation_references.engine_owned.current, 0);
        provider.assert_closed();
        drop((engine, query, control, provider));
        assert_eq!(
            observer.snapshot().memory[MemoryKind::Accounting as usize].current,
            EngineAccounting::allocation_bytes() + QueryAccounting::allocation_bytes()
        );
        if expression != b"counter_total" {
            observer.snapshot().assert_memory_released_with_queries(1);
        }
        drop(result);
        observer.snapshot().assert_memory_released();
    }
}

#[test]
fn retained_provider_accounts_and_scope_failures_preserve_root_lifetimes() {
    use crate::{
        storage::{ProviderResources, SelectionRequest},
        testing::test_storage::{FixtureQuery, FixtureSelection},
    };
    use std::cell::RefCell;
    struct HeldProvider {
        inner: FixtureProvider,
        retained: RefCell<Option<QueryAccounting>>,
        engine: EngineAccounting,
        failure: u8,
    }
    struct HeldQuery<'a> {
        inner: FixtureQuery<'a>,
        provider: &'a HeldProvider,
    }
    impl Provider for HeldProvider {
        type Query<'a> = HeldQuery<'a>;
        fn open(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Query<'_>, StorageError> {
            assert_eq!(
                self.engine
                    .snapshot()
                    .cancellation_references
                    .engine_owned
                    .current,
                1
            );
            if self.failure == 1 {
                return Err(StorageError::Invalid("synthetic scope open failure"));
            }
            Ok(HeldQuery {
                inner: self.inner.open(bounds, control)?,
                provider: self,
            })
        }
    }
    impl QueryProvider for HeldQuery<'_> {
        type Selection<'a>
            = FixtureSelection<'a>
        where
            Self: 'a;
        fn resources(&self) -> ProviderResources {
            self.inner.resources()
        }
        fn select(
            &self,
            request: SelectionRequest<'_>,
            control: &Control,
        ) -> Result<Self::Selection<'_>, StorageError> {
            let account = request
                .accounting
                .expect("observed provider account")
                .clone();
            assert_eq!(
                account
                    .snapshot()
                    .cancellation_references
                    .engine_owned
                    .current,
                1
            );
            *self.provider.retained.borrow_mut() = Some(account);
            if self.provider.failure == 2 {
                return Err(StorageError::Invalid("synthetic select failure"));
            }
            self.inner.select(request, control)
        }
    }
    impl Drop for HeldQuery<'_> {
        fn drop(&mut self) {
            assert_eq!(
                self.provider
                    .engine
                    .snapshot()
                    .cancellation_references
                    .engine_owned
                    .current,
                1
            );
        }
    }
    fn panic_sample(_: usize) -> crate::testing::samples::Sample {
        panic!("synthetic raw provider panic")
    }
    for failure in 0..6 {
        let engine = Engine::default();
        let control = Control {
            cancellation: engine.cancellation(),
            deadline: None,
        };
        let mut provider = HeldProvider {
            inner: FixtureProvider::new(1, 1, 1),
            retained: RefCell::new(None),
            engine: engine.accounting.clone(),
            failure,
        };
        if failure == 3 {
            provider.inner.series[0].source.fail_page = Some(0);
        }
        if failure == 4 {
            provider.inner.series[0].source.sample = panic_sample;
        }
        let expression = if failure == 5 {
            b"counter_total + on() (counter_total or vector(1))".as_slice()
        } else {
            b"counter_total"
        };
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
        assert_eq!(report.result.is_ok(), failure == 0);
        if failure == 4 {
            assert!(matches!(report.result, Err(ExecutionError::Internal)));
        }
        if failure == 5 {
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Runtime(_)))
            ));
        }
        assert_eq!(
            report
                .observations
                .cancellation_references
                .engine_owned
                .current,
            0
        );
        assert_eq!(
            report
                .observations
                .cancellation_references
                .engine_owned
                .acquired,
            report
                .observations
                .cancellation_references
                .engine_owned
                .released
        );
        provider.inner.assert_closed();
        drop((report, query, control));
        let retained_queries = u64::from(provider.retained.borrow().is_some());
        engine
            .accounting
            .snapshot()
            .assert_memory_released_with_queries(retained_queries);
        if let Some(account) = &*provider.retained.borrow() {
            account.snapshot().assert_memory_released();
        }
        provider.retained.borrow_mut().take();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[cfg(feature = "fixtures")]
#[test]
fn preparation_entries_observe_controls_on_failure_and_cancellation() {
    let engine = Engine::default();
    let control = Control {
        cancellation: engine.cancellation(),
        deadline: None,
    };
    let query = engine
        .compile(
            b"counter_total[step()*1:step()*1]",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    for selection in [false, true] {
        let before = engine
            .accounting
            .snapshot()
            .cancellation_references
            .engine_owned;
        let request = QueryRequest::Instant { time_ms: 4000 };
        let result = if selection {
            query.selection_fixture(request, &control)
        } else {
            query.preparation_fixture(request, &control)
        };
        assert!(matches!(result, Err(EvaluationError::Preparation(_))));
        let after = engine
            .accounting
            .snapshot()
            .cancellation_references
            .engine_owned;
        assert_eq!(after.current, 0);
        assert_eq!(after.acquired, before.acquired + 1);
        assert_eq!(after.released, before.released + 1);
    }
    drop(query);
    let query = engine
        .compile(b"counter_total", EngineOptions::default(), &control)
        .unwrap();
    control.cancellation.cancel();
    for selection in [false, true] {
        let before = engine
            .accounting
            .snapshot()
            .cancellation_references
            .engine_owned;
        let request = QueryRequest::Instant { time_ms: 4000 };
        let result = if selection {
            query.selection_fixture(request, &control)
        } else {
            query.preparation_fixture(request, &control)
        };
        assert!(matches!(
            result,
            Err(EvaluationError::Interrupted(Interrupted::Cancelled))
        ));
        let after = engine
            .accounting
            .snapshot()
            .cancellation_references
            .engine_owned;
        assert_eq!(after.current, 0);
        assert_eq!(after.acquired, before.acquired + 1);
        assert_eq!(after.released, before.released + 1);
    }
    drop((query, control));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn provisional_output_aborts_after_sink_failure_or_cancellation() {
    for cancel in [false, true] {
        let engine = Engine::default();
        let provider = FixtureProvider::new(10, 1, 1);
        let control = Control::default();
        let query = engine
            .compile(b"counter_total", EngineOptions::default(), &control)
            .unwrap();
        let mut sink = RecordingSink {
            fail_after: if cancel { None } else { Some(2) },
            cancel: cancel.then(|| control.cancellation.clone()),
            ..RecordingSink::default()
        };
        assert!(
            query
                .execute(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 10000,
                        step_ms: 1000
                    },
                    &control,
                    &mut sink
                )
                .is_err()
        );
        assert_eq!(sink.chunks, 2);
        assert!(!sink.committed);
        assert!(sink.aborted);
        provider.assert_closed();
        assert_eq!(engine.accounting.snapshot().active_executions, 0);
        assert_eq!(
            engine.accounting.snapshot().memory[MemoryKind::ProviderHeld as usize].current,
            0
        );
    }
}

#[test]
fn panic_discards_context_and_later_execution_still_works() {
    fn sample(index: usize) -> crate::testing::samples::Sample {
        assert_ne!(index, 4, "injected query panic");
        crate::testing::test_storage::counter(index)
    }
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(10, 1, 1);
    provider.series[0].source.sample = sample;
    let control = Control::default();
    let query = engine
        .compile(b"counter_total", EngineOptions::default(), &control)
        .unwrap();
    let mut sink = RecordingSink::default();
    assert!(matches!(
        query.execute(
            &provider,
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 10000,
                step_ms: 1000
            },
            &control,
            &mut sink
        ),
        Err(ExecutionError::Internal)
    ));
    assert!(sink.aborted && !sink.committed);
    provider.assert_closed();
    let (result, _) = query
        .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
        .unwrap();
    assert_eq!(result.series.len(), 1);
    provider.assert_closed();
}

#[test]
fn nested_aggregations_evaluate_without_recursion() {
    // Enough levels for recursion to overflow a test thread's default 2 MiB stack.
    const DEPTH: usize = 50_000;
    let mut source = b"sum(".repeat(DEPTH);
    source.extend_from_slice(b"counter_total");
    source.extend(std::iter::repeat_n(b')', DEPTH));
    let engine = Engine::default();
    let provider = FixtureProvider::new(1, 1, 1);
    let control = Control::default();
    let query = engine
        .compile(&source, EngineOptions::default(), &control)
        .unwrap();
    let (result, _) = query
        .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
        .unwrap();
    assert!(matches!(
        result.series[0].points[0].value,
        OwnedValue::Float(1.0)
    ));
    provider.assert_closed();
}

fn second_value(index: usize) -> crate::testing::samples::Sample {
    let mut sample = crate::testing::test_storage::counter(index);
    sample.value = crate::testing::samples::SampleValue::Float(2.0);
    sample
}
fn options(delayed: bool) -> EngineOptions {
    EngineOptions {
        delayed_name_removal: delayed,
        start_timestamps: delayed,
        ..EngineOptions::default()
    }
}
fn float_bits(point: &crate::model::result::OutputPoint) -> u64 {
    let OwnedValue::Float(value) = point.value else {
        panic!("expected float")
    };
    value.to_bits()
}
fn is_duplicate(error: &ExecutionError) -> bool {
    matches!(
        error,
        ExecutionError::Evaluation(EvaluationError::Invalid(
            "vector cannot contain metrics with the same labelset"
        ))
    )
}
#[test]
fn label_operations_replay_nested_source_free_and_grouped_children() {
    // Pinned functions.go:2483-2571 changes labels after complete child evaluation.
    type Labels = &'static [(&'static [u8], &'static [u8])];
    let cases: &[(&[u8], Labels, f64)] = &[
        (
            b"label_join(label_replace(vector(2),\"a\",\"one\",\"missing\",\".*\"),\"b\",\"/\",\"a\",\"missing\",\"a\")",
            &[(b"a", b"one"), (b"b", b"one//one")],
            2.0,
        ),
        (
            b"sum by (b) (label_join(label_replace(vector(2),\"a\",\"one\",\"missing\",\".*\"),\"b\",\"/\",\"a\"))",
            &[(b"b", b"one")],
            2.0,
        ),
        (
            b"label_replace(sum(vector(3)),\"a\",\"x\",\"missing\",\".*\")",
            &[(b"a", b"x")],
            3.0,
        ),
        (
            b"label_join(absent(m{job=\"demo\"}),\"a\",\"/\",\"job\",\"missing\")",
            &[(b"a", b"demo/"), (b"job", b"demo")],
            1.0,
        ),
    ];
    for delayed in [false, true] {
        let engine = Engine::default();
        let provider = FixtureProvider::new(0, 1, 0);
        let control = Control::default();
        for (expression, expected_labels, value) in cases {
            let query = engine
                .compile(expression, options(delayed), &control)
                .unwrap();
            let (result, observed) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(result.series.len(), 1, "{expression:?}");
            let series = &result.series[0];
            let labels: Vec<_> = series
                .labels
                .0
                .iter()
                .map(|label| (&label.name[..], &label.value[..]))
                .collect();
            assert_eq!(labels, *expected_labels, "{expression:?}");
            assert_eq!(series.points.len(), 3, "{expression:?}");
            for (index, point) in series.points.iter().enumerate() {
                assert_eq!(point.time_ms, (index as i64 + 1) * 1000);
                assert_eq!(float_bits(point), value.to_bits(), "{expression:?}");
            }
            assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
            provider.assert_closed();
        }
    }
}
#[test]
fn nested_label_replay_retains_disjoint_merged_rows_and_payload_bits() {
    fn first(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: [1000, 2000][index],
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(if index == 0 {
                -0.0
            } else {
                f64::from_bits(crate::model::value::STALE_NAN_BITS)
            }),
        }
    }
    fn second(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: [1000, 3000][index],
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(f64::from_bits(if index == 0 {
                crate::model::value::STALE_NAN_BITS
            } else {
                0x7ff8_0000_0000_0073
            })),
        }
    }
    let expression = b"label_replace(label_join(label_replace(counter_total,\"instance\",\"\",\"instance\",\".*\"),\"x\",\"/\",\"job\",\"missing\"),\"job\",\"renamed\",\"job\",\".*\")";
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut provider = FixtureProvider::new(2, page, 2);
            provider.series[0].source.sample = first;
            provider.series[1].source.sample = second;
            let engine = Engine::default();
            let control = Control::default();
            let mut settings = options(delayed);
            settings.lookback_ms = 1500;
            let query = engine.compile(expression, settings, &control).unwrap();
            let (result, observed) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 4000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(result.series.len(), 1);
            let series = &result.series[0];
            let labels: Vec<_> = series
                .labels
                .0
                .iter()
                .map(|label| (&label.name[..], &label.value[..]))
                .collect();
            assert_eq!(
                labels,
                [
                    (b"__name__".as_slice(), b"counter_total".as_slice()),
                    (b"job", b"renamed"),
                    (b"x", b"worker/")
                ]
            );
            let points: Vec<_> = series
                .points
                .iter()
                .map(|point| (point.time_ms, float_bits(point)))
                .collect();
            assert_eq!(
                points,
                [
                    (1000, (-0.0f64).to_bits()),
                    (3000, 0x7ff8_0000_0000_0073),
                    (4000, 0x7ff8_0000_0000_0073)
                ]
            );
            assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
            provider.assert_closed();
        }
    }
}
#[test]
fn label_replay_keeps_raw_workspace_independent_of_history_length() {
    for page in [1, 17, 1024] {
        let mut peaks = Vec::new();
        for count in [2048, 16384] {
            let engine = Engine::default();
            let provider = FixtureProvider::new(count, page, 2);
            let control = Control::default();
            let query = engine.compile(
                b"count(label_join(label_replace(counter_total,\"x\",\"$1\",\"job\",\"(.*)\"),\"y\",\"/\",\"x\",\"instance\"))",
                EngineOptions { lookback_ms: 1_000_000_000, ..EngineOptions::default() },
                &control,
            ).unwrap();
            let mut sink = RecordingSink::default();
            let observed = query
                .execute(
                    &provider,
                    QueryRequest::Instant {
                        time_ms: count as i64 * 1000,
                    },
                    &control,
                    &mut sink,
                )
                .unwrap();
            assert!(sink.committed && !sink.aborted);
            assert_eq!(observed.output_samples, 1);
            // Both members feed one selector below the label calls.
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .peak
                    .load(Ordering::Relaxed),
                2
            );
            peaks.push(
                [
                    MemoryKind::Workspace,
                    MemoryKind::ProviderHeld,
                    MemoryKind::BorrowedView,
                ]
                .map(|kind| {
                    let memory = observed.memory[kind as usize];
                    assert_eq!(memory.current, 0);
                    memory.peak
                }),
            );
            provider.assert_closed();
        }
        assert_eq!(peaks[0], peaks[1], "page {page}");
    }
}
#[test]
fn binary_cache_retains_false_first_writer_across_range_steps() {
    // Pinned resultMetric caches the undelimited side-label bytes before false-pair filtering.
    fn point<const FIRST: bool, const VALUE: u64>(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(f64::from_bits(
                if (index == 0) == FIRST {
                    VALUE
                } else {
                    crate::model::value::STALE_NAN_BITS
                },
            )),
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut provider = FixtureProvider::new(2, page, 4);
            provider.filter_selectors = true;
            for (index, series) in provider.series.iter_mut().enumerate() {
                series.labels = vec![(
                    b"__name__".to_vec(),
                    if index < 2 { b"a" } else { b"b" }.to_vec(),
                )];
                if index == 0 || index == 3 {
                    series.labels.push((b"k".to_vec(), b"x".to_vec()));
                }
            }
            provider.series[0].source.sample = point::<true, { 2.0f64.to_bits() }>;
            provider.series[1].source.sample = point::<false, { 7.0f64.to_bits() }>;
            provider.series[2].source.sample = point::<true, { 4.0f64.to_bits() }>;
            provider.series[3].source.sample = point::<false, { 5.0f64.to_bits() }>;
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    b"a > on() group_left(k) sum by(k)(b)",
                    options(delayed),
                    &control,
                )
                .unwrap();
            for range in [true, false] {
                let request = if range {
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 2000,
                        step_ms: 1000,
                    }
                } else {
                    QueryRequest::Instant { time_ms: 2000 }
                };
                let (result, observed) = query.collect(&provider, request, &control).unwrap();
                assert_eq!(result.series.len(), 1);
                let row = &result.series[0];
                let labels: Vec<_> = row
                    .labels
                    .0
                    .iter()
                    .map(|label| (&label.name[..], &label.value[..]))
                    .collect();
                let mut expected = vec![(b"__name__".as_slice(), b"a".as_slice())];
                if !range {
                    expected.push((b"k", b"x"));
                }
                assert_eq!(labels, expected);
                assert_eq!(row.points.len(), 1);
                assert_eq!(row.points[0].time_ms, 2000);
                assert_eq!(float_bits(&row.points[0]), 7.0f64.to_bits());
                assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
                provider.assert_closed();
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}
#[test]
fn aggregation_diagnostics_use_the_preprocessed_binary_child_span() {
    use crate::histogram::{FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn point<const DERIVED: bool>(index: usize) -> Sample {
        Sample {
            time_ms: 900 + index as i64 * 1000,
            start_time_ms: 0,
            value: if (index == 0) == DERIVED {
                SampleValue::FloatHistogram(FloatHistogram {
                    count: 3.0,
                    sum: 3.0,
                    positive_spans: Some(
                        vec![Span {
                            offset: 0,
                            length: 1,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![3.0].into()),
                    ..FloatHistogram::default()
                })
            } else {
                SampleValue::Float(if DERIVED { 1.0 } else { 5.0 })
            },
        }
    }
    let mut provider = FixtureProvider::new(2, 1, 2);
    provider.filter_selectors = true;
    for (index, series) in provider.series.iter_mut().enumerate() {
        series.labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (
                b"id".to_vec(),
                if index == 0 { &b"derived"[..] } else { b"raw" }.to_vec(),
            ),
        ];
    }
    provider.series[0].source.sample = point::<true>;
    provider.series[1].source.sample = point::<false>;
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        for (operator, position) in [
            ("sum", 19),
            ("avg", 19),
            ("min", 19),
            ("max", 19),
            ("stdvar", 22),
            ("stddev", 22),
        ] {
            if !delayed && matches!(operator, "sum" | "avg") {
                continue;
            }
            let source =
                format!("{operator} by(__name__)((m{{id=\"derived\"}}*1 or m{{id=\"raw\"}}))");
            let query = engine
                .compile(source.as_bytes(), options(delayed), &control)
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Instant { time_ms: 2000 },
                &control,
            );
            assert!(report.result.is_ok());
            assert_eq!(report.annotations.len(), 1, "{source}");
            for annotation in report.annotations.iter() {
                assert!(
                    annotation
                        .message
                        .ends_with(format!("(1:{position})").as_bytes()),
                    "{source}: {:?}",
                    annotation.message
                );
            }
            provider.assert_closed();
        }
    }
}
#[test]
fn binary_history_replay_keeps_one_cursor_and_constant_raw_workspace() {
    for expression in [
        b"count(counter_total and on(instance) counter_total)".as_slice(),
        b"sum(rate(counter_total[1000000s]) + on(instance) rate(counter_total[1000000s]))",
    ] {
        for page in [1, 17, 1024] {
            let mut peaks = Vec::new();
            for count in [2048, 16384] {
                let provider = FixtureProvider::new(count, page, 2);
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(
                        expression,
                        EngineOptions {
                            lookback_ms: 1_000_000_000,
                            ..EngineOptions::default()
                        },
                        &control,
                    )
                    .unwrap();
                let mut sink = RecordingSink::default();
                let observed = query
                    .execute(
                        &provider,
                        QueryRequest::Instant {
                            time_ms: count as i64 * 1000,
                        },
                        &control,
                        &mut sink,
                    )
                    .unwrap();
                assert!(sink.committed && !sink.aborted);
                assert_eq!(observed.output_samples, 1);
                // A set operand keeps both selectors' two members open. Instant
                // rate finishes one stored matrix before opening the next member.
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    if expression.starts_with(b"count") {
                        2 * 2
                    } else {
                        1
                    }
                );
                peaks.push(
                    [
                        MemoryKind::Workspace,
                        MemoryKind::ProviderHeld,
                        MemoryKind::BorrowedView,
                    ]
                    .map(|kind| {
                        let value = observed.memory[kind as usize];
                        assert_eq!(value.current, 0);
                        value.peak
                    }),
                );
                provider.assert_closed();
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
            assert_eq!(peaks[0], peaks[1], "{expression:?}, page {page}");
        }
    }
}
#[test]
fn binary_histogram_pairs_do_not_retain_a_vector_of_native_payloads() {
    use crate::histogram::{FloatHistogram, GAUGE, Span};
    use crate::testing::samples::{Sample, SampleValue};
    const BUCKETS: usize = 10_000;
    fn sample(_: usize) -> Sample {
        Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                schema: 8,
                reset_hint: GAUGE,
                count: BUCKETS as f64,
                sum: BUCKETS as f64,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: BUCKETS as u32,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0; BUCKETS].into()),
                ..FloatHistogram::default()
            }),
        }
    }
    for metrics in [4, 32] {
        let mut provider = FixtureProvider::new(1, 1, metrics);
        for series in &mut provider.series {
            series.source.sample = sample;
        }
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(
                b"histogram_sum(counter_total + on(instance) counter_total)",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let mut sink = RecordingSink::default();
        let observed = query
            .execute(
                &provider,
                QueryRequest::Instant { time_ms: 1000 },
                &control,
                &mut sink,
            )
            .unwrap();
        assert_eq!(observed.output_samples, metrics as u64);
        assert!(sink.committed && !sink.aborted);
        // Bound payload slots plus label metadata; retaining all 32 native values exceeds this envelope.
        assert!(
            observed.memory[MemoryKind::Workspace as usize].peak
                < (8 * BUCKETS * size_of::<f64>() + metrics * 4096) as u64
        );
        // Each selector occurrence opens one cursor for every matched member.
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .peak
                .load(Ordering::Relaxed),
            metrics * 2
        );
        provider.assert_closed();
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}
#[test]
fn empty_nested_binaries_evaluate_without_recursion() {
    // Enough levels for recursion to overflow a test thread's default 2 MiB stack.
    // Evaluation time grows faster than linearly here, so this stays below the other nesting tests.
    const DEPTH: usize = 3_000;
    let mut source = b"missing + (".repeat(DEPTH);
    source.extend_from_slice(b"missing");
    source.extend(std::iter::repeat_n(b')', DEPTH));
    let provider = FixtureProvider::new(0, 1, 0);
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(&source, EngineOptions::default(), &control)
        .unwrap();
    let (result, _) = query
        .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
        .unwrap();
    assert!(result.series.is_empty());
    provider.assert_closed();
}
#[test]
fn binary_late_child_failure_precedes_matching_and_replay_releases_sink_failures() {
    let mut provider = FixtureProvider::new(2, 1, 4);
    provider.filter_selectors = true;
    for (index, series) in provider.series.iter_mut().enumerate() {
        series.labels[0].1 = if index < 2 { b"a" } else { b"b" }.to_vec();
    }
    provider.series[3].source.fail_page = Some(1);
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(
            b"a + on(job) group_left b",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let report = query.collect_reported(
        &provider,
        QueryRequest::Range {
            start_ms: 1000,
            end_ms: 2000,
            step_ms: 1000,
        },
        &control,
    );
    assert!(matches!(
        report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Storage(
            StorageError::Provider(_)
        )))
    ));
    assert!(report.annotations.is_empty());
    provider.assert_closed();
    report.assert_retained_callback_error_memory();
    drop((report, query));
    for delayed in [false, true] {
        for failure in 0..3 {
            let provider = FixtureProvider::new(2, 1, 2);
            let control = Control::default();
            let query = engine
                .compile(
                    b"counter_total + on(instance) counter_total",
                    options(delayed),
                    &control,
                )
                .unwrap();
            let mut sink = RecordingSink {
                fail_after: (failure == 0).then_some(1),
                cancel: (failure == 1).then(|| control.cancellation.clone()),
                panic_after: (failure == 2).then_some(1),
                ..RecordingSink::default()
            };
            let report = query.execute_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 2000,
                    step_ms: 1000,
                },
                &control,
                &mut sink,
            );
            match failure {
                0 => assert!(
                    matches!(&report.result, Err(ExecutionError::Sink(bytes)) if &**bytes == b"sink failure")
                ),
                1 => assert!(matches!(
                    &report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                        Interrupted::Cancelled
                    )))
                )),
                2 => assert!(matches!(&report.result, Err(ExecutionError::Internal))),
                _ => unreachable!(),
            }
            assert!(sink.begun && sink.aborted && !sink.committed);
            report.assert_retained_callback_error_memory();
            provider.assert_closed();
            drop(query);
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}
#[test]
fn singleton_label_filters_avoid_quadratic_skipped_ordinal_walks() {
    let mut work = Vec::new();
    let mut nested_work = Vec::new();
    for count in [256, 1024] {
        let engine = Engine::default();
        let provider = FixtureProvider::new(1, 1, count);
        let control = Control::default();
        let mut costs = Vec::new();
        for expression in [
            b"count(label_join(counter_total,\"x\",\"/\",\"job\",\"instance\"))".as_slice(),
            b"count(label_join(label_join(counter_total,\"x\",\"/\",\"job\",\"instance\"),\"y\",\"/\",\"x\",\"instance\"))",
        ] {
            let query = engine
                .compile(expression, EngineOptions::default(), &control)
                .unwrap();
            let (result, observed) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            assert_eq!(
                float_bits(&result.series[0].points[0]),
                (count as f64).to_bits()
            );
            costs.push(observed.work);
            provider.assert_closed();
        }
        work.push(costs[0]);
        nested_work.push(costs[1] - costs[0]);
    }
    // A finite guard for repeated skipped-ordinal walks, not an overall complexity proof.
    assert!(work[1] < work[0] * 8, "{work:?}");
    assert!(nested_work[1] < nested_work[0] * 6, "{nested_work:?}");
}
#[test]
fn range_hash_collisions_wait_for_later_provider_errors_and_observe_controls() {
    const FIRST: &[u8] = b"Aaaaa\x00\x00\x00\x00\x00\x00\x00\x00";
    const SECOND: &[u8] = b"Bbbbb\x1d\x3c\xa5\x95\x96\x2f\x43\xdd";
    for page in [1, 17, 1024] {
        for prefix in [0, 2] {
            for mixed in [false, true] {
                for fail_later in [false, true] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let account = engine.accounting.query();
                    assert_ne!(FIRST, SECOND);
                    for value in [FIRST, SECOND] {
                        let mut labels =
                            crate::model::result::OwnedLabels::new(&account, MemoryKind::Workspace);
                        labels.push(b"a", value, &account, MemoryKind::Workspace);
                        assert_eq!(
                            crate::model::label_hash::full(&labels, &control, &account).unwrap(),
                            0x9c71_0b2e_3747_e3bd
                        );
                    }
                    drop(account);
                    let mut provider =
                        FixtureProvider::new(2, page, prefix + 2 + usize::from(fail_later));
                    for (index, series) in provider.series.iter_mut().enumerate() {
                        let value = if index == prefix {
                            FIRST.to_vec()
                        } else if index == prefix + 1 {
                            if prefix == 0 { SECOND } else { FIRST }.to_vec()
                        } else {
                            format!("unique{index}").into_bytes()
                        };
                        series.labels = vec![
                            (b"__name__".to_vec(), b"m".to_vec()),
                            (b"a".to_vec(), value),
                        ];
                    }
                    if mixed {
                        provider.series[prefix + 1].source.sample = native_range_sample;
                    }
                    if fail_later {
                        provider.series[prefix + 2].source.fail_position = Some(0);
                    }
                    let query = engine
                        .compile(b"avg_over_time(m[5m])", EngineOptions::default(), &control)
                        .unwrap();
                    let request = QueryRequest::Instant { time_ms: 2000 };
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    if fail_later {
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(bytes)
                            ))) if &**bytes == b"injected page failure"
                        ));
                    } else if prefix == 0 {
                        // Distinct complete labels remain separate on a true 64-bit hash alias.
                        assert!(report.result.is_ok());
                        assert_eq!(report.observations.output_samples, 2);
                    } else {
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                                "vector cannot contain metrics with the same labelset"
                            )))
                        ));
                    }
                    if fail_later || prefix != 0 {
                        assert!(sink.begun && sink.aborted && !sink.committed);
                        assert_eq!(sink.chunks, 0);
                        assert_eq!(report.observations.output_samples, 0);
                        report.assert_retained_callback_error_memory();
                    } else {
                        assert!(sink.begun && sink.committed && !sink.aborted);
                    }
                    assert!(report.annotations.is_empty());
                    for series in &provider.series[..prefix + 2] {
                        assert!(
                            series
                                .source
                                .counters
                                .samples_returned
                                .load(Ordering::Relaxed)
                                > 0
                        );
                    }
                    provider.assert_closed();
                    drop(report);
                    if prefix == 2 && !mixed && !fail_later {
                        // Cancel at the first page of the last member, after its peers were read.
                        provider.series[prefix + 1].source.cancel_position = Some(0);
                        let cancelled = Control::default();
                        let mut sink = RecordingSink::default();
                        let report =
                            query.execute_reported(&provider, request, &cancelled, &mut sink);
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Interrupted(Interrupted::Cancelled)
                            )))
                        ));
                        assert!(sink.begun && sink.aborted && !sink.committed);
                        assert_eq!(sink.chunks, 0);
                        report.assert_retained_callback_error_memory();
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
fn unequal_labels_with_the_same_full_hash_keep_separate_timelines() {
    // Go mergeSeriesWithSameLabelset keys only on Hash. The embedding preserves distinct labels on a true 64-bit alias.
    let [first_value, second_value] =
        crate::testing::test_storage::FULL_LABEL_HASH_COLLISION_VALUES;
    fn first(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: [1000, 2000][index],
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(if index == 0 {
                -0.0
            } else {
                f64::from_bits(crate::model::value::STALE_NAN_BITS)
            }),
        }
    }
    fn second(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: [1000, 3000][index],
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(f64::from_bits(if index == 0 {
                crate::model::value::STALE_NAN_BITS
            } else {
                0x7ff8_0000_0000_0073
            })),
        }
    }
    let engine = Engine::default();
    let account = engine.accounting.query();
    let control = Control::default();
    for value in [first_value, second_value] {
        let mut labels = crate::model::result::OwnedLabels::new(&account, MemoryKind::Workspace);
        labels.push(b"a", value, &account, MemoryKind::Workspace);
        assert_eq!(
            crate::model::label_hash::full(&labels, &control, &account).unwrap(),
            0x9c71_0b2e_3747_e3bd
        );
    }
    for page in [1, 17, 1024] {
        for overlap in [false, true] {
            let mut provider = FixtureProvider::new(2, page, 2);
            for (index, value) in [first_value, second_value].into_iter().enumerate() {
                provider.series[index].labels = vec![
                    (b"a".to_vec(), value.to_vec()),
                    (
                        b"id".to_vec(),
                        [b"first".as_slice(), b"second"][index].to_vec(),
                    ),
                ];
            }
            if !overlap {
                provider.series[0].source.sample = first;
                provider.series[1].source.sample = second;
            }
            let query = engine
                .compile(
                    b"label_replace({id=~\".+\"},\"id\",\"\",\"id\",\".*\")",
                    EngineOptions {
                        lookback_ms: 1500,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let result = query.collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 4000,
                    step_ms: 1000,
                },
                &control,
            );
            let (result, observed) = result.unwrap();
            assert_eq!(result.series.len(), 2);
            for (series, label) in result.series.iter().zip([first_value, second_value]) {
                assert_eq!(series.labels.0.len(), 1);
                assert_eq!(&*series.labels.0[0].name, b"a");
                assert_eq!(&*series.labels.0[0].value, label);
                let actual: Vec<_> = series
                    .points
                    .iter()
                    .map(|point| (point.time_ms, float_bits(point)))
                    .collect();
                // A point at 2s remains in the 1.5s lookback at 3s. A stale marker ends the carry.
                let expected = if overlap {
                    vec![
                        (1000, 1.0f64.to_bits()),
                        (2000, 2.0f64.to_bits()),
                        (3000, 2.0f64.to_bits()),
                    ]
                } else if label == first_value {
                    vec![(1000, (-0.0f64).to_bits())]
                } else {
                    vec![(3000, 0x7ff8_0000_0000_0073), (4000, 0x7ff8_0000_0000_0073)]
                };
                assert_eq!(actual, expected);
            }
            assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
            provider.assert_closed();
        }
    }
}
#[test]
fn histogram_hash_aliases_preserve_call_and_publication_boundaries() {
    fn native(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::FloatHistogram(
                crate::histogram::FloatHistogram {
                    zero_threshold: 1.0,
                    zero_count: 2.0,
                    count: 2.0,
                    ..Default::default()
                },
            ),
        }
    }
    fn first(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native(index);
        if index == 1 {
            sample.value = crate::testing::samples::SampleValue::Float(f64::from_bits(
                crate::model::value::STALE_NAN_BITS,
            ));
        }
        sample
    }
    fn second(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native(index);
        sample.time_ms = [1000, 3000][index];
        if index == 0 {
            sample.value = crate::testing::samples::SampleValue::Float(f64::from_bits(
                crate::model::value::STALE_NAN_BITS,
            ));
        }
        sample
    }
    let values = crate::testing::test_storage::FULL_LABEL_HASH_COLLISION_VALUES;
    let engine = Engine::default();
    let control = Control::default();
    for expression in [
        b"histogram_quantile(1,{__name__=~\"n.+\"})".as_slice(),
        b"histogram_fraction(-1,1,{__name__=~\"n.+\"})",
    ] {
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                for overlap in [false, true] {
                    let mut input = FixtureProvider::new(2, page, 2);
                    for (ordinal, row) in input.series.iter_mut().enumerate() {
                        row.labels = vec![
                            (b"__name__".to_vec(), [b"n0", b"n1"][ordinal].to_vec()),
                            (b"a".to_vec(), values[ordinal].to_vec()),
                        ];
                        row.source.sample = if overlap {
                            native
                        } else if ordinal == 0 {
                            first
                        } else {
                            second
                        };
                    }
                    let compiled = engine
                        .compile(
                            expression,
                            EngineOptions {
                                lookback_ms: 1500,
                                delayed_name_removal: delayed,
                                ..EngineOptions::default()
                            },
                            &control,
                        )
                        .unwrap();
                    let request = QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 4000,
                        step_ms: 1000,
                    };
                    let result = compiled.collect(&input, request, &control);
                    // Upstream rangeEval compares the immediate per-tick hashes. Delayed
                    // removal still has distinct metric names while the call is running.
                    if overlap && !delayed {
                        assert!(is_duplicate(&result.unwrap_err()));
                        input.assert_closed();
                        continue;
                    }
                    let (result, observed) = result.unwrap();
                    assert_eq!(result.series.len(), 2);
                    for (row, label) in result.series.iter().zip(values) {
                        assert_eq!(row.labels.0.len(), 1);
                        assert_eq!(&*row.labels.0[0].name, b"a");
                        assert_eq!(&*row.labels.0[0].value, label);
                        // The histograms occupy only the zero bucket. Both maps yield 1.
                        let times: &[i64] = if overlap {
                            &[1000, 2000, 3000]
                        } else if label == values[0] {
                            &[1000]
                        } else {
                            &[3000, 4000]
                        };
                        let actual: Vec<_> = row
                            .points
                            .iter()
                            .map(|point| (point.time_ms, float_bits(point)))
                            .collect();
                        let expected: Vec<_> =
                            times.iter().map(|&t| (t, 1.0f64.to_bits())).collect();
                        assert_eq!(actual, expected);
                    }
                    assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
                    input.assert_closed();
                }
            }
        }
    }
}

#[test]
fn empty_group_keys_remain_distinct_until_source_label_projection() {
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[0].labels = vec![
        (b"__name__".to_vec(), b"m".to_vec()),
        (b"job".to_vec(), vec![]),
    ];
    provider.series[1].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
    provider.series[1].source.sample = second_value;
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        for request in [
            QueryRequest::Instant { time_ms: 1000 },
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 1000,
                step_ms: 1000,
            },
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 3000,
                step_ms: 1000,
            },
        ] {
            for (expression, duplicate, bits) in [
                (
                    &b"sum by(job)(m)"[..],
                    delayed,
                    vec![1.0f64.to_bits(), 2.0f64.to_bits()],
                ),
                (&b"sum(sum by(job)(m))"[..], false, vec![3.0f64.to_bits()]),
                (&b"sum by(job)(m)+0"[..], true, vec![]),
                (&b"-sum by(job)(m)"[..], true, vec![]),
            ] {
                let query = engine
                    .compile(expression, options(delayed), &control)
                    .unwrap();
                let result = query.collect(&provider, request, &control);
                if duplicate {
                    assert!(is_duplicate(&result.unwrap_err()));
                } else {
                    let (result, _) = result.unwrap();
                    assert_eq!(result.series.len(), bits.len());
                    assert_eq!(
                        result
                            .series
                            .iter()
                            .map(|row| float_bits(&row.points[0]))
                            .collect::<Vec<_>>(),
                        bits
                    );
                    assert!(result.series.iter().all(|row| row.labels.0.is_empty()));
                }
            }
        }
    }
    provider.assert_closed();
}
#[test]
fn child_duplicate_errors_cannot_be_hidden_by_a_fold_or_filter() {
    let mut provider = FixtureProvider::new(1, 1, 2);
    for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
        series.labels = vec![
            (b"__name__".to_vec(), name.to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
    }
    provider.series[1].source.sample = second_value;
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        for (expression, output) in [
            (&b"sum({__name__=~\"a|b\",job=\"x\"}+0)"[..], Some(3.0)),
            (&b"sum(({__name__=~\"a|b\",job=\"x\"}+0)>100)"[..], None),
        ] {
            let query = engine
                .compile(expression, options(delayed), &control)
                .unwrap();
            let result =
                query.collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
            if !delayed {
                assert!(is_duplicate(&result.unwrap_err()));
            } else {
                let (result, _) = result.unwrap();
                assert_eq!(result.series.len(), usize::from(output.is_some()));
                if let Some(value) = output {
                    assert_eq!(float_bits(&result.series[0].points[0]), f64::to_bits(value));
                }
            }
        }
    }
    provider.assert_closed();
}
fn early_rate(index: usize) -> crate::testing::samples::Sample {
    crate::testing::samples::Sample {
        time_ms: if index == 0 { 100 } else { 900 },
        start_time_ms: 0,
        value: crate::testing::samples::SampleValue::Float(index as f64),
    }
}
fn late_rate(index: usize) -> crate::testing::samples::Sample {
    let mut sample = early_rate(index);
    sample.time_ms += 1000;
    sample
}
fn diagnostic_sample(index: usize) -> crate::testing::samples::Sample {
    let mut sample = crate::testing::test_storage::counter(index);
    sample.value = crate::testing::samples::SampleValue::Float(index as f64);
    sample
}
fn mixed_range_sample(index: usize) -> crate::testing::samples::Sample {
    use crate::testing::samples::{IntegerHistogram, SampleValue};
    use crate::{histogram::FloatHistogram, model::value::STALE_NAN_BITS};
    let mut sample = diagnostic_sample(index);
    sample.value = match index {
        0 | 3 => SampleValue::Float(5.0),
        1 => SampleValue::IntegerHistogram(IntegerHistogram {
            zero_threshold: 0.001,
            zero_count: 2,
            count: 2,
            sum: 0.0001,
            ..IntegerHistogram::default()
        }),
        2 => SampleValue::FloatHistogram(FloatHistogram {
            zero_threshold: 0.001,
            zero_count: 1.0,
            count: 1.0,
            sum: 0.00001,
            ..FloatHistogram::default()
        }),
        4 => SampleValue::Float(f64::from_bits(0x7ff8_0000_0000_0042)),
        5 => SampleValue::Float(f64::from_bits(0x7ff8_0000_0000_0043)),
        6 => SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
        7 => SampleValue::Float(-0.0),
        8 => SampleValue::Float(0.0),
        _ => unreachable!(),
    };
    sample
}
#[test]
fn ordinary_range_reducers_keep_typed_membership_extrema_metadata_and_negative_time_sentinels() {
    fn negative(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.time_ms = -4000 + index as i64 * 1000;
        sample.value =
            crate::testing::samples::SampleValue::Float(if index == 0 { -0.0 } else { 0.0 });
        sample
    }
    let cases = [
        ("count_over_time", 8.0f64, 2.0f64),
        ("present_over_time", 1.0, 1.0),
        ("first_over_time", 5.0, -0.0),
        ("last_over_time", 0.0, 0.0),
        ("min_over_time", -0.0, -0.0),
        ("max_over_time", 5.0, -0.0),
        ("ts_of_first_over_time", 1.0, -4.0),
        ("ts_of_last_over_time", 9.0, 0.0),
        ("ts_of_min_over_time", 9.0, -3.0),
        ("ts_of_max_over_time", 4.0, -3.0),
        ("changes", 5.0, 0.0),
        ("resets", 3.0, 0.0),
    ];
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(9, page_size, 1);
        provider.series[0].labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (b"__type__".to_vec(), b"gauge".to_vec()),
            (b"__unit__".to_vec(), b"seconds".to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
        let engine = Engine::default();
        let control = Control::default();
        for is_negative in [false, true] {
            provider.series[0].source.sample = if is_negative {
                negative
            } else {
                mixed_range_sample
            };
            provider.series[0].source.count = if is_negative { 2 } else { 9 };
            for delayed in [false, true] {
                let mut options = options(delayed);
                options.parser.experimental_functions = delayed;
                for (name, mixed_value, negative_value) in cases {
                    let source = format!("{name}(m[{}s])", if is_negative { 5 } else { 10 });
                    let query = engine.compile(source.as_bytes(), options, &control);
                    if name.starts_with("ts_") && !delayed {
                        assert!(query.is_err());
                        continue;
                    }
                    let query = query.unwrap();
                    let (result, observations) = query
                        .collect(
                            &provider,
                            QueryRequest::Instant {
                                time_ms: if is_negative { -1000 } else { 9000 },
                            },
                            &control,
                        )
                        .unwrap();
                    assert_eq!(result.series.len(), 1, "{source}");
                    assert_eq!(
                        float_bits(&result.series[0].points[0]),
                        if is_negative {
                            negative_value
                        } else {
                            mixed_value
                        }
                        .to_bits(),
                        "{source}"
                    );
                    let preserves_name = matches!(name, "first_over_time" | "last_over_time");
                    assert_eq!(
                        result.series[0].labels.0.len(),
                        if preserves_name { 4 } else { 1 }
                    );
                    let ignored = !is_negative
                        && matches!(
                            name,
                            "min_over_time"
                                | "max_over_time"
                                | "ts_of_min_over_time"
                                | "ts_of_max_over_time"
                        );
                    assert_eq!(result.annotations.len(), usize::from(ignored));
                    if ignored {
                        let info = result.annotations.iter().next().unwrap();
                        assert_eq!(
                            info.kind,
                            crate::model::annotations::AnnotationKind::HistogramIgnoredInMixedRange
                        );
                        assert_eq!(
                            info.span.expect("generated source position").start,
                            name.len() + 1
                        );
                        assert_eq!(info.message, format!("PromQL info: ignored histograms in a range containing both floats and histograms for metric name \"m\" (1:{})", name.len()+2).as_bytes());
                    }
                    assert_eq!(
                        observations.memory[MemoryKind::ProviderHeld as usize].current,
                        0
                    );
                }
            }
        }
        provider.series[0].source.sample = mixed_range_sample;
        provider.series[0].source.count = 9;
        for (name, count, sum_bits) in [
            ("first_over_time", 2.0f64, 0x3f1a36e2eb1c432du64),
            ("last_over_time", 1.0, 0x3ee4f8b588e368f1),
        ] {
            let query = engine
                .compile(
                    format!("{name}(m[2s])").as_bytes(),
                    EngineOptions::default(),
                    &control,
                )
                .unwrap();
            let (result, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 3000 }, &control)
                .unwrap();
            let crate::model::value::SampleValueRef::FloatHistogram(value) =
                result.series[0].points[0].value.as_ref()
            else {
                panic!("expected histogram");
            };
            assert_eq!(value.count.to_bits(), count.to_bits());
            assert_eq!(value.zero_count.to_bits(), count.to_bits());
            assert_eq!(value.sum.to_bits(), sum_bits);
            assert_eq!(value.zero_threshold.to_bits(), 0x3f50624dd2f1a9fc);
            assert_eq!(value.schema, 0);
            assert_eq!(value.reset_hint, 0);
            assert!(value.positive_spans.is_none() && value.negative_spans.is_none());
            assert!(
                value.positive_buckets.is_none()
                    && value.negative_buckets.is_none()
                    && value.custom_values.is_none()
            );
            assert_eq!(result.series[0].labels.0.len(), 4);
            assert!(result.annotations.is_empty());
        }
        let query = engine
            .compile(b"rate(m[10s])", EngineOptions::default(), &control)
            .unwrap();
        let (result, _) = query
            .collect(&provider, QueryRequest::Instant { time_ms: 9000 }, &control)
            .unwrap();
        assert!(result.series.is_empty());
        assert_eq!(result.annotations.len(), 1);
        let warning = result.annotations.iter().next().unwrap();
        assert_eq!(
            warning.kind,
            crate::model::annotations::AnnotationKind::MixedFloatsHistograms
        );
        assert_eq!(warning.message, b"PromQL warning: encountered a mix of histograms and floats for metric name \"m\" (1:6)");
        provider.assert_closed();
    }
}
#[test]
fn parenthesized_range_arguments_keep_values_and_source_positions() {
    fn ordinary(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.value = crate::testing::samples::SampleValue::Float((index + 1) as f64);
        sample
    }
    // Pinned Go ordinary-selector capture also checks the extrapolated rate values.
    let cases: [(&str, f64); 19] = [
        ("rate", 0.625),
        ("increase", 2.5),
        ("delta", 2.5),
        ("count_over_time", 3.0),
        ("present_over_time", 1.0),
        ("first_over_time", 1.0),
        ("last_over_time", 3.0),
        ("min_over_time", 1.0),
        ("max_over_time", 3.0),
        ("sum_over_time", 6.0),
        ("avg_over_time", 2.0),
        ("stdvar_over_time", 2.0 / 3.0),
        ("stddev_over_time", 0.816496580927726),
        ("ts_of_first_over_time", 1.0),
        ("ts_of_last_over_time", 3.0),
        ("ts_of_min_over_time", 1.0),
        ("ts_of_max_over_time", 3.0),
        ("changes", 2.0),
        ("resets", 0.0),
    ];
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(3, page_size, 1);
        provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
        provider.series[0].source.sample = ordinary;
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            let mut options = options(delayed);
            options.parser.experimental_functions = true;
            for (name, expected) in cases {
                for depth in 0..=2 {
                    let source = format!("{name}({}m[4s]{})", "(".repeat(depth), ")".repeat(depth));
                    let query = engine
                        .compile(source.as_bytes(), options, &control)
                        .unwrap();
                    let (result, _) = query
                        .collect(&provider, QueryRequest::Instant { time_ms: 3000 }, &control)
                        .unwrap();
                    assert_eq!(result.series.len(), 1, "{source}");
                    assert_eq!(result.series[0].points.len(), 1);
                    assert_eq!(result.series[0].points[0].time_ms, 3000);
                    assert_eq!(
                        float_bits(&result.series[0].points[0]),
                        expected.to_bits(),
                        "{source}"
                    );
                    let retains_name = matches!(name, "first_over_time" | "last_over_time");
                    assert_eq!(result.series[0].labels.0.len(), usize::from(retains_name));
                    let warns = matches!(name, "rate" | "increase");
                    assert_eq!(result.annotations.len(), usize::from(warns));
                    if warns {
                        let note = result.annotations.iter().next().unwrap();
                        assert_eq!(
                            note.kind,
                            crate::model::annotations::AnnotationKind::PossibleNonCounter
                        );
                        assert_eq!(
                            note.span.expect("generated source position").start,
                            name.len() + 1 + depth
                        );
                        assert_eq!(note.occurrences, 1);
                    }
                    drop(query);
                    drop(result);
                    provider.assert_closed();
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn mad_range_dispatch_preserves_scalar_consumers_and_fixed_timestamps() {
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let mut provider = FixtureProvider::new(5, page_size, 1);
            provider.series[0].labels[0].1 = b"m".to_vec();
            let control = Control::default();
            let mut settings = options(delayed);
            settings.parser.experimental_functions = true;
            for (source, expected) in [
                ("mad_over_time(m[10s])", [1.0f64, 1.0]),
                ("mad_over_time(m[10s]) >= bool 1", [1.0, 1.0]),
                ("timestamp(mad_over_time(m[10s] @ 5))", [5.0, 6.0]),
            ] {
                let query = engine
                    .compile(source.as_bytes(), settings, &control)
                    .unwrap();
                let (result, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 5000,
                            end_ms: 6000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(result.series.len(), 1, "{source}/{delayed}");
                let points = &result.series[0].points;
                assert_eq!(points.len(), 2);
                for ((point, time), expected) in points.iter().zip([5000, 6000]).zip(expected) {
                    assert_eq!(point.time_ms, time);
                    assert_eq!(float_bits(point), expected.to_bits(), "{source}/{delayed}");
                }
                assert!(result.annotations.is_empty());
            }
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn numerical_range_folds_preserve_overflow_compensation_and_mixed_diagnostics() {
    fn ordinary(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.value = crate::testing::samples::SampleValue::Float((index + 1) as f64);
        sample
    }
    fn precision(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.value =
            crate::testing::samples::SampleValue::Float([1e100, 1.0, 1.0, -1e100][index]);
        sample
    }
    fn overflow(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.value = crate::testing::samples::SampleValue::Float([1e308, 1e308, -1e308][index]);
        sample
    }
    fn mixed(index: usize) -> crate::testing::samples::Sample {
        let mut sample = if index == 1 {
            mixed_range_sample(1)
        } else {
            ordinary(index)
        };
        sample.time_ms = (index + 1) as i64 * 1000;
        if index != 1 {
            sample.value =
                crate::testing::samples::SampleValue::Float(if index == 0 { 2.0 } else { 4.0 });
        }
        sample
    }
    type NumericCase = (
        fn(usize) -> crate::testing::samples::Sample,
        usize,
        [u64; 4],
    );
    let cases: [NumericCase; 4] = [
        (
            ordinary,
            3,
            [
                6.0f64.to_bits(),
                2.0f64.to_bits(),
                0x3fe5_5555_5555_5555,
                0x3fea_20bd_700c_2c3e,
            ],
        ),
        (
            precision,
            4,
            [
                2.0f64.to_bits(),
                0.5f64.to_bits(),
                0x6964_e718_d7d7_625b,
                0x54a9_dce3_e3d9_4c84,
            ],
        ),
        (
            overflow,
            3,
            [
                f64::INFINITY.to_bits(),
                0x7fc7_bbef_5d3a_60d5,
                f64::NEG_INFINITY.to_bits(),
                f64::NAN.to_bits(),
            ],
        ),
        (mixed, 3, [0, 0, 1.0f64.to_bits(), 1.0f64.to_bits()]),
    ];
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            for (case, (sample, count, expected)) in cases.iter().enumerate() {
                let mut provider = FixtureProvider::new(*count, page_size, 1);
                provider.series[0].labels[0].1 = b"m".to_vec();
                provider.series[0].source.sample = *sample;
                let engine = Engine::default();
                let control = Control::default();
                for (index, name) in [
                    "sum_over_time",
                    "avg_over_time",
                    "stdvar_over_time",
                    "stddev_over_time",
                ]
                .iter()
                .enumerate()
                {
                    let query = engine
                        .compile(
                            format!("{name}(m[5s])").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let (result, _) = query
                        .collect(
                            &provider,
                            QueryRequest::Instant {
                                time_ms: *count as i64 * 1000,
                            },
                            &control,
                        )
                        .unwrap();
                    if case == 3 && index < 2 {
                        assert!(result.series.is_empty());
                        let notes: Vec<_> = result.annotations.iter().collect();
                        assert_eq!(notes.len(), 1);
                        assert_eq!(
                            notes[0].kind,
                            crate::model::annotations::AnnotationKind::MixedFloatsHistograms
                        );
                        assert_eq!(
                            notes[0].span.expect("generated source position").start,
                            name.len() + 1
                        );
                    } else {
                        assert_eq!(result.series.len(), 1);
                        let actual = f64::from_bits(float_bits(&result.series[0].points[0]));
                        if f64::from_bits(expected[index]).is_nan() {
                            assert!(actual.is_nan());
                        } else {
                            assert_eq!(actual.to_bits(), expected[index], "{name} case {case}");
                        }
                        assert_eq!(result.annotations.len(), usize::from(case == 3));
                        if case == 3 {
                            assert_eq!(result.annotations.iter().next().unwrap().kind, crate::model::annotations::AnnotationKind::HistogramIgnoredInMixedRange);
                        }
                    }
                    provider.assert_closed();
                    drop(query);
                    drop(result);
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

fn native_range_sample(index: usize) -> crate::testing::samples::Sample {
    use crate::histogram::{FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    Sample {
        time_ms: (index as i64 + 1) * 1000,
        start_time_ms: 0,
        value: SampleValue::FloatHistogram(FloatHistogram {
            schema: 0,
            zero_threshold: 0.001,
            zero_count: 2.0,
            count: 8.0,
            sum: (index + 1) as f64,
            positive_spans: Some(
                vec![Span {
                    offset: 0,
                    length: 3,
                }]
                .into(),
            ),
            positive_buckets: Some(vec![1.0, 2.0, 3.0].into()),
            ..FloatHistogram::default()
        }),
    }
}

#[test]
fn native_vector_aggregations_preserve_owned_payloads_and_ignored_input_infos() {
    use crate::model::annotations::{AnnotationKind, Severity};
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut provider = FixtureProvider::new(3, page, 3);
            for series in &mut provider.series {
                series.labels[0].1 = b"m".to_vec();
                series.source.sample = native_range_sample;
            }
            let engine = Engine::default();
            let control = Control::default();
            for (source, count, sum, floats, ignored) in [
                ("sum(m)", 24.0, 6.0, None, false),
                ("avg(m)", 8.0, 2.0, None, false),
                ("count(m)", 0.0, 0.0, Some(3.0), false),
                ("group(m)", 0.0, 0.0, Some(1.0), false),
                ("min(m)", 0.0, 0.0, None, true),
                ("max(m)", 0.0, 0.0, None, true),
                ("stdvar(m)", 0.0, 0.0, None, true),
                ("stddev(m)", 0.0, 0.0, None, true),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let (result, observations) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(result.series.len(), usize::from(!ignored), "{source}");
                assert_eq!(result.annotations.len(), usize::from(ignored), "{source}");
                if ignored {
                    let annotation = result.annotations.iter().next().unwrap();
                    assert!(matches!(
                        annotation.kind,
                        AnnotationKind::HistogramIgnoredInAggregation(_)
                    ));
                    assert_eq!(annotation.severity, Severity::Info);
                    assert_eq!(
                        annotation.span.expect("generated source position").start,
                        source.find('(').unwrap() + 1
                    );
                } else {
                    let series = &result.series[0];
                    assert!(series.labels.0.is_empty());
                    assert_eq!(series.points.len(), 3);
                    for (index, point) in series.points.iter().enumerate() {
                        match &point.value {
                            OwnedValue::Float(value) => assert_eq!(Some(*value), floats),
                            OwnedValue::Histogram(value) => {
                                let histogram = value.as_ref();
                                assert_eq!(histogram.count, count);
                                assert_eq!(histogram.sum, sum / 2.0 * (index + 1) as f64);
                                assert_eq!(
                                    histogram.positive_buckets.unwrap(),
                                    if source == "sum(m)" {
                                        &[3.0, 6.0, 9.0][..]
                                    } else {
                                        &[1.0, 2.0, 3.0][..]
                                    }
                                );
                            }
                        }
                    }
                }
                assert_eq!(
                    observations.memory[MemoryKind::ProviderHeld as usize].current,
                    0
                );
                provider.assert_closed();
                drop(query);
                drop(result);
                engine.accounting.snapshot().assert_memory_released();
            }
            // The collected native payload remains valid after the provider is gone.
            let query = engine
                .compile(b"sum(m)", options(delayed), &control)
                .unwrap();
            let (result, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
                .unwrap();
            provider.assert_closed();
            drop(provider);
            drop(query);
            let OwnedValue::Histogram(histogram) = &result.series[0].points[0].value else {
                unreachable!()
            };
            assert_eq!(histogram.as_ref().count, 24.0);
            assert_eq!(histogram.as_ref().sum, 6.0);
            drop(result);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn native_range_folds_keep_integer_stale_compensated_and_overflow_outcomes() {
    use crate::testing::samples::{IntegerHistogram, Sample, SampleValue};
    use crate::{histogram::Span, model::value::STALE_NAN_BITS};
    fn integer(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        sample.value = SampleValue::IntegerHistogram(IntegerHistogram {
            schema: 0,
            zero_threshold: 0.001,
            zero_count: 2,
            count: 8,
            sum: (index + 1) as f64,
            positive_spans: Some(vec![Span {
                offset: 0,
                length: 3,
            }]),
            positive_buckets: Some(vec![1, 1, 1]),
            ..IntegerHistogram::default()
        });
        sample
    }
    fn stale(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        if index == 1 {
            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                unreachable!()
            };
            histogram.sum = f64::from_bits(STALE_NAN_BITS);
        }
        sample
    }
    fn precision(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.sum = [1e100, 1.0, 1.0, -1e100][index];
        sample
    }
    fn overflow(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.sum = [1e308, 1e308, -1e308][index];
        sample
    }
    type NativeCase = (fn(usize) -> Sample, usize, usize, [u64; 2]);
    // Compensated and overflow sum fields are also independently captured from pinned Go.
    let cases: [NativeCase; 5] = [
        (
            native_range_sample,
            3,
            3,
            [6.0f64.to_bits(), 2.0f64.to_bits()],
        ),
        (integer, 3, 3, [6.0f64.to_bits(), 2.0f64.to_bits()]),
        (stale, 3, 2, [4.0f64.to_bits(), 2.0f64.to_bits()]),
        (precision, 4, 4, [2.0f64.to_bits(), 0.5f64.to_bits()]),
        (
            overflow,
            3,
            3,
            [f64::INFINITY.to_bits(), 0x7fc7_bbef_5d3a_60d5],
        ),
    ];
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            for (sample, count, valid, expected) in cases {
                let mut provider = FixtureProvider::new(count, page_size, 1);
                provider.series[0].labels[0].1 = b"m".to_vec();
                provider.series[0].source.sample = sample;
                let engine = Engine::default();
                let control = Control::default();
                for (function, name) in ["sum_over_time", "avg_over_time"].iter().enumerate() {
                    for fixed in [false, true] {
                        let query = engine
                            .compile(
                                format!(
                                    "{name}((m[10s]{}))",
                                    if fixed {
                                        format!(" @ {count}")
                                    } else {
                                        String::new()
                                    }
                                )
                                .as_bytes(),
                                options(delayed),
                                &control,
                            )
                            .unwrap();
                        let request = if fixed {
                            QueryRequest::Range {
                                start_ms: 1000,
                                end_ms: 3000,
                                step_ms: 1000,
                            }
                        } else {
                            QueryRequest::Instant {
                                time_ms: count as i64 * 1000,
                            }
                        };
                        let before_samples = provider.series[0]
                            .source
                            .counters
                            .samples_returned
                            .load(Ordering::Relaxed)
                            as u64;
                        let (result, observations) =
                            query.collect(&provider, request, &control).unwrap();
                        assert_eq!(result.series.len(), 1);
                        assert!(result.annotations.is_empty());
                        assert_eq!(result.series[0].points.len(), if fixed { 3 } else { 1 });
                        // Every stored position, including stale, is delivered once. The
                        // initial priming handoff reborrows the first one.
                        assert_eq!(observations.samples_fetched, (count + 1) as u64);
                        assert_eq!(
                            provider.series[0]
                                .source
                                .counters
                                .samples_returned
                                .load(Ordering::Relaxed) as u64
                                - before_samples,
                            (count + 1) as u64
                        );
                        let factor = if function == 0 { valid as f64 } else { 1.0 };
                        for point in result.series[0].points.iter() {
                            let OwnedValue::Histogram(histogram) = &point.value else {
                                panic!("expected native result")
                            };
                            let value = histogram.as_ref();
                            assert_eq!(
                                value.sum.to_bits(),
                                expected[function],
                                "{name} fixed {fixed}"
                            );
                            assert_eq!(value.count, factor * 8.0);
                            assert_eq!(value.zero_count, factor * 2.0);
                            assert_eq!(value.reset_hint, 0);
                            assert_eq!(value.schema, 0);
                            assert_eq!(
                                value.positive_spans,
                                Some(
                                    &[Span {
                                        offset: 0,
                                        length: 3
                                    }][..]
                                )
                            );
                            assert_eq!(
                                value.positive_buckets,
                                Some(&[factor, factor * 2.0, factor * 3.0][..])
                            );
                        }
                        provider.assert_closed();
                        drop(query);
                        drop(result);
                        engine.accounting.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
}

#[test]
fn native_range_history_length_does_not_grow_retained_raw_memory() {
    for page_size in [1, 17, 1024] {
        for name in ["sum_over_time", "avg_over_time"] {
            let mut peaks = vec![];
            // Both histories cross a full page while an accumulator is already retained.
            for count in [2048, 100_000] {
                let engine = Engine::default();
                let mut provider = FixtureProvider::new(count, page_size, 1);
                provider.series[0].source.sample = native_range_sample;
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("{name}(counter_total[{count}s])").as_bytes(),
                        EngineOptions::default(),
                        &control,
                    )
                    .unwrap();
                let (result, observations) = query
                    .collect(
                        &provider,
                        QueryRequest::Instant {
                            time_ms: count as i64 * 1000,
                        },
                        &control,
                    )
                    .unwrap();
                let OwnedValue::Histogram(histogram) = &result.series[0].points[0].value else {
                    panic!("expected native result")
                };
                let value = histogram.as_ref();
                let n = count as f64;
                assert_eq!(
                    value.sum,
                    if name == "sum_over_time" {
                        n * (n + 1.0) / 2.0
                    } else {
                        (n + 1.0) / 2.0
                    }
                );
                let factor = if name == "sum_over_time" { n } else { 1.0 };
                assert_eq!(value.count, factor * 8.0);
                assert_eq!(
                    value.positive_buckets,
                    Some(&[factor, factor * 2.0, factor * 3.0][..])
                );
                // The accumulator consumes every position during acquisition.
                // Only the primed point is reborrowed.
                assert_eq!(observations.samples_fetched, (count + 1) as u64);
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .samples_returned
                        .load(Ordering::Relaxed),
                    count + 1
                );
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    1
                );
                peaks.push(observations.memory[MemoryKind::Workspace as usize].peak);
                provider.assert_closed();
                drop(query);
                drop(result);
                engine.accounting.snapshot().assert_memory_released();
            }
            assert_eq!(peaks[0], peaks[1], "{name} page {page_size}");
        }
    }
}

#[test]
fn histogram_statistics_decoding_detects_resets_only_on_safe_paths() {
    use crate::model::annotations::{AnnotationKind, HistogramOperation};
    use crate::testing::samples::SampleValue;

    fn sample(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native_range_sample(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.reset_hint = [2, 0][index];
        if index == 1 {
            histogram.count = 4.0;
            histogram.sum = 3.0;
            histogram.zero_count = 1.0;
            histogram.positive_buckets = Some(vec![1.0, 1.0, 1.0].into());
        }
        sample
    }
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut provider = FixtureProvider::new(2, page_size, 1);
            provider.series[0].labels[0].1 = b"m".to_vec();
            provider.series[0].source.sample = sample;
            let engine = Engine::default();
            let control = Control::default();
            for name in ["sum_over_time", "avg_over_time"] {
                for (outer, expected) in [
                    ("", false),
                    ("histogram_count", true),
                    ("histogram_sum", true),
                    ("histogram_avg", true),
                    ("histogram_stdvar", false),
                    ("histogram_stddev", false),
                ] {
                    let inner = format!("{name}(m[10s])");
                    let expression = if outer.is_empty() {
                        inner
                    } else {
                        format!("{outer}({inner})")
                    };
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let (result, _) = query
                        .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
                        .unwrap();
                    let notes: Vec<_> = result.annotations.iter().collect();
                    assert_eq!(notes.len(), usize::from(expected), "{expression}");
                    if expected {
                        assert_eq!(
                            notes[0].kind,
                            AnnotationKind::HistogramCounterResetCollision(
                                HistogramOperation::Aggregation
                            )
                        );
                        assert_eq!(
                            notes[0].span.expect("generated source position").start,
                            outer.len() + name.len() + 2
                        );
                    }
                    provider.assert_closed();
                    drop(query);
                    drop(result);
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn range_statistics_decode_an_available_excluded_boundary_for_reset_warnings() {
    use crate::testing::samples::{Sample, SampleValue};
    use crate::{
        histogram::{FloatHistogram, NOT_RESET},
        model::annotations::{AnnotationKind, HistogramOperation},
    };
    fn sample(index: usize) -> Sample {
        let count = [8.0, 16.0, 4.0][index];
        Sample {
            time_ms: [1000, 1500, 2000][index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint: if index == 0 { NOT_RESET } else { 0 },
                count,
                sum: count,
                zero_count: count,
                ..FloatHistogram::default()
            }),
        }
    }
    fn anchor(_: usize) -> Sample {
        Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: SampleValue::Float(1.0),
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(3, page, 2);
        provider.series[0].labels[0].1 = b"m".to_vec();
        provider.series[0].source.sample = sample;
        provider.series[1].labels[0].1 = b"anchor".to_vec();
        provider.series[1].source.sample = anchor;
        provider.series[1].source.count = 1;
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            let mut settings = options(delayed);
            settings.lookback_ms = 500;
            for (function, count) in [("sum_over_time", 20.0), ("avg_over_time", 10.0)] {
                for sibling in [false, true] {
                    let mut expression = format!("histogram_count({function}(m[1s]))");
                    if sibling {
                        expression.push_str(" + scalar(anchor @ 0)");
                    }
                    let query = engine
                        .compile(expression.as_bytes(), settings, &control)
                        .unwrap();
                    let (result, _) = query
                        .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
                        .unwrap();
                    assert_eq!(result.series.len(), 1, "{expression}");
                    assert_eq!(
                        float_bits(&result.series[0].points[0]),
                        (count + f64::from(sibling)).to_bits()
                    );
                    let notes: Vec<_> = result.annotations.iter().collect();
                    assert_eq!(notes.len(), usize::from(sibling), "{expression}");
                    if sibling {
                        assert_eq!(
                            notes[0].kind,
                            AnnotationKind::HistogramCounterResetCollision(
                                HistogramOperation::Aggregation
                            )
                        );
                    }
                }
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn histogram_statistics_preprocessing_respects_every_bucket_dependency() {
    let engine = Engine::default();
    let control = Control::default();
    for (expression, expected) in [
        ("histogram_count((sum_over_time(m[10s])))", true),
        (
            "histogram_stdvar(histogram_count(sum_over_time(m[10s])))",
            false,
        ),
        (
            "histogram_count(histogram_stdvar(sum_over_time(m[10s])))",
            false,
        ),
        ("histogram_count(sum_over_time(m[10s:1s]))", false),
        ("histogram_count(m </ 1)", false),
        ("histogram_count(m >/ 1)", false),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options(true), &control)
            .unwrap();
        let selectors: Vec<_> = query
            .expression
            .arena
            .nodes
            .iter()
            .filter_map(|node| {
                if let Expr::Selector(selector) = &node.expression {
                    Some(selector.skip_histogram_buckets)
                } else {
                    None
                }
            })
            .collect();
        assert_eq!(selectors, [expected], "{expression}");
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn native_index_failures_preserve_source_diagnostics_across_query_recovery() {
    use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn point(index: usize) -> Sample {
        Sample {
            time_ms: [500, 1500][index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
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
            }),
        }
    }
    fn lowering(index: usize) -> Sample {
        let mut sample = point(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        if index == 0 {
            histogram.schema = 1;
            histogram.positive_spans.as_mut().unwrap()[0].length = 2;
        }
        sample
    }
    fn raising(index: usize) -> Sample {
        let mut sample = lowering(1 - index);
        sample.time_ms = [500, 1500][index];
        sample
    }
    fn custom(index: usize) -> Sample {
        let mut sample = point(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.schema = CUSTOM_BUCKETS_SCHEMA;
        histogram.custom_values = Some(vec![1.0 + index as f64].into());
        if index == 0 {
            histogram.positive_spans.as_mut().unwrap()[0].offset = -1;
        }
        sample
    }
    fn wide_custom(index: usize) -> Sample {
        let mut sample = custom(index);
        if index == 0 {
            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                unreachable!()
            };
            histogram.positive_spans = Some(
                vec![
                    Span {
                        offset: i32::MIN,
                        length: 0,
                    },
                    Span {
                        offset: i32::MIN,
                        length: 1,
                    },
                ]
                .into(),
            );
        }
        sample
    }
    fn empty_receiver(index: usize) -> Sample {
        let mut sample = point(index);
        if index == 0 {
            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                unreachable!()
            };
            histogram.positive_buckets = Some(Vec::new().into());
        }
        sample
    }
    fn custom_left(_: usize) -> Sample {
        let mut sample = custom(0);
        sample.time_ms = 2000;
        sample
    }
    fn custom_right(_: usize) -> Sample {
        let mut sample = custom(1);
        sample.time_ms = 2000;
        sample
    }
    fn wide_left(_: usize) -> Sample {
        let mut sample = wide_custom(0);
        sample.time_ms = 2000;
        sample
    }
    fn empty_left(_: usize) -> Sample {
        let mut sample = empty_receiver(0);
        sample.time_ms = 2000;
        sample
    }
    fn ordinary_right(_: usize) -> Sample {
        let mut sample = point(1);
        sample.time_ms = 2000;
        sample
    }
    let mut failures = Vec::new();
    for page in [1, 17, 1024] {
        for (samples, expected) in [
            (
                lowering as fn(usize) -> Sample,
                "unexpected error: runtime error: index out of range [1] with length 1",
            ),
            (
                raising,
                "unexpected error: runtime error: index out of range [1] with length 1",
            ),
            (
                custom,
                "unexpected error: runtime error: index out of range [-1]",
            ),
            (
                wide_custom,
                "unexpected error: runtime error: index out of range [-4294967296]",
            ),
            (
                empty_receiver,
                "unexpected error: runtime error: index out of range [0] with length 0",
            ),
        ] {
            for function in ["sum_over_time", "avg_over_time"] {
                for request in [
                    QueryRequest::Instant { time_ms: 2000 },
                    QueryRequest::Range {
                        start_ms: 2000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                ] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut provider = FixtureProvider::new(2, page, 1);
                    provider.series[0].source.sample = samples;
                    let expression = format!("{function}(counter_total[2s])");
                    let query = engine
                        .compile(expression.as_bytes(), options(true), &control)
                        .unwrap();
                    let report = query.collect_reported(&provider, request, &control);
                    if !matches!(&report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(bytes)))
                        if &**bytes == expected.as_bytes())
                    {
                        failures.push(format!(
                            "{expression}, page{page}, {request:?}: {:?}",
                            report.result
                        ));
                    }
                    assert!(report.annotations.is_empty());
                    provider.assert_closed();
                    drop((report, query, provider));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
        for (left, right, expected) in [
            (
                custom_left as fn(usize) -> Sample,
                custom_right as fn(usize) -> Sample,
                "unexpected error: runtime error: index out of range [-1]",
            ),
            (
                wide_left,
                custom_right,
                "unexpected error: runtime error: index out of range [-4294967296]",
            ),
            (
                empty_left,
                ordinary_right,
                "unexpected error: runtime error: index out of range [0] with length 0",
            ),
        ] {
            for operator in ["+", "-"] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(1, page, 2);
                for ((series, name), sample) in provider
                    .series
                    .iter_mut()
                    .zip([b"h", b"g"])
                    .zip([left, right])
                {
                    series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
                    series.source.sample = sample;
                }
                let expression = format!("h {operator} g");
                let query = engine
                    .compile(expression.as_bytes(), options(true), &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 2000 },
                    &control,
                );
                if !matches!(&report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(bytes)))
                    if &**bytes == expected.as_bytes())
                {
                    failures.push(format!("{expression}, page{page}: {:?}", report.result));
                }
                assert!(report.annotations.is_empty());
                provider.assert_closed();
                drop((report, query, provider));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
    assert!(
        failures.is_empty(),
        "source diagnostic differences: {failures:#?}"
    );
}

#[test]
fn native_range_diagnostics_keep_original_hints_and_source_precedence() {
    use crate::testing::samples::{Sample, SampleValue};
    use crate::{
        model::annotations::{AnnotationKind, HistogramOperation},
        model::value::STALE_NAN_BITS,
    };
    fn original_hints(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.reset_hint = [1, 0, 2][index];
        sample
    }
    fn custom_collision(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.schema = -53;
        histogram.zero_threshold = 0.0;
        histogram.zero_count = 0.0;
        histogram.count = 6.0;
        histogram.sum = [7.0, 11.0][index];
        histogram.reset_hint = [1, 2][index];
        histogram.custom_values = Some(
            if index == 0 {
                vec![1.0, 2.0]
            } else {
                vec![2.0, 3.0]
            }
            .into(),
        );
        sample
    }
    fn schema_after_notes(index: usize) -> Sample {
        if index < 2 {
            custom_collision(index)
        } else {
            native_range_sample(index)
        }
    }
    fn float_after_schema(index: usize) -> Sample {
        if index < 3 {
            schema_after_notes(index)
        } else {
            diagnostic_sample(index)
        }
    }
    fn stale_float_after_notes(index: usize) -> Sample {
        if index < 2 {
            custom_collision(index)
        } else {
            let mut sample = diagnostic_sample(index);
            sample.value = SampleValue::Float(f64::from_bits(STALE_NAN_BITS));
            sample
        }
    }
    let collision = AnnotationKind::HistogramCounterResetCollision(HistogramOperation::Aggregation);
    let reconcile = AnnotationKind::MismatchedCustomBuckets(HistogramOperation::Aggregation);
    type DiagnosticCase = (fn(usize) -> Sample, usize, bool, Vec<AnnotationKind>);
    let cases: [DiagnosticCase; 5] = [
        (original_hints, 3, true, vec![collision]),
        (custom_collision, 2, true, vec![collision, reconcile]),
        (
            schema_after_notes,
            3,
            false,
            vec![AnnotationKind::MixedExponentialCustomHistograms],
        ),
        (
            float_after_schema,
            4,
            false,
            vec![AnnotationKind::MixedFloatsHistograms],
        ),
        (stale_float_after_notes, 3, true, vec![collision, reconcile]),
    ];
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            for (case, (sample, count, productive, expected)) in cases.iter().enumerate() {
                let mut provider = FixtureProvider::new(*count, page_size, 1);
                provider.series[0].labels[0].1 = b"m".to_vec();
                provider.series[0].source.sample = *sample;
                let engine = Engine::default();
                let control = Control::default();
                for name in ["sum_over_time", "avg_over_time"] {
                    let query = engine
                        .compile(
                            format!("{name}((m[10s] @ {count}))").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let (result, _) = query
                        .collect(
                            &provider,
                            QueryRequest::Range {
                                start_ms: 1000,
                                end_ms: 3000,
                                step_ms: 1000,
                            },
                            &control,
                        )
                        .unwrap();
                    assert_eq!(result.series.len(), usize::from(*productive));
                    let notes: Vec<_> = result.annotations.iter().collect();
                    assert_eq!(
                        notes.iter().map(|entry| entry.kind).collect::<Vec<_>>(),
                        *expected
                    );
                    for note in notes {
                        assert_eq!(
                            note.span.expect("generated source position").start,
                            name.len() + 2
                        );
                        assert_eq!(note.occurrences, 1);
                        assert!(
                            note.message
                                .ends_with(format!("(1:{})", name.len() + 3).as_bytes())
                        );
                    }
                    if *productive {
                        assert_eq!(result.series[0].points.len(), 3);
                        if case != 0 {
                            let factor = if name == "sum_over_time" { 1.0 } else { 0.5 };
                            for point in result.series[0].points.iter() {
                                let OwnedValue::Histogram(histogram) = &point.value else {
                                    panic!("expected native result")
                                };
                                let value = histogram.as_ref();
                                assert_eq!(value.reset_hint, 0);
                                assert_eq!(value.count, factor * 12.0);
                                assert_eq!(value.sum, factor * 18.0);
                                assert_eq!(value.custom_values, Some(&[2.0][..]));
                                assert_eq!(
                                    value.positive_buckets,
                                    Some(&[factor * 4.0, factor * 8.0][..])
                                );
                            }
                        }
                    }
                    provider.assert_closed();
                    drop(query);
                    drop(result);
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn numerical_range_history_length_does_not_grow_retained_raw_memory() {
    for page_size in [1, 17, 1024] {
        for name in [
            "sum_over_time",
            "avg_over_time",
            "stdvar_over_time",
            "stddev_over_time",
        ] {
            let mut peaks = vec![];
            for count in [1024, 100_000] {
                let engine = Engine::default();
                let provider = FixtureProvider::new(count, page_size, 1);
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("{name}(counter_total[{count}s])").as_bytes(),
                        EngineOptions::default(),
                        &control,
                    )
                    .unwrap();
                let (result, observations) = query
                    .collect(
                        &provider,
                        QueryRequest::Instant {
                            time_ms: count as i64 * 1000,
                        },
                        &control,
                    )
                    .unwrap();
                let n = count as f64;
                let variance = (n * n - 1.0) / 12.0;
                let expected = match name {
                    "sum_over_time" => n * (n + 1.0) / 2.0,
                    "avg_over_time" => (n + 1.0) / 2.0,
                    "stdvar_over_time" => variance,
                    _ => crate::support::numerical::sqrt(variance),
                };
                assert_eq!(float_bits(&result.series[0].points[0]), expected.to_bits());
                // The initial reset consumes the first point. Only that point
                // needs replay, and the provider returns what the reader fetches.
                assert_eq!(observations.samples_fetched, count as u64 + 1);
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .samples_returned
                        .load(Ordering::Relaxed),
                    count + 1
                );
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    1
                );
                peaks.push(observations.memory[MemoryKind::Workspace as usize].peak);
                provider.assert_closed();
                drop(query);
                drop(result);
                engine.accounting.snapshot().assert_memory_released();
            }
            assert_eq!(peaks[0], peaks[1], "{name}");
        }
    }
}

#[test]
fn histogram_call_replay_keeps_history_independent_raw_workspace() {
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            for (source, expected) in [
                (
                    "histogram_quantile(0.5,sum_over_time(counter_total[1000000s]))",
                    &[0.5_f64][..],
                ),
                (
                    "histogram_fraction(0.25,0.75,sum_over_time(counter_total[1000000s]))",
                    &[0.5_f64][..],
                ),
                (
                    "histogram_quantiles(sum_over_time(counter_total[1000000s]),\"q\",0.25,0.75)",
                    &[0.25_f64, 0.75][..],
                ),
            ] {
                let mut peaks = Vec::new();
                for count in [2048, 100_000] {
                    let mut provider = FixtureProvider::new(count, page_size, 2);
                    for (index, series) in provider.series.iter_mut().enumerate() {
                        series.labels[1].1 = b"same".to_vec();
                        series.labels.push((
                            b"le".to_vec(),
                            if index == 0 {
                                b"1".to_vec()
                            } else {
                                b"+Inf".to_vec()
                            },
                        ));
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut settings = options(delayed);
                    settings.parser.experimental_functions = true;
                    let query = engine
                        .compile(source.as_bytes(), settings, &control)
                        .unwrap();
                    let (result, observed) = query
                        .collect(
                            &provider,
                            QueryRequest::Instant {
                                time_ms: count as i64 * 1000,
                            },
                            &control,
                        )
                        .unwrap();
                    assert_eq!(result.series.len(), expected.len());
                    for (series, value) in result.series.iter().zip(expected) {
                        assert_eq!(float_bits(&series.points[0]), value.to_bits());
                    }
                    assert!(result.annotations.is_empty());
                    assert!(observed.samples_fetched > 2 * count as u64);
                    assert_eq!(
                        provider.series[0]
                            .source
                            .counters
                            .peak
                            .load(Ordering::Relaxed),
                        1
                    );
                    peaks.push(
                        [
                            MemoryKind::Workspace,
                            MemoryKind::ProviderHeld,
                            MemoryKind::BorrowedView,
                        ]
                        .map(|kind| {
                            let memory = observed.memory[kind as usize];
                            assert_eq!(memory.current, 0);
                            memory.peak
                        }),
                    );
                    provider.assert_closed();
                    drop(result);
                    drop(query);
                    engine.accounting.snapshot().assert_memory_released();
                }
                assert_eq!(
                    peaks[0], peaks[1],
                    "{source} page {page_size} delayed {delayed}"
                );
            }
        }
    }
}

#[test]
fn info_replay_keeps_history_independent_raw_workspace_and_one_cursor() {
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut peaks = Vec::new();
            for count in [2048, 100_000] {
                let mut provider = FixtureProvider::new(count, page_size, 2);
                provider.series[1].labels = vec![
                    (b"__name__".to_vec(), b"target_info".to_vec()),
                    (b"data".to_vec(), b"enriched".to_vec()),
                    (b"instance".to_vec(), b"0".to_vec()),
                    (b"job".to_vec(), b"worker".to_vec()),
                ];
                let engine = Engine::default();
                let control = Control::default();
                let mut settings = options(delayed);
                settings.parser.experimental_functions = true;
                settings.lookback_ms = 1_000_000_000;
                let query = engine
                    .compile(
                        b"info(sum_over_time(counter_total[1000000s]))",
                        settings,
                        &control,
                    )
                    .unwrap();
                let (result, observed) = query
                    .collect(
                        &provider,
                        QueryRequest::Instant {
                            time_ms: count as i64 * 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(result.series.len(), 1);
                assert_eq!(
                    float_bits(&result.series[0].points[0]),
                    ((count as u64 * (count as u64 + 1) / 2) as f64).to_bits()
                );
                assert!(
                    result.series[0]
                        .labels
                        .0
                        .iter()
                        .any(|label| label.name == b"data" && label.value == b"enriched")
                );
                // The sum consumes its N points and reborrows the primed first
                // one. The info lookup advances its N points once.
                assert_eq!(observed.samples_fetched, 2 * count as u64 + 1);
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    1
                );
                peaks.push(
                    [
                        MemoryKind::Workspace,
                        MemoryKind::ProviderHeld,
                        MemoryKind::BorrowedView,
                    ]
                    .map(|kind| {
                        let memory = observed.memory[kind as usize];
                        assert_eq!(memory.current, 0);
                        memory.peak
                    }),
                );
                provider.assert_closed();
                drop((result, query));
                engine.accounting.snapshot().assert_memory_released();
            }
            assert_eq!(
                peaks[0], peaks[1],
                "INFO page {page_size} delayed {delayed}"
            );
        }
    }
}

#[test]
fn aggregate_quantile_keeps_singleton_ieee_operations_and_releases_replay_state() {
    fn point<const BITS: u64>(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(f64::from_bits(BITS)),
        }
    }
    for (sample, expected) in [
        (
            point::<0x8000_0000_0000_0000> as fn(usize) -> _,
            0x8000_0000_0000_0000,
        ),
        (point::<0x7ff0_0000_0000_0000>, 0xfff8_0000_0000_0000),
        (point::<0xfff0_0000_0000_0000>, 0xfff8_0000_0000_0000),
        (point::<0x7ff8_0000_0000_0063>, 0x7ff8_0000_0000_0063),
        (point::<0xfff8_0000_0000_0027>, 0xfff8_0000_0000_0027),
        (point::<0x7ff0_0000_0000_0044>, 0x7ff8_0000_0000_0044),
        (point::<0xfff0_0000_0000_0045>, 0xfff8_0000_0000_0045),
    ] {
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.sample = sample;
        for parameter in ["0", "0.5", "1"] {
            let engine = Engine::default();
            let control = Control::default();
            let source = format!("quantile({parameter},counter_total)");
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let (result, observed) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(
                float_bits(&result.series[0].points[0]),
                expected,
                "{source}"
            );
            assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
            provider.assert_closed();
            drop((result, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn aggregate_quantile_scans_histogram_only_bodies_before_invalid_parameter_results() {
    fn histogram(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::FloatHistogram(
                crate::histogram::FloatHistogram {
                    count: 3.0,
                    sum: 3.0,
                    ..crate::histogram::FloatHistogram::default()
                },
            ),
        }
    }
    for (parameter, warning, body_column) in
        [("2", true, 16), ("NaN", true, 18), ("0.5", false, 18)]
    {
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.sample = histogram;
        let engine = Engine::default();
        let control = Control::default();
        let source = format!("(quantile(({parameter}),(counter_total)))");
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
        assert!(report.result.as_ref().unwrap().series.is_empty());
        assert_eq!(report.annotations.len(), 1 + usize::from(warning));
        let message =
            format!("PromQL info: ignored histogram in quantile aggregation (1:{body_column})");
        assert!(
            report
                .annotations
                .iter()
                .any(|note| note.message == message.as_bytes())
        );
        if warning {
            let message = format!(
                "PromQL warning: quantile value should be between 0 and 1, got {parameter} (1:12)"
            );
            assert!(
                report
                    .annotations
                    .iter()
                    .any(|note| note.message == message.as_bytes())
            );
        }
        provider.assert_closed();
        drop((report, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn aggregate_quantile_over_sums_keeps_workspace_bounded_across_growing_history() {
    for page_size in [1, 17, 1024] {
        let mut peaks = Vec::new();
        for count in [2048, 100_000] {
            let provider = FixtureProvider::new(count, page_size, 3);
            let engine = Engine::default();
            let control = Control::default();
            let settings = EngineOptions {
                lookback_ms: 1_000_000_000,
                ..EngineOptions::default()
            };
            let query = engine
                .compile(
                    b"quantile(0.5,sum_over_time(counter_total[1000000s]))",
                    settings,
                    &control,
                )
                .unwrap();
            let (result, observed) = query
                .collect(
                    &provider,
                    QueryRequest::Instant {
                        time_ms: count as i64 * 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(result.series[0].points.len(), 1);
            assert_eq!(
                float_bits(&result.series[0].points[0]),
                ((count as u64 * (count as u64 + 1) / 2) as f64).to_bits()
            );
            // Each of the three series contributes one sum after reading exactly count inputs.
            assert_eq!(observed.samples_fetched, 3 * count as u64);
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .peak
                    .load(Ordering::Relaxed),
                3
            );
            peaks.push(
                [
                    MemoryKind::Workspace,
                    MemoryKind::ProviderHeld,
                    MemoryKind::BorrowedView,
                ]
                .map(|kind| {
                    let value = observed.memory[kind as usize];
                    assert_eq!(value.current, 0);
                    value.peak
                }),
            );
            provider.assert_closed();
            drop((result, query));
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(peaks[0], peaks[1], "quantile page {page_size}");
    }
}

#[test]
fn ratio_warnings_use_the_visited_parameter_span_after_parenthesis_preprocessing() {
    let provider = FixtureProvider::new(1, 1, 1);
    let engine = Engine::default();
    let control = Control::default();
    let mut settings = EngineOptions::default();
    settings.parser.experimental_functions = true;
    let query = engine
        .compile(b"(limit_ratio((2),counter_total))", settings, &control)
        .unwrap();
    let report =
        query.collect_reported(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
    assert!(report.result.is_ok());
    assert_eq!(report.annotations.len(), 1);
    assert_eq!(
        report.annotations.iter().next().unwrap().message,
        b"PromQL warning: ratio value should be between -1 and 1, got 2, capping to 1 (1:15)"
    );
    provider.assert_closed();
    drop((report, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn selection_preserves_forward_sum_conservation_with_bounded_workspace() {
    for page_size in [1, 17, 1024] {
        for (operator, parameter, selected) in [
            ("topk", "2", 2),
            ("bottomk", "2", 2),
            ("limitk", "2", 2),
            ("limit_ratio", "-1", 3),
        ] {
            let mut peaks = Vec::new();
            for count in [2048, 100_000] {
                let provider = FixtureProvider::new(count, page_size, 3);
                let engine = Engine::default();
                let control = Control::default();
                let source =
                    format!("{operator}({parameter},sum_over_time(counter_total[1000000s]))");
                let mut settings = EngineOptions::default();
                settings.parser.experimental_functions = true;
                let query = engine
                    .compile(source.as_bytes(), settings, &control)
                    .unwrap();
                let (result, observed) = query
                    .collect(
                        &provider,
                        QueryRequest::Instant {
                            time_ms: count as i64 * 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(result.series.len(), selected);
                for row in &result.series {
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(
                        float_bits(&row.points[0]),
                        ((count as u64 * (count as u64 + 1) / 2) as f64).to_bits()
                    );
                }
                // The range operand reads count points once per member and supplies three sums.
                assert_eq!(observed.samples_fetched, 3 * count as u64);
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    3
                );
                peaks.push(
                    [
                        MemoryKind::Workspace,
                        MemoryKind::ProviderHeld,
                        MemoryKind::BorrowedView,
                    ]
                    .map(|kind| {
                        let value = observed.memory[kind as usize];
                        assert_eq!(value.current, 0);
                        value.peak
                    }),
                );
                provider.assert_closed();
                drop((result, query));
                engine.accounting.snapshot().assert_memory_released();
            }
            assert_eq!(peaks[0], peaks[1], "{operator} page {page_size}");
        }
    }
}

#[test]
fn nested_selection_reads_grow_below_the_known_cardinality_factor() {
    fn one(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(1.0),
        }
    }
    for operator in ["topk", "bottomk", "limitk", "limit_ratio"] {
        let mut reads = Vec::new();
        for depth in [1, 4] {
            let mut provider = FixtureProvider::new(1, 1, 24);
            for series in &mut provider.series {
                series.source.sample = one;
            }
            let engine = Engine::default();
            let control = Control::default();
            let parameter = if operator == "limit_ratio" { "-1" } else { "5" };
            let mut source = format!("{operator}({parameter},counter_total)");
            for _ in 0..depth {
                source = if operator == "limit_ratio" {
                    format!("{operator}(-scalar(sum({source}))/24,counter_total)")
                } else {
                    format!("{operator}(scalar(sum({source})),counter_total)")
                };
            }
            let mut settings = EngineOptions::default();
            settings.parser.experimental_functions = true;
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            let (result, observed) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            assert_eq!(
                result.series.len(),
                if operator == "limit_ratio" { 24 } else { 5 }
            );
            assert!(
                result
                    .series
                    .iter()
                    .all(|row| float_bits(&row.points[0]) == 1.0_f64.to_bits())
            );
            reads.push(observed.samples_fetched);
            provider.assert_closed();
            // The base and each nested ranking call select all 24 members.
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .peak
                    .load(Ordering::Relaxed),
                24 * (1 + depth)
            );
            drop((result, query));
            engine.accounting.snapshot().assert_memory_released();
        }
        // This producer class rules out its known repeated-parameter factor, not every expression shape.
        assert!(reads[1] < reads[0] * 6, "{operator}: {reads:?}");
    }
}

#[test]
fn histogram_preprocessing_stops_before_enqueuing_cancelled_variadic_arguments() {
    let engine = Engine::default();
    let control = Control::default();
    let mut source = "(".repeat(8191);
    source.push_str("label_join(counter_total,\"destination\",\",\"");
    for _ in 0..10_000 {
        source.push_str(",\"id\"");
    }
    source.push(')');
    source.push_str(&")".repeat(8191));
    let mut query = engine
        .compile(source.as_bytes(), EngineOptions::default(), &control)
        .unwrap();
    let account = engine.accounting.query();
    let result = crate::testing::test_storage::interrupt_during(&account, &control, || {
        crate::histogram::stats::configure(&mut query.expression, &control, &account)
    });
    assert_eq!(result, Err(Interrupted::Cancelled));
    let observed = account.snapshot();
    assert_eq!(observed.work, 8192);
    assert!(
        observed.memory[MemoryKind::Workspace as usize].peak
            < (100 * size_of::<(NodeId, bool, bool)>()) as u64,
        "pending cancellation must precede the variable argument task allocation: {observed:?}"
    );
    drop(query);
    account.snapshot().assert_memory_released();
    drop(account);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn failed_selection_positions_account_work_without_replacing_provider_error() {
    use crate::storage::{
        ProviderDiagnosticRef, ProviderResources, SelectionRequest, SeriesSelection,
    };
    #[derive(Clone, Copy)]
    struct FailedSelection {
        position: usize,
    }
    impl Provider for FailedSelection {
        type Query<'a> = Self;
        fn open(&self, _: TimeBounds, _: &Control) -> Result<Self, StorageError> {
            Ok(*self)
        }
    }
    impl QueryProvider for FailedSelection {
        type Selection<'a> = Self;
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }
        fn select(&self, _: SelectionRequest<'_>, _: &Control) -> Result<Self, StorageError> {
            Ok(*self)
        }
    }
    impl SeriesSelection for FailedSelection {
        type Owner = crate::storage::TrackResources;
        type Series = crate::testing::test_storage::FixtureHandle<'static>;
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }
        fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError> {
            control.cancellation.cancel();
            Err(StorageError::Provider(b"selection failure".to_vec().into()))
        }
        fn diagnostic_count(&self) -> usize {
            1
        }
        fn diagnostic<R>(
            &self,
            _: usize,
            visit: impl for<'a> FnOnce(ProviderDiagnosticRef<'a>) -> R,
        ) -> R {
            visit(ProviderDiagnosticRef {
                message: b"",
                severity: crate::model::annotations::Severity::Info,
                position: Some(crate::frontend::Span {
                    start: self.position,
                    end: self.position,
                }),
            })
        }
    }
    let engine = Engine::default();
    let source = format!("{}counter_total", " ".repeat(32_768));
    let query = engine
        .compile(
            source.as_bytes(),
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut work = Vec::new();
    for position in [0, 32_768] {
        let control = Control::default();
        let account = query.execution_accounting();
        let report = query.collect_reported_in(
            &FailedSelection { position },
            QueryRequest::Instant { time_ms: 0 },
            &control,
            &account,
        );
        assert!(control.cancellation.cancelled());
        let Err(ExecutionError::Evaluation(EvaluationError::Expansion(error))) = &report.result
        else {
            panic!("the completed selection error must precede cancellation")
        };
        assert_eq!(&**error, b"expanding series: selection failure");
        let note = report
            .annotations
            .iter()
            .next()
            .expect("positioned diagnostic");
        assert!(note.raw_message.is_empty());
        assert_eq!(note.message, format!(" (1:{})", position + 1).as_bytes());
        assert_eq!(note.span.unwrap().start, position);
        work.push(report.observations.work);
        drop(report);
        account.snapshot().assert_memory_released();
    }
    assert!(
        work[1] - work[0] >= 32_768,
        "visited prefix bytes must be charged after a completed error: {work:?}"
    );
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn parenthesis_projection_reports_work_and_observes_cancellation() {
    use crate::storage::Interrupted;
    let engine = Engine::default();
    let control = Control::default();
    let source = format!(
        "sum({}counter_total{})",
        "(".repeat(10_000),
        ")".repeat(10_000)
    );
    let query = engine
        .compile(source.as_bytes(), EngineOptions::default(), &control)
        .unwrap();
    let Expr::Aggregate {
        expression: Some(argument),
        ..
    } = query.expression.arena[query.expression.root].expression
    else {
        panic!("aggregate argument");
    };
    let account = engine.accounting.query();
    let before = account.snapshot().work;
    let result = crate::testing::test_storage::interrupt_during(&account, &control, || {
        let child = query.preprocessing.child(
            &query.expression,
            query.expression.root,
            argument,
            &control,
            &account,
        )?;
        control.check()?;
        Ok(child)
    });
    assert_eq!(result, Err(Interrupted::Cancelled));
    assert!(account.snapshot().work - before < 10_000);
    drop(query);
    account.snapshot().assert_memory_released();
    drop(account);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn cancellation_in_label_callbacks_stops_each_metadata_walk_and_releases_owners() {
    use crate::{storage::Interrupted, testing::test_storage::observe_label_reads};
    const LABELS: usize = 4096;
    for source in [
        &b"counter_total"[..],
        b"counter_total[2s]",
        b"rate(counter_total[2s])",
        b"sum(counter_total)",
        b"scalar(counter_total)",
    ] {
        let mut provider = FixtureProvider::new(2, 1, 1);
        for index in 2..LABELS {
            provider.series[0]
                .labels
                .push((format!("z{index:05}").into_bytes(), b"v".to_vec()));
        }
        let engine = Engine::default();
        let control = Control::default();
        let query = engine.compile(source, options(true), &control).unwrap();
        let mut sink = RecordingSink::default();
        let (result, reads) = observe_label_reads(&control, None, || {
            query.execute(
                &provider,
                QueryRequest::Instant { time_ms: 2000 },
                &control,
                &mut sink,
            )
        });
        result.unwrap();
        assert!(reads >= LABELS);
        provider.assert_closed();
        drop((query, sink));
        engine.accounting.snapshot().assert_memory_released();
        for cancel_at in (2..reads).step_by(provider.series[0].labels.len()) {
            let control = Control::default();
            let query = engine.compile(source, options(true), &control).unwrap();
            let mut sink = RecordingSink::default();
            let (result, observed) = observe_label_reads(&control, Some(cancel_at), || {
                query.execute(
                    &provider,
                    QueryRequest::Instant { time_ms: 2000 },
                    &control,
                    &mut sink,
                )
            });
            let error = result.unwrap_err();
            assert!(matches!(
                error,
                ExecutionError::Evaluation(EvaluationError::Interrupted(Interrupted::Cancelled))
                    | ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Interrupted(Interrupted::Cancelled)
                    ))
            ));
            assert!(sink.begun && sink.aborted && !sink.committed);
            provider.assert_closed();
            drop((error, query, sink));
            engine.accounting.snapshot().assert_memory_released();
            assert_eq!(
                observed,
                cancel_at,
                "{}: cancellation callback must end this walk",
                String::from_utf8_lossy(source)
            );
        }
    }
}

#[test]
fn selection_input_cancellation_and_partial_output_release_all_owners() {
    use crate::testing::test_storage::counter as sample;
    fn native_sample(index: usize) -> crate::testing::samples::Sample {
        let mut point = sample(index);
        point.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram {
                schema: -53,
                count: 3.0,
                sum: 5.0,
                zero_count: 7.0,
                positive_buckets: Some(vec![1.0, 2.0].into()),
                custom_values: Some(vec![1.0].into()),
                ..crate::histogram::FloatHistogram::default()
            },
        );
        point
    }
    for (operator, native) in [
        ("topk", false),
        ("bottomk", false),
        ("limitk", false),
        ("limit_ratio", false),
        ("limitk", true),
        ("limit_ratio", true),
    ] {
        for cancel in [false, true] {
            let mut provider = FixtureProvider::new(1, 1, 8);
            for series in &mut provider.series {
                series.source.sample = if native { native_sample } else { sample };
            }
            let engine = Engine::default();
            let control = Control::default();
            let parameter = if operator == "limit_ratio" { "-1" } else { "8" };
            let source = format!("{operator}({parameter},counter_total)");
            let mut settings = EngineOptions::default();
            settings.parser.experimental_functions = true;
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            let mut sink = RecordingSink {
                fail_after: (!cancel).then_some(2),
                ..RecordingSink::default()
            };
            if cancel {
                // All eight inputs have one sample. Interrupt the last input before ranking.
                provider.series[7].source.cancel_position = Some(0);
            }
            let error = query
                .execute(
                    &provider,
                    QueryRequest::Instant { time_ms: 1000 },
                    &control,
                    &mut sink,
                )
                .unwrap_err();
            if cancel {
                assert_eq!(sink.chunks, 0);
                assert!(matches!(
                    error,
                    ExecutionError::Evaluation(EvaluationError::Interrupted(
                        Interrupted::Cancelled
                    )) | ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Interrupted(Interrupted::Cancelled)
                    ))
                ));
            } else {
                assert!(matches!(error, ExecutionError::Sink(_)));
            }
            assert!(sink.begun && sink.aborted && !sink.committed);
            provider.assert_closed();
            drop((error, query, sink));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn info_checks_native_samples_without_a_simultaneous_base_but_skips_empty_step_join_duplicates() {
    use crate::testing::samples::{Sample, SampleValue};
    use crate::{histogram::FloatHistogram, model::value::STALE_NAN_BITS};
    fn base(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 77,
            value: SampleValue::Float(if index == 0 {
                f64::from_bits(STALE_NAN_BITS)
            } else {
                42.0
            }),
        }
    }
    fn native_then_float(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: if index == 0 {
                SampleValue::FloatHistogram(FloatHistogram::default())
            } else {
                SampleValue::Float(1.0)
            },
        }
    }
    for native in [false, true] {
        let mut provider = FixtureProvider::new(2, 1, 3);
        provider.series[0].source.sample = base;
        for (index, series) in provider.series.iter_mut().enumerate().skip(1) {
            series.labels = vec![
                (b"__name__".to_vec(), b"target_info".to_vec()),
                (b"data".to_vec(), index.to_string().into_bytes()),
                (b"instance".to_vec(), b"0".to_vec()),
                (b"job".to_vec(), b"worker".to_vec()),
            ];
        }
        provider.series[1].source.count = 1;
        if native {
            provider.series[2].source.sample = native_then_float;
        }
        let engine = Engine::default();
        let control = Control::default();
        let mut settings = EngineOptions::default();
        settings.parser.experimental_functions = true;
        let query = engine
            .compile(b"info(counter_total)", settings, &control)
            .unwrap();
        let report = query.collect_reported(
            &provider,
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 2000,
                step_ms: 1000,
            },
            &control,
        );
        if native {
            assert!(
                matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Runtime(bytes))) if bytes.starts_with(b"this should be an info metric, with float samples:"))
            );
        } else {
            let output = report.result.as_ref().unwrap();
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                5,
                "the implicit info selector participates before base/winner filtering",
            );
            assert_eq!(output.series.len(), 1);
            assert_eq!(output.series[0].points.len(), 1);
            assert_eq!(output.series[0].points[0].time_ms, 2000);
            assert_eq!(float_bits(&output.series[0].points[0]), 42.0_f64.to_bits());
            assert!(
                output.series[0]
                    .labels
                    .0
                    .iter()
                    .any(|label| label.name == b"data" && label.value == b"2")
            );
        }
        provider.assert_closed();
        drop((report, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

fn mapped_group_provider(page: usize, groups: usize) -> FixtureProvider {
    fn counter<const SCALE: u64>(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(
                (index as u64 + 1) as f64 * SCALE as f64,
            ),
        }
    }
    let mut provider = FixtureProvider::new(5, page, groups * 2);
    for (index, series) in provider.series.iter_mut().enumerate() {
        let group = groups - 1 - index / 2;
        series.labels = vec![
            (b"__name__".to_vec(), b"counter_total".to_vec()),
            (b"instance".to_vec(), format!("g{group:04}").into_bytes()),
            (b"member".to_vec(), (index % 2).to_string().into_bytes()),
        ];
        series.source.sample = if group.is_multiple_of(2) {
            counter::<1>
        } else {
            counter::<2>
        };
        series.source.counters = Default::default();
    }
    provider
}

fn native_mapped_group_provider(page: usize, groups: usize) -> FixtureProvider {
    native_group_provider::<false>(page, groups)
}

fn native_variance_group_provider(page: usize, groups: usize) -> FixtureProvider {
    native_group_provider::<true>(page, groups)
}

fn native_group_provider<const BUCKETS: bool>(page: usize, groups: usize) -> FixtureProvider {
    fn point<const COUNT: u64, const SUM: u64, const BUCKETS: bool>(
        index: usize,
    ) -> crate::testing::samples::Sample {
        let time = (index + 1) as f64;
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::FloatHistogram(
                crate::histogram::FloatHistogram {
                    schema: if BUCKETS {
                        crate::histogram::CUSTOM_BUCKETS_SCHEMA
                    } else {
                        0
                    },
                    zero_threshold: if BUCKETS { 0.0 } else { 128.0 },
                    zero_count: if BUCKETS { 0.0 } else { COUNT as f64 * time },
                    count: COUNT as f64 * time,
                    sum: SUM as f64 * time * time,
                    positive_spans: BUCKETS.then(|| {
                        vec![crate::histogram::Span {
                            offset: 1,
                            length: 1,
                        }]
                        .into()
                    }),
                    positive_buckets: BUCKETS.then(|| vec![COUNT as f64 * time].into()),
                    custom_values: BUCKETS.then(|| vec![1.0, 3.0].into()),
                    ..crate::histogram::FloatHistogram::default()
                },
            ),
        }
    }
    let mut provider = mapped_group_provider(page, groups);
    for (index, series) in provider.series.iter_mut().enumerate() {
        let group = groups - 1 - index / 2;
        series.source.sample = match (group.is_multiple_of(2), index % 2) {
            (true, 0) => point::<1, 2, BUCKETS>,
            (true, _) => point::<3, 12, BUCKETS>,
            (false, 0) => point::<1, 4, BUCKETS>,
            (false, _) => point::<3, 24, BUCKETS>,
        };
    }
    provider
}

fn native_group_field_expected(function: &str, average: bool, group: usize, time: f64) -> f64 {
    let factor = if group.is_multiple_of(2) { 1.0 } else { 2.0 };
    let divisor = if average { 2.0 } else { 1.0 };
    match function {
        "histogram_sum" => factor * 14.0 * time * time / divisor,
        "histogram_count" => 4.0 * time / divisor,
        "histogram_avg" => factor * 3.5 * time,
        "histogram_stdvar" => {
            let distance = 2.0 - factor * 3.5 * time;
            distance * distance
        }
        "histogram_stddev" => (2.0 - factor * 3.5 * time).abs(),
        _ => panic!("unknown native field map"),
    }
}

#[test]
fn native_group_maps_check_complete_results_before_bounded_source_reads() {
    let mut growth = Vec::new();
    for function in [
        "histogram_sum",
        "histogram_count",
        "histogram_avg",
        "histogram_stdvar",
        "histogram_stddev",
    ] {
        for operator in ["sum", "avg"] {
            for delayed in [false, true] {
                for page in [1, 17, 1024] {
                    for groups in [2_usize, 4, 8, 16] {
                        let variance = function.starts_with("histogram_std");
                        let provider = if variance {
                            native_variance_group_provider(page, groups)
                        } else {
                            native_mapped_group_provider(page, groups)
                        };
                        let engine = Engine::default();
                        let control = Control::default();
                        let expression =
                            format!("{function}({operator} by(instance)(counter_total))");
                        let query = engine
                            .compile(expression.as_bytes(), options(delayed), &control)
                            .unwrap();
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Range {
                                start_ms: 3000,
                                end_ms: 5000,
                                step_ms: 1000,
                            },
                            &control,
                        );
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        assert_eq!(result.series.len(), groups);
                        for (group, row) in result.series.iter().enumerate() {
                            assert_eq!(row.labels.0.len(), 1);
                            assert_eq!(&*row.labels.0[0].name, b"instance");
                            assert_eq!(&*row.labels.0[0].value, format!("g{group:04}").as_bytes());
                            assert_eq!(row.points.len(), 3);
                            for (tick, point) in row.points.iter().enumerate() {
                                let time = (tick + 3) as f64;
                                assert_eq!(point.time_ms, (tick as i64 + 3) * 1000);
                                assert_eq!(
                                    float_bits(point),
                                    native_group_field_expected(
                                        function,
                                        operator == "avg",
                                        group,
                                        time
                                    )
                                    .to_bits()
                                );
                            }
                        }
                        assert_eq!(report.observations.output_samples, (3 * groups) as u64);
                        assert_eq!(
                            report
                                .observations
                                .statistics
                                .samples
                                .total_queryable_samples,
                            (if variance { 78 } else { 66 } * groups) as u64
                        );
                        assert_eq!(
                            report.observations.memory[MemoryKind::Workspace as usize].current,
                            0
                        );
                        provider.assert_closed();
                        println!(
                            "native-group-complete function={function} operator={operator} delayed={delayed} page={page} groups={groups} fetched={} work={}",
                            report.observations.samples_fetched, report.observations.work
                        );
                        growth.push(report.observations.samples_fetched);
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
    // Complete values and ownership precede the read-growth assertion.
    assert!(
        growth.chunks_exact(4).all(|group| group[3] <= 3 * group[2]),
        "native field maps must avoid unrelated group rereads: {growth:?}"
    );
}

#[test]
fn aggregate_label_borrows_outlive_machines_and_materialize_at_descriptor_boundaries() {
    for (expression, expected_labels, value_factor) in [
        ("abs(sum by(instance)(counter_total))", 1, 1.0),
        ("topk(2,sum by(instance)(counter_total))", 1, 1.0),
        ("bottomk(2,sum by(instance)(counter_total))", 1, 1.0),
        ("abs(topk(2,sum by(instance)(counter_total)))", 1, 1.0),
        (
            "label_join(topk(2,sum by(instance)(counter_total)), \"row\", \"/\", \"instance\")",
            2,
            1.0,
        ),
        (
            "label_join(abs(sum by(instance)(counter_total)), \"row\", \"/\", \"instance\")",
            2,
            1.0,
        ),
        (
            "sum by(instance)(counter_total) + on(instance) sum by(instance)(counter_total)",
            1,
            2.0,
        ),
        (
            "sum by(instance)(counter_total) or sum by(instance)(counter_total)",
            1,
            1.0,
        ),
        ("quantile by(instance)(0.5,counter_total)", 1, 0.5),
        ("abs(quantile by(instance)(0.5,counter_total))", 1, 0.5),
        (
            "label_join(quantile by(instance)(0.5,counter_total), \"row\", \"/\", \"instance\")",
            2,
            0.5,
        ),
    ] {
        for delayed in [false, true] {
            for page in [1, 17, 1024] {
                let (collected, retained) = {
                    let input = mapped_group_provider(page, 2);
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let request = QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 2000,
                        step_ms: 1000,
                    };
                    let (result, _) = query.collect(&input, request, &control).unwrap();
                    input.assert_closed();
                    (result, engine.accounting.clone())
                };
                assert_eq!(collected.series.len(), 2);
                for (group, row) in collected.series.iter().enumerate() {
                    assert_eq!(
                        row.labels.0[0].value.as_ref(),
                        format!("g{group:04}").as_bytes()
                    );
                    assert_eq!(row.labels.0.len(), expected_labels);
                    if expected_labels == 2 {
                        assert_eq!(row.labels.0[1].name.as_ref(), b"row");
                        assert_eq!(row.labels.0[1].value, row.labels.0[0].value);
                    }
                    assert_eq!(row.points.len(), 2);
                    for (tick, point) in row.points.iter().enumerate() {
                        assert_eq!(point.time_ms, (tick as i64 + 1) * 1000);
                        assert_eq!(
                            float_bits(point),
                            (value_factor * 2.0 * (group + 1) as f64 * (tick + 1) as f64).to_bits()
                        );
                    }
                }
                drop(collected);
                retained.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn projected_groups_check_complete_results_before_bounded_source_reads() {
    let mut scaling = Vec::new();
    let mut complete = 0;
    for delayed in [false, true] {
        for page in [1, 17, 1024] {
            for window in [false, true] {
                let body = if window {
                    "rate(counter_total[3s])"
                } else {
                    "counter_total"
                };
                let aggregate = format!("sum by(instance)({body})");
                let join = format!("label_join({aggregate},\"row\",\"/\",\"instance\")");
                let replace =
                    format!("label_replace({aggregate},\"row\",\"$1\",\"instance\",\"(.*)\")");
                let expressions = [
                    join.clone(),
                    replace.clone(),
                    format!("abs({join})"),
                    format!("label_join({replace},\"alias\",\"/\",\"instance\")"),
                ];
                for (request_index, request) in [
                    QueryRequest::Instant { time_ms: 3000 },
                    QueryRequest::Range {
                        start_ms: 3000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                    QueryRequest::Range {
                        start_ms: 3000,
                        end_ms: 5000,
                        step_ms: 1000,
                    },
                ]
                .into_iter()
                .enumerate()
                {
                    for (shape, expression) in expressions.iter().enumerate() {
                        let mut reads = Vec::new();
                        for groups in [2, 4, 8, 16] {
                            let provider = mapped_group_provider(page, groups);
                            let engine = Engine::default();
                            let control = Control::default();
                            let query = engine
                                .compile(expression.as_bytes(), options(delayed), &control)
                                .unwrap();
                            let report = query.collect_reported(&provider, request, &control);
                            let result = report.result.as_ref().unwrap();
                            assert!(report.annotations.is_empty());
                            assert_eq!(result.series.len(), groups);
                            let points = if request_index == 2 { 3 } else { 1 };
                            let mut seen = vec![false; groups];
                            for (position, row) in result.series.iter().enumerate() {
                                let instance = row
                                    .labels
                                    .0
                                    .iter()
                                    .find(|label| &*label.name == b"instance")
                                    .unwrap();
                                let group = std::str::from_utf8(&instance.value).unwrap()[1..]
                                    .parse::<usize>()
                                    .unwrap();
                                assert!(group < groups && !seen[group]);
                                seen[group] = true;
                                if request_index != 0 {
                                    assert_eq!(group, position);
                                }
                                assert_eq!(row.labels.0.len(), if shape == 3 { 3 } else { 2 });
                                let expected = format!("g{group:04}");
                                for label in &*row.labels.0 {
                                    assert!(matches!(
                                        &*label.name,
                                        b"instance" | b"row" | b"alias"
                                    ));
                                    assert_eq!(&*label.value, expected.as_bytes());
                                }
                                assert_eq!(row.points.len(), points);
                                for (tick, point) in row.points.iter().enumerate() {
                                    assert_eq!(point.time_ms, (tick as i64 + 3) * 1000);
                                    let scale = if group % 2 == 0 { 2.0 } else { 4.0 };
                                    let expected = if window {
                                        scale
                                    } else {
                                        scale * (tick + 3) as f64
                                    };
                                    assert_eq!(float_bits(point), expected.to_bits());
                                }
                            }
                            assert!(seen.into_iter().all(|present| present));
                            assert_eq!(
                                report.observations.output_samples,
                                (points * groups) as u64
                            );
                            assert_eq!(
                                report.observations.memory[MemoryKind::Workspace as usize].current,
                                0
                            );
                            reads.push(report.observations.samples_fetched);
                            provider.assert_closed();
                            drop((report, query));
                            engine.accounting.snapshot().assert_memory_released();
                            complete += 1;
                        }
                        scaling.push((delayed, page, window, request_index, shape, reads));
                    }
                }
            }
        }
    }
    assert_eq!(complete, 576);
    println!("complete projected-group outcomes={complete}; source reads={scaling:?}");
    // Check growth only after every full numerical and ownership outcome has passed.
    for (delayed, page, window, request, shape, reads) in scaling {
        if !window {
            assert!(
                reads[3] <= reads[2] * 3,
                "quadratic projection reads: delayed={delayed} page={page} request={request} shape={shape} reads={reads:?}"
            );
        }
    }
}

#[test]
fn mapped_ranges_keep_nested_map_materialization_on_the_owned_path() {
    for function in [
        "rate",
        "increase",
        "delta",
        "irate",
        "idelta",
        "sum_over_time",
        "avg_over_time",
        "min_over_time",
        "max_over_time",
        "count_over_time",
        "present_over_time",
        "stdvar_over_time",
        "stddev_over_time",
    ] {
        for aggregate in [false, true] {
            let child = format!("abs(abs({function}(counter_total[3s])))");
            let expression = if aggregate {
                format!("sum by(instance)({child})")
            } else {
                child
            };
            for page in [1, 17, 1024] {
                for delayed in [false, true] {
                    let mut provider = mapped_group_provider(page, 2);
                    for row in &mut provider.series {
                        row.labels.extend([
                            (b"__type__".to_vec(), b"counter".to_vec()),
                            (b"__unit__".to_vec(), b"raw".to_vec()),
                            (b"empty".to_vec(), Vec::new()),
                        ]);
                        row.labels.sort_by(|left, right| left.0.cmp(&right.0));
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 3000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    assert_eq!(
                        report.result.as_ref().unwrap().series.len(),
                        if aggregate { 2 } else { 4 }
                    );
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn mapped_ranges_borrow_complete_labels_with_child_metadata_projection() {
    let mut pairs = 0;
    for function in [
        "rate",
        "increase",
        "delta",
        "irate",
        "idelta",
        "sum_over_time",
        "avg_over_time",
    ] {
        for shape in 0..8 {
            let child = format!("{function}(counter_total[3s])");
            let threshold = match function {
                "sum_over_time" => 9.0,
                "avg_over_time" => 3.0,
                "increase" | "delta" => 4.5,
                _ => 1.5,
            };
            let parameter = format!("scalar(vector({threshold}))");
            let expression = match shape {
                0 => format!("{child}/3"),
                1 => format!("3/{child}"),
                2 => format!("abs({child})"),
                3 => format!("ceil({child})"),
                4 => format!("{child}>{parameter}"),
                5 => format!("{child}>bool {parameter}"),
                6 => format!("{parameter}<{child}"),
                _ => format!("{parameter}<bool {child}"),
            };
            for delayed in [false, true] {
                for page in [1, 17, 1024] {
                    let mut provider = mapped_group_provider(page, 2);
                    for row in &mut provider.series {
                        row.labels.extend([
                            (b"__type__".to_vec(), b"counter".to_vec()),
                            (b"__unit__".to_vec(), b"KiB".to_vec()),
                            (b"empty".to_vec(), Vec::new()),
                        ]);
                        row.labels.sort_by(|left, right| left.0.cmp(&right.0));
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 3000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(
                        result.series.len(),
                        if matches!(shape, 4 | 6)
                            && !matches!(function, "sum_over_time" | "avg_over_time")
                        {
                            2
                        } else {
                            4
                        }
                    );
                    for row in &*result.series {
                        let labels = row
                            .labels
                            .0
                            .iter()
                            .map(|label| (&*label.name, &*label.value))
                            .collect::<Vec<_>>();
                        assert_eq!(
                            labels.iter().map(|(key, _)| *key).collect::<Vec<_>>(),
                            [
                                b"empty".as_slice(),
                                b"instance".as_slice(),
                                b"member".as_slice()
                            ]
                        );
                        assert_eq!(labels[0].1, b"");
                        assert!(matches!(labels[1].1, b"g0000" | b"g0001"));
                        assert!(matches!(labels[2].1, b"0" | b"1"));
                        let scale = if labels[1].1 == b"g0000" { 1.0 } else { 2.0 };
                        let expected = (3..=5)
                            .filter_map(|time| {
                                let value = scale
                                    * match function {
                                        "sum_over_time" => (time - 1) as f64 * 3.0,
                                        "avg_over_time" => (time - 1) as f64,
                                        "increase" | "delta" => 3.0,
                                        _ => 1.0,
                                    };
                                if matches!(shape, 4 | 6) && value <= threshold {
                                    return None;
                                }
                                let mapped: f64 = match shape {
                                    0 => value / 3.0,
                                    1 => 3.0 / value,
                                    5 | 7 => f64::from(value > threshold),
                                    _ => value,
                                };
                                Some((time * 1000, mapped.to_bits()))
                            })
                            .collect::<Vec<_>>();
                        assert_eq!(
                            row.points
                                .iter()
                                .map(|point| (point.time_ms, float_bits(point)))
                                .collect::<Vec<_>>(),
                            expected
                        );
                    }
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                    pairs += 1;
                }
            }
        }
    }
    assert_eq!(pairs, 336);
}

#[test]
fn mapped_reducers_borrow_labels_with_independent_values_and_membership() {
    let mut pairs = 0;
    for function in [
        "min_over_time",
        "max_over_time",
        "count_over_time",
        "present_over_time",
        "stdvar_over_time",
        "stddev_over_time",
    ] {
        for aggregate in [false, true] {
            for shape in 0..8 {
                let child = format!("{function}(counter_total[3s])");
                let threshold = match function {
                    "min_over_time" | "count_over_time" => 2.5,
                    "max_over_time" => 4.5,
                    "present_over_time" => 0.5,
                    "stdvar_over_time" => 1.5,
                    _ => 1.1,
                };
                let parameter = format!("scalar(vector({threshold}))");
                let mapped = match shape {
                    0 => format!("{child}/3"),
                    1 => format!("3/{child}"),
                    2 => format!("abs({child})"),
                    3 => format!("ceil({child})"),
                    4 => format!("{child}>{parameter}"),
                    5 => format!("{child}>bool {parameter}"),
                    6 => format!("{parameter}<{child}"),
                    _ => format!("{parameter}<bool {child}"),
                };
                let expression = if aggregate {
                    format!("sum by(instance)({mapped})")
                } else {
                    mapped
                };
                for delayed in [false, true] {
                    for page in [1, 17, 1024] {
                        let mut provider = mapped_group_provider(page, 2);
                        for row in &mut provider.series {
                            row.labels.extend([
                                (b"__type__".to_vec(), b"gauge".to_vec()),
                                (b"__unit__".to_vec(), b"KiB".to_vec()),
                                (b"empty".to_vec(), Vec::new()),
                            ]);
                            row.labels.sort_by(|a, b| a.0.cmp(&b.0));
                        }
                        let engine = Engine::default();
                        let control = Control::default();
                        let query = engine
                            .compile(expression.as_bytes(), options(delayed), &control)
                            .unwrap();
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Range {
                                start_ms: 3000,
                                end_ms: 5000,
                                step_ms: 1000,
                            },
                            &control,
                        );
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        let mut expected = Vec::new();
                        for group in 0..2 {
                            let scale = (group + 1) as f64;
                            let points = (3..=5)
                                .filter_map(|time| {
                                    let value = match function {
                                        "min_over_time" => (time - 2) as f64 * scale,
                                        "max_over_time" => time as f64 * scale,
                                        "count_over_time" => 3.0,
                                        "present_over_time" => 1.0,
                                        "stdvar_over_time" => (2.0 / 3.0) * scale * scale,
                                        // Population deviation of three consecutive integers.
                                        _ => 0.816_496_580_927_726 * scale,
                                    };
                                    if matches!(shape, 4 | 6) && value <= threshold {
                                        return None;
                                    }
                                    let value = match shape {
                                        0 => value / 3.0,
                                        1 => 3.0 / value,
                                        3 => value.ceil(),
                                        5 | 7 => f64::from(value > threshold),
                                        _ => value,
                                    };
                                    Some((
                                        time * 1000,
                                        (if aggregate { value + value } else { value }).to_bits(),
                                    ))
                                })
                                .collect::<Vec<_>>();
                            if points.is_empty() {
                                continue;
                            }
                            for member in 0..if aggregate { 1 } else { 2 } {
                                let mut labels = vec![(
                                    b"instance".to_vec(),
                                    format!("g{group:04}").into_bytes(),
                                )];
                                if !aggregate {
                                    labels.insert(0, (b"empty".to_vec(), Vec::new()));
                                    labels.push((
                                        b"member".to_vec(),
                                        member.to_string().into_bytes(),
                                    ));
                                }
                                expected.push((labels, points.clone()));
                            }
                        }
                        let mut actual = result
                            .series
                            .iter()
                            .map(|row| {
                                (
                                    row.labels
                                        .0
                                        .iter()
                                        .map(|l| (l.name.to_vec(), l.value.to_vec()))
                                        .collect::<Vec<_>>(),
                                    row.points
                                        .iter()
                                        .map(|p| (p.time_ms, float_bits(p)))
                                        .collect::<Vec<_>>(),
                                )
                            })
                            .collect::<Vec<_>>();
                        actual.sort();
                        expected.sort();
                        assert_eq!(
                            actual, expected,
                            "{expression} delayed={delayed} page={page}"
                        );
                        provider.assert_closed();
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                        pairs += 1;
                    }
                }
            }
        }
    }
    assert_eq!(pairs, 576);
}

#[test]
fn mapped_reducers_preserve_mixed_diagnostics_and_native_counts() {
    use crate::model::annotations::AnnotationKind;
    fn sample<const STATE: u8>(index: usize) -> crate::testing::samples::Sample {
        let mut point = native_range_sample(index % 3);
        point.time_ms = (index as i64 + 1) * 1000;
        point.start_time_ms = 0;
        if STATE != 2 && !(STATE == 1 && index % 3 == 1) {
            point.value = crate::testing::samples::SampleValue::Float(if STATE == 3 {
                f64::from_bits(0x7ff0_0000_0000_0002)
            } else {
                (index % 3 + 1) as f64
            });
        }
        point
    }
    for function in [
        "min_over_time",
        "max_over_time",
        "count_over_time",
        "present_over_time",
        "stdvar_over_time",
        "stddev_over_time",
    ] {
        for state in 0..6 {
            for delayed in [false, true] {
                for page in [1, 17, 1024] {
                    let mut provider = mapped_group_provider(page, 2);
                    for row in &mut provider.series {
                        row.source.count = match state {
                            4 => 0,
                            5 => 1,
                            _ => 5,
                        };
                        row.source.sample = match state {
                            1 => sample::<1>,
                            2 => sample::<2>,
                            3 => sample::<3>,
                            _ => sample::<0>,
                        };
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let source = format!("sum by(instance)(abs({function}(counter_total[3s])))");
                    let query = engine
                        .compile(source.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 3000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    let expected: Option<f64> = match (function, state) {
                        (_, 3 | 4) => None,
                        ("count_over_time", 5) => Some(1.0),
                        ("count_over_time", _) => Some(3.0),
                        ("present_over_time", _) => Some(1.0),
                        (_, 2) => None,
                        ("stdvar_over_time" | "stddev_over_time", 5) => Some(0.0),
                        (_, 5) | ("min_over_time", _) => Some(1.0),
                        ("max_over_time", _) => Some(3.0),
                        (_, 1) => Some(1.0),
                        ("stdvar_over_time", _) => Some(2.0 / 3.0),
                        _ => Some(0.816_496_580_927_726),
                    };
                    assert_eq!(result.series.len(), if expected.is_some() { 2 } else { 0 });
                    if let Some(value) = expected {
                        for row in &*result.series {
                            assert_eq!(row.labels.0.len(), 1);
                            assert_eq!(&*row.labels.0[0].name, b"instance");
                            assert!(matches!(&*row.labels.0[0].value, b"g0000" | b"g0001"));
                            let times: &[i64] = if state == 5 {
                                &[3000]
                            } else {
                                &[3000, 4000, 5000]
                            };
                            assert_eq!(
                                row.points
                                    .iter()
                                    .map(|point| (point.time_ms, float_bits(point)))
                                    .collect::<Vec<_>>(),
                                times
                                    .iter()
                                    .map(|time| (*time, (value + value).to_bits()))
                                    .collect::<Vec<_>>()
                            );
                        }
                    }
                    let mixed_info =
                        state == 1 && !matches!(function, "count_over_time" | "present_over_time");
                    assert_eq!(report.annotations.len(), usize::from(mixed_info));
                    if mixed_info {
                        let annotation = report.annotations.iter().next().unwrap();
                        assert_eq!(
                            annotation.kind,
                            AnnotationKind::HistogramIgnoredInMixedRange
                        );
                        let span = annotation.span.unwrap();
                        assert_eq!(&source[span.start..span.end], "counter_total[3s]");
                        let message = r#"PromQL info: ignored histograms in a range containing both floats and histograms for metric name "counter_total""#;
                        assert_eq!(annotation.raw_message, message.as_bytes());
                        assert_eq!(
                            annotation.message,
                            format!("{message} (1:{})", span.start + 1).as_bytes()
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

fn typed_rate_family_sample<const STATE: u8>(index: usize) -> crate::testing::samples::Sample {
    let mut point = diagnostic_sample(index);
    point.time_ms = [500, 1500, 2500, 4500][index];
    point.value = if (STATE == 3 && index == 0) || (STATE == 4 && index == 2) || STATE == 5 {
        native_range_sample(index).value
    } else {
        crate::testing::samples::SampleValue::Float(match STATE {
            1 => [10.0, 20.0, 2.0, 4.0][index],
            2 => [2.0, 5.0, 11.0, 3.0][index],
            6 => [-10.0, -4.0, 3.0, -5.0][index],
            _ => [2.0, 5.0, 11.0, 17.0][index],
        })
    };
    point
}

#[test]
fn mapped_ranges_preserve_typed_endpoints_and_irregular_reset_values() {
    use crate::model::annotations::AnnotationKind;
    let mut pairs = 0;
    for function in ["delta", "irate", "idelta", "sum_over_time", "avg_over_time"] {
        for state in 0..if matches!(function, "sum_over_time" | "avg_over_time") {
            7
        } else {
            6
        } {
            let expected: Option<f64> = match (function, state) {
                (_, 4 | 5) | ("delta" | "sum_over_time" | "avg_over_time", 3) => None,
                ("sum_over_time", 0) => Some(35.0),
                ("sum_over_time", 1) => Some(36.0),
                ("sum_over_time", 2) => Some(21.0),
                ("sum_over_time", 6) => Some(-16.0),
                ("avg_over_time", 0) => Some(8.75),
                ("avg_over_time", 1) => Some(9.0),
                ("avg_over_time", 2) => Some(5.25),
                ("avg_over_time", 6) => Some(-4.0),
                ("delta", 0) => Some(16.875),
                ("delta", 1) => Some(-6.75),
                ("delta", 2) => Some(1.125),
                ("irate", 0 | 3) => Some(3.0),
                ("irate", 1) => Some(1.0),
                ("irate", 2) => Some(1.5),
                ("idelta", 0 | 3) => Some(6.0),
                ("idelta", 1) => Some(2.0),
                ("idelta", 2) => Some(-8.0),
                _ => unreachable!(),
            };
            for delayed in [false, true] {
                for page in [1, 17, 1024] {
                    let mut provider = mapped_group_provider(page, 1);
                    for row in &mut provider.series {
                        row.labels[0].1 = b"m".to_vec();
                        row.source.count = 4;
                        row.source.sample = match state {
                            0 => typed_rate_family_sample::<0>,
                            1 => typed_rate_family_sample::<1>,
                            2 => typed_rate_family_sample::<2>,
                            3 => typed_rate_family_sample::<3>,
                            4 => typed_rate_family_sample::<4>,
                            5 => typed_rate_family_sample::<5>,
                            _ => typed_rate_family_sample::<6>,
                        };
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(
                            format!("abs({function}(m[4500ms]))").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 4500,
                            end_ms: 4501,
                            step_ms: 1,
                        },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(
                        !report
                            .annotations
                            .iter()
                            .any(|a| a.kind == AnnotationKind::PossibleNonCounter)
                    );
                    let mixed = state == 4
                        || (matches!(function, "delta" | "sum_over_time" | "avg_over_time")
                            && state == 3);
                    assert_eq!(
                        report
                            .annotations
                            .iter()
                            .any(|a| a.kind == AnnotationKind::MixedFloatsHistograms),
                        mixed
                    );
                    assert_eq!(result.series.len(), if expected.is_some() { 2 } else { 0 });
                    if let Some(expected) = expected {
                        for row in &*result.series {
                            assert_eq!(
                                row.points
                                    .iter()
                                    .map(|p| (p.time_ms, float_bits(p)))
                                    .collect::<Vec<_>>(),
                                [4500, 4501].map(|time| (time, expected.abs().to_bits()))
                            );
                        }
                    }
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                    pairs += 1;
                }
            }
        }
    }
    assert_eq!(pairs, 192);
}

#[test]
fn mapped_ranges_preserve_window_diagnostics_and_absent_native_results() {
    fn overlap(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.start_time_ms = [100, 500, 1500, 2500][index];
        sample
    }
    for function in [
        "rate",
        "increase",
        "sum_over_time",
        "avg_over_time",
        "min_over_time",
        "max_over_time",
        "count_over_time",
        "present_over_time",
        "stdvar_over_time",
        "stddev_over_time",
    ] {
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                for state in 0..6 {
                    let mut provider = mapped_group_provider(page, 2);
                    for row in &mut provider.series {
                        row.labels[0].1 = b"m".to_vec();
                        row.source.count = 4;
                        row.source.sample = match state {
                            1 => overlap,
                            2 => mixed_range_sample,
                            3 => native_range_sample,
                            _ => diagnostic_sample,
                        };
                    }
                    if state == 4 {
                        provider.series[0].source.count = 1;
                    }
                    if state == 5 {
                        provider.series[0].source.fail_page = Some(0);
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(
                            format!("sum by(instance)(abs({function}(m[4s])))").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 2000,
                            end_ms: 4000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    if state == 5 {
                        assert!(matches!(&report.result,
                                Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                                if &**bytes == b"injected page failure"));
                    } else {
                        assert!(report.result.is_ok());
                        if matches!(state, 0 | 1 | 4) {
                            assert_eq!(
                                report.annotations.iter().any(|entry| {
                                    entry.kind
                                    == crate::model::annotations::AnnotationKind::PossibleNonCounter
                                }),
                                matches!(function, "rate" | "increase")
                            );
                        }
                    }
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn comparison_maps_borrow_complete_labels_with_exact_membership_and_metadata() {
    fn sample<const KIND: u8>(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::Float(if index == 2 && KIND != 0 {
            f64::from_bits(if KIND == 1 {
                0x7ff8_0000_0000_0001
            } else {
                0x7ff0_0000_0000_0002
            })
        } else if index.is_multiple_of(2) {
            1.0
        } else {
            -1.0
        });
        sample
    }
    let mut pairs = 0;
    for operator in ["==", "!=", ">", "<", ">=", "<="] {
        for scalar_left in [false, true] {
            for boolean in [false, true] {
                for delayed in [false, true] {
                    for page in [1, 17, 1024] {
                        for kind in 0..3 {
                            let threshold = "scalar(vector(time()-3))";
                            let (left, right) = if scalar_left {
                                (threshold, "m_total")
                            } else {
                                ("m_total", threshold)
                            };
                            let modifier = if boolean { " bool" } else { "" };
                            let expression = format!("{left} {operator}{modifier} {right}");
                            let mut provider = comparison_set_provider(page);
                            for row in provider.series.iter_mut().take(4) {
                                row.source.sample = match kind {
                                    0 => sample::<0>,
                                    1 => sample::<1>,
                                    _ => sample::<2>,
                                };
                                row.labels.extend([
                                    (b"__type__".to_vec(), b"gauge".to_vec()),
                                    (b"__unit__".to_vec(), b"KiB".to_vec()),
                                    (b"empty".to_vec(), Vec::new()),
                                ]);
                                row.labels.sort_by(|left, right| left.0.cmp(&right.0));
                            }
                            let engine = Engine::default();
                            let control = Control::default();
                            let query = engine
                                .compile(expression.as_bytes(), options(delayed), &control)
                                .unwrap();
                            let report = query.collect_reported(
                                &provider,
                                QueryRequest::Range {
                                    start_ms: 1000,
                                    end_ms: 5000,
                                    step_ms: 1000,
                                },
                                &control,
                            );
                            let result = report.result.as_ref().unwrap();
                            assert!(report.annotations.is_empty());
                            assert_eq!(result.series.len(), 4, "{expression} kind={kind}");
                            for (index, row) in result.series.iter().enumerate() {
                                let identity = index.to_string();
                                let mut labels = vec![
                                    (b"empty".as_slice(), b"".as_slice()),
                                    (b"instance".as_slice(), identity.as_bytes()),
                                    (b"job".as_slice(), b"worker".as_slice()),
                                ];
                                if !boolean {
                                    labels
                                        .splice(
                                            0..0,
                                            [
                                                (b"__name__".as_slice(), b"m_total".as_slice()),
                                                (b"__type__".as_slice(), b"gauge".as_slice()),
                                                (b"__unit__".as_slice(), b"KiB".as_slice()),
                                            ],
                                        )
                                        .for_each(drop);
                                }
                                assert_eq!(
                                    row.labels
                                        .0
                                        .iter()
                                        .map(|label| (&*label.name, &*label.value))
                                        .collect::<Vec<_>>(),
                                    labels
                                );
                                let expected = (1..=5)
                                    .filter_map(|tick| {
                                        if tick == 3 && kind == 2 {
                                            return None;
                                        }
                                        let vector = if tick == 3 && kind == 1 {
                                            f64::from_bits(0x7ff8_0000_0000_0001)
                                        } else if tick % 2 == 1 {
                                            1.0
                                        } else {
                                            -1.0
                                        };
                                        let threshold = tick as f64 - 3.0;
                                        let (left, right) = if scalar_left {
                                            (threshold, vector)
                                        } else {
                                            (vector, threshold)
                                        };
                                        let keep = match operator {
                                            "==" => left == right,
                                            "!=" => left != right,
                                            ">" => left > right,
                                            "<" => left < right,
                                            ">=" => left >= right,
                                            "<=" => left <= right,
                                            _ => unreachable!(),
                                        };
                                        (boolean || keep).then_some((
                                            tick * 1000,
                                            if boolean {
                                                f64::from(keep).to_bits()
                                            } else {
                                                vector.to_bits()
                                            },
                                        ))
                                    })
                                    .collect::<Vec<_>>();
                                assert_eq!(
                                    row.points
                                        .iter()
                                        .map(|point| (point.time_ms, float_bits(point)))
                                        .collect::<Vec<_>>(),
                                    expected,
                                    "{expression} kind={kind} delayed={delayed} page={page}"
                                );
                            }
                            provider.assert_closed();
                            drop((report, query));
                            engine.accounting.snapshot().assert_memory_released();
                            pairs += 1;
                        }
                    }
                }
            }
        }
    }
    assert_eq!(pairs, 432);
}

#[test]
fn comparison_label_borrows_preserve_parameter_diagnostics_and_failures() {
    fn two(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(2.0),
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for mode in 0..3 {
                for (scalar_left, boolean) in
                    [(false, false), (true, false), (false, true), (true, true)]
                {
                    let parameter = if mode == 1 {
                        "scalar(sum(p))"
                    } else {
                        "scalar(min(p))"
                    };
                    let operator = if boolean { "!= bool" } else { "!=" };
                    let child = if scalar_left {
                        format!("{parameter} {operator} counter_total")
                    } else {
                        format!("counter_total {operator} {parameter}")
                    };
                    let mut provider = mapped_group_provider(page, 2);
                    let mut parameters = mapped_group_provider(page, 1);
                    for (index, row) in parameters.series.iter_mut().enumerate() {
                        row.labels[0].1 = b"p".to_vec();
                        row.source.sample = if index == 0 { two } else { native_range_sample };
                        if mode == 2 {
                            row.source.fail_page = Some(0);
                        }
                    }
                    provider.series.extend(parameters.series);
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(
                            format!("sum by(instance)({child})").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 3000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    if mode == 2 {
                        assert!(matches!(&report.result,
                                Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                                if &**bytes == b"injected page failure"));
                    } else {
                        assert_eq!(report.result.as_ref().unwrap().series.len(), 2);
                        let expected = if mode == 0 {
                            crate::model::annotations::AnnotationKind::HistogramIgnoredInAggregation(
                                TokenKind::MIN,
                            )
                        } else {
                            crate::model::annotations::AnnotationKind::MixedFloatsHistogramsAggregation
                        };
                        let severity = if mode == 0 {
                            crate::model::annotations::Severity::Info
                        } else {
                            crate::model::annotations::Severity::Warning
                        };
                        assert!(
                            report
                                .annotations
                                .iter()
                                .any(|annotation| annotation.kind == expected
                                    && annotation.severity == severity)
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

#[test]
fn scalar_arithmetic_maps_borrow_complete_labels_on_both_sides() {
    let mut children = Vec::new();
    for operator in ["+", "-", "*", "/", "%", "^", "atan2"] {
        children.push(format!("counter_total {operator} 3"));
        children.push(format!("3 {operator} counter_total"));
    }
    children.extend([
        "counter_total/(time()-4)".to_owned(),
        "(time()-4)/counter_total".to_owned(),
    ]);
    let mut complete = 0;
    for child in children {
        for delayed in [false, true] {
            let provider = mapped_group_provider(17, 2);
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    format!("sum by(instance)({child})").as_bytes(),
                    options(delayed),
                    &control,
                )
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 3000,
                    end_ms: 5000,
                    step_ms: 1000,
                },
                &control,
            );
            assert!(report.result.is_ok(), "{child}: {:?}", report.result);
            assert!(report.annotations.is_empty());
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
            complete += 1;
        }
    }
    assert_eq!(complete, 32);
}

#[test]
fn scalar_arithmetic_label_borrows_preserve_parameter_diagnostics_and_failures() {
    fn two(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(2.0),
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for mode in 0..3 {
                for scalar_left in [false, true] {
                    let parameter = if mode == 1 {
                        "scalar(sum(p))"
                    } else {
                        "scalar(min(p))"
                    };
                    let child = if scalar_left {
                        format!("{parameter} * counter_total")
                    } else {
                        format!("counter_total * {parameter}")
                    };
                    let mut provider = mapped_group_provider(page, 2);
                    let mut parameters = mapped_group_provider(page, 1);
                    for (index, row) in parameters.series.iter_mut().enumerate() {
                        row.labels[0].1 = b"p".to_vec();
                        row.source.sample = if index == 0 { two } else { native_range_sample };
                        if mode == 2 {
                            row.source.fail_page = Some(0);
                        }
                    }
                    provider.series.extend(parameters.series);
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(
                            format!("sum by(instance)({child})").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 3000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    if mode == 2 {
                        assert!(matches!(&report.result,
                                Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                                if &**bytes == b"injected page failure"));
                    } else {
                        assert_eq!(report.result.as_ref().unwrap().series.len(), 2);
                        let expected = if mode == 0 {
                            crate::model::annotations::AnnotationKind::HistogramIgnoredInAggregation(
                                TokenKind::MIN,
                            )
                        } else {
                            crate::model::annotations::AnnotationKind::MixedFloatsHistogramsAggregation
                        };
                        let severity = if mode == 0 {
                            crate::model::annotations::Severity::Info
                        } else {
                            crate::model::annotations::Severity::Warning
                        };
                        assert!(
                            report
                                .annotations
                                .iter()
                                .any(|annotation| annotation.kind == expected
                                    && annotation.severity == severity)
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

#[test]
fn float_maps_borrow_complete_labels_after_parameter_evaluation() {
    let mut functions: Vec<String> = [
        "abs",
        "ceil",
        "floor",
        "exp",
        "sqrt",
        "ln",
        "log2",
        "log10",
        "sin",
        "cos",
        "tan",
        "asin",
        "acos",
        "atan",
        "sinh",
        "cosh",
        "tanh",
        "asinh",
        "acosh",
        "atanh",
        "rad",
        "deg",
        "sgn",
        "days_in_month",
        "day_of_month",
        "day_of_week",
        "day_of_year",
        "hour",
        "minute",
        "month",
        "year",
        "round",
    ]
    .iter()
    .map(|name| format!("{name}(counter_total)"))
    .collect();
    functions.extend([
        "round(counter_total,0.5)".to_owned(),
        "clamp(counter_total,0,100)".to_owned(),
        "clamp_min(counter_total,0)".to_owned(),
        "clamp_max(counter_total,100)".to_owned(),
    ]);
    let mut complete = 0;
    for child in functions {
        for delayed in [false, true] {
            let provider = mapped_group_provider(17, 2);
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    format!("sum by(instance)({child})").as_bytes(),
                    options(delayed),
                    &control,
                )
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 3000,
                    end_ms: 5000,
                    step_ms: 1000,
                },
                &control,
            );
            assert!(report.result.is_ok(), "{child}: {:?}", report.result);
            assert!(report.annotations.is_empty());
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
            complete += 1;
        }
    }
    assert_eq!(complete, 72);
}

#[test]
fn float_map_label_borrows_preserve_filtering_native_and_parameter_diagnostics() {
    fn stale_last(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(if index == 4 {
                f64::from_bits(0x7ff0000000000002)
            } else {
                (index + 1) as f64
            }),
        }
    }
    fn zero(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(0.0),
        }
    }
    fn mixed(index: usize) -> crate::testing::samples::Sample {
        if index == 3 {
            native_range_sample(index)
        } else {
            let mut point = zero(index);
            point.value = crate::testing::samples::SampleValue::Float((index + 1) as f64);
            point
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for mode in 0..6 {
                let child = match mode {
                    0 | 1 => "clamp(counter_total,0,(time()-4)^2-.5)",
                    2 => "ceil(counter_total)",
                    3 => "clamp_min(counter_total,scalar(min(p)))",
                    4 => "clamp_min(counter_total,scalar(sum(p)))",
                    _ => "round(counter_total,scalar(min(p)))",
                };
                let mut provider = mapped_group_provider(page, 2);
                if mode == 1 {
                    for row in provider.series.iter_mut().step_by(2) {
                        row.source.sample = stale_last;
                    }
                } else if mode == 2 {
                    for row in provider.series.iter_mut().step_by(2) {
                        row.source.sample = mixed;
                    }
                } else if mode >= 3 {
                    let mut parameters = mapped_group_provider(page, 1);
                    for (index, row) in parameters.series.iter_mut().enumerate() {
                        row.labels[0].1 = b"p".to_vec();
                        row.source.sample = if index == 0 {
                            zero
                        } else {
                            native_range_sample
                        };
                        if mode == 5 {
                            row.source.fail_page = Some(0);
                        }
                    }
                    provider.series.extend(parameters.series);
                }
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("sum by(instance)({child})").as_bytes(),
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 3000,
                        end_ms: 5000,
                        step_ms: 1000,
                    },
                    &control,
                );
                if mode == 5 {
                    assert!(matches!(&report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                            if &**bytes == b"injected page failure"));
                } else {
                    let result = report.result.as_ref().unwrap();
                    assert_eq!(result.series.len(), 2);
                    if mode <= 1 {
                        for row in &result.series {
                            let points: Vec<_> = row
                                .points
                                .iter()
                                .map(|p| (p.time_ms, float_bits(p)))
                                .collect();
                            assert_eq!(
                                points,
                                vec![
                                    (3000, 1.0f64.to_bits()),
                                    (5000, if mode == 1 { 0.5f64 } else { 1.0f64 }.to_bits())
                                ]
                            );
                        }
                    }
                    if mode == 2 {
                        for (index, row) in result.series.iter().enumerate() {
                            let expected = if index == 0 {
                                [6.0f64, 4.0, 10.0]
                            } else {
                                [9.0f64, 8.0, 15.0]
                            };
                            let actual: Vec<_> = row.points.iter().map(float_bits).collect();
                            assert_eq!(actual, expected.map(f64::to_bits));
                        }
                    }
                    if mode >= 3 {
                        let expected = if mode == 3 {
                            crate::model::annotations::AnnotationKind::HistogramIgnoredInAggregation(
                                TokenKind::MIN,
                            )
                        } else {
                            crate::model::annotations::AnnotationKind::MixedFloatsHistogramsAggregation
                        };
                        let severity = if mode == 3 {
                            crate::model::annotations::Severity::Info
                        } else {
                            crate::model::annotations::Severity::Warning
                        };
                        assert!(
                            report
                                .annotations
                                .iter()
                                .any(|annotation| annotation.kind == expected
                                    && annotation.severity == severity)
                        );
                    } else {
                        assert!(report.annotations.is_empty());
                    }
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn selector_group_labels_borrow_only_direct_float_inputs() {
    let mut queries = 0;
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for (groups, multi) in [1, 4]
                .into_iter()
                .flat_map(|groups| [false, true].map(|multi| (groups, multi)))
            {
                for operator in [
                    "sum", "avg", "count", "min", "max", "group", "stdvar", "stddev",
                ] {
                    for child in [
                        "counter_total",
                        "abs(counter_total)",
                        "count_over_time(counter_total[3s])",
                        "rate(counter_total[3s])",
                        "increase(counter_total[3s])",
                        "delta(counter_total[3s])",
                        "irate(counter_total[3s])",
                        "idelta(counter_total[3s])",
                    ] {
                        for instant in [false, true] {
                            let mut provider = mapped_group_provider(page, groups);
                            if multi {
                                for row in &mut provider.series {
                                    row.labels.extend([
                                        (b"region".to_vec(), b"r".to_vec()),
                                        (b"zone".to_vec(), b"z".to_vec()),
                                    ]);
                                }
                            }
                            let engine = Engine::default();
                            let control = Control::default();
                            let grouping = if multi {
                                "instance,region,zone"
                            } else {
                                "instance"
                            };
                            let expression = format!("{operator} by({grouping})({child})");
                            let query = engine
                                .compile(expression.as_bytes(), options(delayed), &control)
                                .unwrap();
                            let request = if instant {
                                QueryRequest::Instant { time_ms: 3000 }
                            } else {
                                QueryRequest::Range {
                                    start_ms: 3000,
                                    end_ms: 5000,
                                    step_ms: 1000,
                                }
                            };
                            let report = query.collect_reported(&provider, request, &control);
                            let result = report.result.as_ref().unwrap();
                            assert!(report.annotations.is_empty());
                            assert_eq!(result.series.len(), groups);
                            let mut seen = vec![false; groups];
                            for row in result.series.iter() {
                                assert_eq!(row.labels.0.len(), if multi { 3 } else { 1 });
                                if multi {
                                    assert_eq!(&*row.labels.0[1].name, b"region");
                                    assert_eq!(&*row.labels.0[1].value, b"r");
                                    assert_eq!(&*row.labels.0[2].name, b"zone");
                                    assert_eq!(&*row.labels.0[2].value, b"z");
                                }
                                let group: usize = std::str::from_utf8(&row.labels.0[0].value[1..])
                                    .unwrap()
                                    .parse()
                                    .unwrap();
                                assert!(group < groups && !seen[group]);
                                seen[group] = true;
                                assert_eq!(&*row.labels.0[0].name, b"instance");
                                assert_eq!(
                                    &*row.labels.0[0].value,
                                    format!("g{group:04}").as_bytes()
                                );
                                assert_eq!(row.points.len(), if instant { 1 } else { 3 });
                                for (tick, point) in row.points.iter().enumerate() {
                                    let time = (tick + 3) as f64;
                                    let value = if child.starts_with("count_over_time") {
                                        3.0
                                    } else {
                                        (if child.starts_with("rate")
                                            || child.starts_with("irate")
                                            || child.starts_with("idelta")
                                        {
                                            1.0
                                        } else if child.starts_with("increase")
                                            || child.starts_with("delta")
                                        {
                                            3.0
                                        } else {
                                            time
                                        }) * if group.is_multiple_of(2) { 1.0 } else { 2.0 }
                                    };
                                    let expected: f64 = match operator {
                                        "sum" => 2.0 * value,
                                        "count" => 2.0,
                                        "group" => 1.0,
                                        "stdvar" | "stddev" => 0.0,
                                        _ => value,
                                    };
                                    assert_eq!(point.time_ms, (tick as i64 + 3) * 1000);
                                    assert_eq!(
                                        float_bits(point),
                                        expected.to_bits(),
                                        "{expression}"
                                    );
                                }
                            }
                            assert!(seen.into_iter().all(|present| present));
                            assert_eq!(
                                report.observations.memory[MemoryKind::Workspace as usize].current,
                                0
                            );
                            provider.assert_closed();
                            drop((report, query));
                            engine.accounting.snapshot().assert_memory_released();
                            queries += 1;
                        }
                    }
                }
            }
        }
    }
    assert_eq!(queries, 3072);
    println!("Complete direct/mapped/Rate-family/Count selector queries: {queries}");
}

#[test]
fn count_over_time_group_sums_native_and_mixed_inputs() {
    fn sample<const KIND: u8>(index: usize) -> crate::testing::samples::Sample {
        let mut value = if KIND == 1 || KIND >= 2 && index.is_multiple_of(2) {
            native_range_sample(index)
        } else {
            second_value(index)
        };
        value.time_ms = index as i64 * 1000;
        if KIND == 3 && index == 2 {
            value.value =
                crate::testing::samples::SampleValue::Float(f64::from_bits(0x7ff0000000000002));
        }
        value
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for kind in 0..5 {
                let mut provider = mapped_group_provider(page, 1);
                for row in &mut provider.series {
                    row.source.sample = match kind {
                        1 => sample::<1>,
                        2 => sample::<2>,
                        3 => sample::<3>,
                        _ => sample::<0>,
                    };
                }
                if kind == 4 {
                    provider.series[0].source.fail_page = Some(0);
                }
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(
                        b"sum by(instance)(count_over_time(counter_total[3s]))",
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 3000,
                        end_ms: 4000,
                        step_ms: 1000,
                    },
                    &control,
                );
                if kind == 4 {
                    assert!(matches!(&report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                        if &**bytes == b"injected page failure"));
                } else {
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(result.series.len(), 1);
                    let row = &result.series[0];
                    assert_eq!(row.labels.0.len(), 1);
                    assert_eq!(&*row.labels.0[0].name, b"instance");
                    assert_eq!(&*row.labels.0[0].value, b"g0000");
                    assert_eq!(row.points.len(), 2);
                    for (point, time) in row.points.iter().zip([3000, 4000]) {
                        assert_eq!(point.time_ms, time);
                        assert_eq!(
                            float_bits(point),
                            if kind == 3 { 4.0_f64 } else { 6.0_f64 }.to_bits()
                        );
                    }
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn selector_sums_keep_multi_key_without_and_nameless_group_labels() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for (source, full) in [
                ("sum by(instance,member)(counter_total)", true),
                ("sum without(member)(counter_total)", false),
            ] {
                let provider = mapped_group_provider(page, 2);
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 3000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), if full { 4 } else { 2 });
                let mut actual = Vec::new();
                for row in &*result.series {
                    assert_eq!(row.labels.0.len(), if full { 2 } else { 1 });
                    assert_eq!(&*row.labels.0[0].name, b"instance");
                    if full {
                        assert_eq!(&*row.labels.0[1].name, b"member");
                    }
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 3000);
                    actual.push((
                        row.labels
                            .0
                            .iter()
                            .map(|label| label.value.to_vec())
                            .collect::<Vec<_>>(),
                        float_bits(&row.points[0]),
                    ));
                }
                let mut expected = Vec::new();
                for group in 0..2 {
                    for member in 0..if full { 2 } else { 1 } {
                        let mut labels = vec![format!("g{group:04}").into_bytes()];
                        if full {
                            labels.push(member.to_string().into_bytes());
                        }
                        let value: f64 =
                            (if group == 0 { 3.0 } else { 6.0 }) * if full { 1.0 } else { 2.0 };
                        expected.push((labels, value.to_bits()));
                    }
                }
                actual.sort();
                expected.sort();
                assert_eq!(actual, expected);
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
            let mut provider = FixtureProvider::new(3, page, 1);
            provider.series[0].labels = vec![(b"job".to_vec(), b"worker".to_vec())];
            provider.series[0].source.sample = second_value;
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    br#"sum by(job)({job="worker"})"#,
                    options(delayed),
                    &control,
                )
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Instant { time_ms: 3000 },
                &control,
            );
            let result = report.result.as_ref().unwrap();
            assert!(report.annotations.is_empty());
            assert_eq!(result.series.len(), 1);
            let row = &result.series[0];
            assert_eq!(row.labels.0.len(), 1);
            assert_eq!(&*row.labels.0[0].name, b"job");
            assert_eq!(&*row.labels.0[0].value, b"worker");
            assert_eq!(row.points.len(), 1);
            assert_eq!(row.points[0].time_ms, 3000);
            assert_eq!(float_bits(&row.points[0]), 2.0_f64.to_bits());
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn selector_group_labels_keep_mixed_inputs_and_complete_annotations() {
    use crate::model::annotations::{AnnotationKind, Severity};
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for native_first in [false, true] {
                for (operator, child) in [
                    "sum", "avg", "count", "group", "min", "max", "stdvar", "stddev",
                ]
                .into_iter()
                .flat_map(|operator| {
                    [
                        "counter_total",
                        "rate(counter_total[3s])",
                        "increase(counter_total[3s])",
                    ]
                    .map(|child| (operator, child))
                }) {
                    let mut provider = FixtureProvider::new(3, page, 2);
                    provider.series[usize::from(!native_first)].source.sample = native_range_sample;
                    provider.series[usize::from(native_first)].source.sample = second_value;
                    let engine = Engine::default();
                    let control = Control::default();
                    let source = format!("{operator} by(job)({child})");
                    let query = engine
                        .compile(source.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 3000 },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    let mixed = matches!(operator, "sum" | "avg");
                    let ignored = matches!(operator, "min" | "max" | "stdvar" | "stddev");
                    assert_eq!(result.series.len(), usize::from(!mixed));
                    assert_eq!(report.annotations.len(), usize::from(mixed || ignored));
                    if let Some(annotation) = report.annotations.iter().next() {
                        let expected = if mixed {
                            assert_eq!(
                                annotation.kind,
                                AnnotationKind::MixedFloatsHistogramsAggregation
                            );
                            assert_eq!(annotation.severity, Severity::Warning);
                            "PromQL warning: encountered a mix of histograms and floats for aggregation".to_owned()
                        } else {
                            assert!(matches!(
                                annotation.kind,
                                AnnotationKind::HistogramIgnoredInAggregation(_)
                            ));
                            assert_eq!(annotation.severity, Severity::Info);
                            format!("PromQL info: ignored histogram in {operator} aggregation")
                        };
                        assert_eq!(annotation.raw_message, expected.as_bytes());
                        let span = annotation.span.unwrap();
                        let start = source.find(child).unwrap();
                        assert_eq!((span.start, span.end), (start, start + child.len()));
                        assert_eq!(
                            annotation.message,
                            format!("{expected} (1:{})", start + 1).as_bytes()
                        );
                        assert_eq!(annotation.occurrences, 1);
                    }
                    if !mixed {
                        let row = &result.series[0];
                        assert_eq!(row.labels.0.len(), 1);
                        assert_eq!(&*row.labels.0[0].name, b"job");
                        assert_eq!(&*row.labels.0[0].value, b"worker");
                        assert_eq!(row.points.len(), 1);
                        assert_eq!(row.points[0].time_ms, 3000);
                        let value: f64 = match operator {
                            "count" => 2.0,
                            "group" => 1.0,
                            "stdvar" | "stddev" => 0.0,
                            _ => {
                                if child == "counter_total" {
                                    2.0
                                } else {
                                    0.0
                                }
                            }
                        };
                        assert_eq!(float_bits(&row.points[0]), value.to_bits());
                    }
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn selector_group_labels_preserve_typed_rate_endpoints_and_native_diagnostics() {
    use crate::model::annotations::AnnotationKind;
    let mut cases = 0;
    for function in ["delta", "irate", "idelta"] {
        for state in 0..7 {
            let expected: Option<f64> = match (function, state) {
                (_, 4..=6) | ("delta", 3) => None,
                ("delta", 0) => Some(16.875),
                ("delta", 1) => Some(-6.75),
                ("delta", 2) => Some(1.125),
                ("irate", 0 | 3) => Some(3.0),
                ("irate", 1) => Some(1.0),
                ("irate", 2) => Some(1.5),
                ("idelta", 0 | 3) => Some(6.0),
                ("idelta", 1) => Some(2.0),
                ("idelta", 2) => Some(-8.0),
                _ => unreachable!(),
            };
            for operator in ["sum", "count"] {
                for delayed in [false, true] {
                    for page in [1, 17, 1024] {
                        let mut provider = mapped_group_provider(page, 1);
                        for row in &mut provider.series {
                            row.labels[0].1 = b"m".to_vec();
                            row.source.count = 4;
                            row.source.sample = match state {
                                1 => typed_rate_family_sample::<1>,
                                2 => typed_rate_family_sample::<2>,
                                3 => typed_rate_family_sample::<3>,
                                4 => typed_rate_family_sample::<4>,
                                5 => typed_rate_family_sample::<5>,
                                _ => typed_rate_family_sample::<0>,
                            };
                        }
                        if state == 6 {
                            provider.series[0].source.fail_page = Some(0);
                        }
                        let engine = Engine::default();
                        let control = Control::default();
                        let source = format!("{operator} by(instance)({function}(m[4500ms]))");
                        let query = engine
                            .compile(source.as_bytes(), options(delayed), &control)
                            .unwrap();
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Range {
                                start_ms: 4500,
                                end_ms: 4501,
                                step_ms: 1,
                            },
                            &control,
                        );
                        if state == 6 {
                            assert!(matches!(&report.result,
                                Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                                if &**bytes == b"injected page failure"));
                        } else {
                            let result = report.result.as_ref().unwrap();
                            let mixed = state == 4 || (function == "delta" && state == 3);
                            let gauge_warning = state == 5 && function != "irate";
                            assert_eq!(
                                report.annotations.len(),
                                usize::from(mixed) + usize::from(gauge_warning)
                            );
                            assert_eq!(
                                report
                                    .annotations
                                    .iter()
                                    .any(|a| a.kind == AnnotationKind::MixedFloatsHistograms),
                                mixed
                            );
                            assert_eq!(
                                report
                                    .annotations
                                    .iter()
                                    .any(|a| a.kind == AnnotationKind::NativeHistogramNotGauge),
                                gauge_warning
                            );
                            if gauge_warning {
                                let warning = report.annotations.iter().next().unwrap();
                                assert_eq!(warning.raw_message, b"PromQL warning: this native histogram metric is not a gauge: \"m\"");
                            }
                            assert_eq!(
                                result.series.len(),
                                usize::from(expected.is_some() || state == 5)
                            );
                            if let Some(row) = result.series.first() {
                                assert_eq!(row.labels.0.len(), 1);
                                assert_eq!(&*row.labels.0[0].name, b"instance");
                                assert_eq!(&*row.labels.0[0].value, b"g0000");
                                assert_eq!(row.points.len(), 2);
                                for (point, time) in row.points.iter().zip([4500, 4501]) {
                                    assert_eq!(point.time_ms, time);
                                    if operator == "count" {
                                        assert_eq!(float_bits(point), 2.0_f64.to_bits());
                                    } else if let Some(value) = expected {
                                        assert_eq!(float_bits(point), (value * 2.0).to_bits());
                                    } else {
                                        let OwnedValue::Histogram(value) = &point.value else {
                                            panic!("native sum")
                                        };
                                        let sum: f64 = match function {
                                            "delta" => 6.75,
                                            "irate" => 1.0,
                                            _ => 2.0,
                                        };
                                        assert_eq!(value.as_ref().sum.to_bits(), sum.to_bits());
                                        assert_eq!(
                                            value.as_ref().count.to_bits(),
                                            0.0_f64.to_bits()
                                        );
                                    }
                                }
                            }
                        }
                        provider.assert_closed();
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                        cases += 1;
                    }
                }
            }
        }
    }
    assert_eq!(cases, 252);
}

#[test]
fn selector_group_labels_keep_rate_operation_and_metadata_fallbacks() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for expression in [
                "sum by(instance)(rate(counter_total[3s] anchored))",
                "sum by(instance)(rate(counter_total[3s] smoothed))",
                "sum by(instance)(rate(counter_total[3s:1s]))",
                "sum by(instance)(abs(rate(counter_total[3s])))",
                "sum by(instance,member)(rate(counter_total[3s]))",
                "sum without(member)(rate(counter_total[3s]))",
                "sum by(__name__)(rate(counter_total[3s]))",
                "sum by(__name__,instance)(rate(counter_total[3s]))",
                "sum by(instance,__type__)(rate(counter_total[3s]))",
                "sum by(instance,__unit__)(increase(counter_total[3s]))",
                "sum by(instance,__name__)(count_over_time(counter_total[3s]))",
                "sum by(__type__,instance)(count_over_time(counter_total[3s]))",
                "sum by(instance,__unit__)(count_over_time(counter_total[3s]))",
                "sum by(__type__)(rate(counter_total[3s]))",
                "sum by(__unit__)(increase(counter_total[3s]))",
                "sum by(instance,member)(count_over_time(counter_total[3s]))",
                "sum without(member)(count_over_time(counter_total[3s]))",
                "sum by(__name__)(count_over_time(counter_total[3s]))",
                "sum by(__type__)(count_over_time(counter_total[3s]))",
                "sum by(__unit__)(count_over_time(counter_total[3s]))",
            ] {
                let provider = mapped_group_provider(page, 1);
                let engine = Engine::default();
                let control = Control::default();
                let mut settings = options(delayed);
                settings.parser.extended_range_selectors = true;
                let query = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 3000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(!result.series.is_empty(), "{expression}");
                assert!(report.annotations.is_empty(), "{expression}");
                for row in result.series.iter() {
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 3000);
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn mapped_groups_check_complete_results_before_linear_label_visits() {
    let mut observations = Vec::new();
    for delayed in [false, true] {
        for page in [1, 17] {
            for groups in [1, 4, 16, 64] {
                let provider = mapped_group_provider(page, groups);
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(
                        b"(sum by(instance)(rate(counter_total[3s]))) > 1",
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let (report, reads) =
                    crate::testing::test_storage::observe_label_reads(&control, None, || {
                        query.collect_reported(
                            &provider,
                            QueryRequest::Range {
                                start_ms: 3000,
                                end_ms: 5000,
                                step_ms: 1000,
                            },
                            &control,
                        )
                    });
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), groups);
                for (group, row) in result.series.iter().enumerate() {
                    assert_eq!(row.labels.0.len(), 1);
                    assert_eq!(&*row.labels.0[0].name, b"instance");
                    assert_eq!(&*row.labels.0[0].value, format!("g{group:04}").as_bytes());
                    assert_eq!(row.points.len(), 3);
                    for (tick, point) in row.points.iter().enumerate() {
                        assert_eq!(point.time_ms, (tick as i64 + 3) * 1000);
                        assert_eq!(
                            float_bits(point),
                            if group % 2 == 0 { 2.0_f64 } else { 4.0_f64 }.to_bits()
                        );
                    }
                }
                assert_eq!(report.observations.output_samples, (3 * groups) as u64);
                assert_eq!(
                    report.observations.memory[MemoryKind::Workspace as usize].current,
                    0
                );
                provider.assert_closed();
                observations.push((delayed, page, groups, reads));
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
    println!("complete mapped-group outcomes; label reads: {observations:?}");
    // All complete outcomes and ownership checks precede the scaling assertion.
    for (delayed, page, groups, reads) in observations {
        assert!(
            reads <= 200 * groups * 2,
            "unrelated group label replay: delayed={delayed} page={page} groups={groups} reads={reads}"
        );
    }
}

#[test]
fn mapped_groups_keep_cold_selected_next_clock_and_output_failures() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for expression in [
                "histogram_sum(sum by(instance)(counter_total))",
                "histogram_count(sum by(instance)(counter_total))",
                "histogram_avg(sum by(instance)(counter_total))",
                "histogram_stdvar(sum by(instance)(counter_total))",
                "histogram_stddev(sum by(instance)(counter_total))",
                "sum by(instance)(counter_total) > 0",
                "label_join(sum by(instance)(counter_total),\"row\",\"/\",\"instance\")",
                "label_replace(sum by(instance)(counter_total),\"row\",\"$1\",\"instance\",\"(.*)\")",
            ] {
                let engine = Engine::default();
                let compiled = engine
                    .compile(expression.as_bytes(), options(delayed), &Control::default())
                    .unwrap();
                let provider = || {
                    if expression.starts_with("histogram_std") {
                        native_variance_group_provider(page, 4)
                    } else if expression.starts_with("histogram_") {
                        native_mapped_group_provider(page, 4)
                    } else {
                        mapped_group_provider(page, 4)
                    }
                };
                let healthy = provider();
                let request = QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 2000,
                    step_ms: 1000,
                };
                let (answer, _) = compiled
                    .collect(&healthy, request, &Control::default())
                    .unwrap();
                assert_eq!(answer.series.len(), 4);
                let mut groups = Vec::new();
                for series in &answer.series {
                    let labels = if expression.starts_with("label_") {
                        2
                    } else {
                        1
                    };
                    assert_eq!(series.labels.0.len(), labels);
                    assert_eq!(&*series.labels.0[0].name, b"instance");
                    if labels == 2 {
                        assert_eq!(&*series.labels.0[1].name, b"row");
                        assert_eq!(series.labels.0[1].value, series.labels.0[0].value);
                    }
                    let group = std::str::from_utf8(&series.labels.0[0].value).unwrap()[1..]
                        .parse::<usize>()
                        .unwrap();
                    groups.push(group);
                    assert_eq!(series.points.len(), 2);
                    for (i, p) in series.points.iter().enumerate() {
                        let t = (i + 1) as f64;
                        let expected = if expression.starts_with("histogram_") {
                            native_group_field_expected(
                                expression.split('(').next().unwrap(),
                                false,
                                group,
                                t,
                            )
                        } else {
                            (if group % 2 == 0 { 2.0 } else { 4.0 }) * t
                        };
                        assert_eq!(p.time_ms, (i + 1) as i64 * 1000);
                        assert_eq!(float_bits(p), expected.to_bits());
                    }
                }
                groups.sort_unstable();
                assert_eq!(groups, [0, 1, 2, 3]);
                drop(answer);
                healthy.assert_closed();
                let mut failing = provider();
                failing.series[7].source.fail_page = Some(0);
                let report = compiled.collect_reported(&failing, request, &Control::default());
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                );
                failing.assert_closed();
                drop(report);
                for cancel in [false, true] {
                    let input = provider();
                    let control = Control::default();
                    let mut sink = RecordingSink {
                        fail_after: (!cancel).then_some(1),
                        cancel: cancel.then(|| control.cancellation.clone()),
                        ..RecordingSink::default()
                    };
                    let report = compiled.execute_reported(
                        &input,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 2000,
                            step_ms: 1000,
                        },
                        &control,
                        &mut sink,
                    );
                    if cancel {
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                                Interrupted::Cancelled
                            )))
                        ));
                    } else {
                        assert!(
                            matches!(&report.result, Err(ExecutionError::Sink(bytes)) if &**bytes == b"sink failure")
                        );
                        report.assert_retained_callback_error_memory();
                    }
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    input.assert_closed();
                }
                drop(compiled);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn histogram_group_contributors_keep_cold_and_selected_failures() {
    let provider = |page| {
        let mut input = FixtureProvider::new(1, page, 8);
        for (index, series) in input.series.iter_mut().enumerate() {
            series.labels = vec![
                (b"__name__".to_vec(), b"counter_total".to_vec()),
                (b"instance".to_vec(), (index / 4).to_string().into_bytes()),
                (
                    b"le".to_vec(),
                    if index % 4 < 2 {
                        b"1".as_slice()
                    } else {
                        b"+Inf".as_slice()
                    }
                    .to_vec(),
                ),
                (b"member".to_vec(), (index % 2).to_string().into_bytes()),
            ];
            series.source.counters = Default::default();
        }
        input
    };
    let child = "sum by(instance,le)(counter_total)";
    for (expression, outputs) in [
        (format!("histogram_quantile(.5,{child})"), 2),
        (format!("histogram_fraction(.25,.75,{child})"), 2),
        (format!("histogram_quantiles({child},\"q\",.25,.75)"), 4),
    ] {
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                let engine = Engine::default();
                let control = Control::default();
                let mut settings = EngineOptions {
                    delayed_name_removal: delayed,
                    ..EngineOptions::default()
                };
                settings.parser.experimental_functions = true;
                let compiled = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let healthy = provider(page);
                let request = QueryRequest::Instant { time_ms: 1000 };
                let (answer, _) = compiled.collect(&healthy, request, &control).unwrap();
                assert_eq!(answer.series.len(), outputs);
                for series in &answer.series {
                    let expected = series
                        .labels
                        .0
                        .iter()
                        .find(|label| &*label.name == b"q")
                        .map_or(0.5, |label| {
                            std::str::from_utf8(&label.value)
                                .unwrap()
                                .parse::<f64>()
                                .unwrap()
                        });
                    assert_eq!(series.points.len(), 1);
                    assert_eq!(series.points[0].time_ms, 1000);
                    assert_eq!(float_bits(&series.points[0]), expected.to_bits());
                }
                drop(answer);
                healthy.assert_closed();
                let mut failing = provider(page);
                failing.series[7].source.fail_page = Some(0);
                let report = compiled.collect_reported(&failing, request, &control);
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                );
                failing.assert_closed();
                drop(report);
                for cancel in [false, true] {
                    let input = provider(page);
                    let execution = Control::default();
                    let mut sink = RecordingSink {
                        fail_after: (!cancel).then_some(1),
                        cancel: cancel.then(|| execution.cancellation.clone()),
                        ..RecordingSink::default()
                    };
                    let report = compiled.execute_reported(
                        &input,
                        QueryRequest::Instant { time_ms: 1000 },
                        &execution,
                        &mut sink,
                    );
                    if cancel {
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                                Interrupted::Cancelled
                            )))
                        ));
                    } else {
                        assert!(
                            matches!(&report.result, Err(ExecutionError::Sink(bytes)) if &**bytes == b"sink failure")
                        );
                        report.assert_retained_callback_error_memory();
                    }
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    input.assert_closed();
                }
                drop(compiled);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn histogram_call_argument_failure_aborts_and_releases_owners() {
    for source in [
        "histogram_quantile(0.5,sum_over_time(counter_total[1000000s]))",
        "histogram_fraction(0.25,0.75,sum_over_time(counter_total[1000000s]))",
        "histogram_quantiles(sum_over_time(counter_total[1000000s]),\"q\",0.25,0.75)",
    ] {
        let mut provider = FixtureProvider::new(100, 17, 2);
        for (index, series) in provider.series.iter_mut().enumerate() {
            series.labels[1].1 = b"same".to_vec();
            series.labels.push((
                b"le".to_vec(),
                if index == 0 {
                    b"1".to_vec()
                } else {
                    b"+Inf".to_vec()
                },
            ));
        }
        provider.series[1].source.fail_page = Some(1);
        let engine = Engine::default();
        let control = Control::default();
        let mut settings = EngineOptions::default();
        settings.parser.experimental_functions = true;
        let query = engine
            .compile(source.as_bytes(), settings, &control)
            .unwrap();
        let mut sink = RecordingSink::default();
        let error = query
            .execute(
                &provider,
                QueryRequest::Instant { time_ms: 100_000 },
                &control,
                &mut sink,
            )
            .unwrap_err();
        assert!(matches!(
            error,
            ExecutionError::Evaluation(EvaluationError::Storage(_))
        ));
        assert!(sink.begun && sink.aborted && !sink.committed);
        provider.assert_closed();
        drop(error);
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn histogram_call_cancellation_during_count_replay_releases_every_owner() {
    use crate::storage::Interrupted;
    for source in [
        "histogram_quantile(0.5,counter_total)",
        "histogram_fraction(0.25,0.75,counter_total)",
        "histogram_quantiles(counter_total,\"q\",0.25,0.75)",
    ] {
        let mut provider = FixtureProvider::new(1, 1, 2);
        for (index, series) in provider.series.iter_mut().enumerate() {
            series.labels[1].1 = b"same".to_vec();
            series.labels.push((
                b"le".to_vec(),
                if index == 0 {
                    b"1".to_vec()
                } else {
                    b"+Inf".to_vec()
                },
            ));
        }
        let engine = Engine::default();
        let control = Control::default();
        let mut settings = EngineOptions::default();
        settings.parser.experimental_functions = true;
        let query = engine
            .compile(source.as_bytes(), settings, &control)
            .unwrap();
        let mut sink = RecordingSink::default();
        let account = engine.accounting.query();
        let complete = query.execute_reported_in(
            &provider,
            QueryRequest::Instant { time_ms: 1000 },
            &control,
            &mut sink,
            &account,
        );
        let total = complete.observations.work;
        complete.result.unwrap();
        drop(account);
        // A cancellation at every work unit of the query: after the member reads, the landings fall
        // in the count requests.
        let mut begun = 0;
        for remaining in 1..total {
            let control = Control::default();
            let account = engine.accounting.query();
            let mut sink = RecordingSink::default();
            let (outcome, _) =
                crate::testing::test_storage::interrupt_after_units(&control, remaining, || {
                    query.execute_reported_in(
                        &provider,
                        QueryRequest::Instant { time_ms: 1000 },
                        &control,
                        &mut sink,
                        &account,
                    )
                });
            assert!(
                matches!(
                    outcome.result,
                    Err(ExecutionError::Evaluation(
                        EvaluationError::Interrupted(Interrupted::Cancelled)
                            | EvaluationError::Storage(StorageError::Interrupted(
                                Interrupted::Cancelled
                            ))
                    ))
                ),
                "{source}: landing {remaining} of {total}"
            );
            assert!(
                sink.aborted && !sink.committed,
                "{source}: landing {remaining}"
            );
            begun += usize::from(sink.begun);
            provider.assert_closed();
            drop(outcome);
            account.snapshot().assert_memory_released();
        }
        assert!(begun > 0, "{source}");
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn plural_quantiles_keep_duplicate_occurrences_until_the_source_cleanup_phase() {
    let call = "histogram_quantiles(counter_total,\"q\",0.25,0.75,0.25,0.75)";
    for delayed in [false, true] {
        for parent in ["", "sum by(q)", "topk(1,"] {
            let source = match parent {
                "" => call.to_owned(),
                "sum by(q)" => format!("{parent}({call})"),
                _ => format!("{parent}{call})"),
            };
            let mut provider = FixtureProvider::new(2, 1, 2);
            for (index, series) in provider.series.iter_mut().enumerate() {
                series.labels[1].1 = b"same".to_vec();
                series.labels.push((
                    b"le".to_vec(),
                    if index == 0 {
                        b"1".to_vec()
                    } else {
                        b"+Inf".to_vec()
                    },
                ));
            }
            let engine = Engine::default();
            let account = engine.accounting.clone();
            let control = Control::default();
            let mut settings = options(delayed);
            settings.parser.experimental_functions = true;
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            drop(engine);
            let outcome =
                query.collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control);
            if !delayed || parent.is_empty() {
                assert!(
                    is_duplicate(&outcome.unwrap_err()),
                    "{source} delayed {delayed}"
                );
            } else {
                let (result, _) = outcome.unwrap();
                let expected: &[f64] = if parent == "sum by(q)" {
                    &[0.5, 1.5]
                } else {
                    &[0.75]
                };
                assert_eq!(result.series.len(), expected.len(), "{source}");
                for (series, value) in result.series.iter().zip(expected) {
                    assert_eq!(float_bits(&series.points[0]), value.to_bits(), "{source}");
                }
                drop(result);
            }
            provider.assert_closed();
            drop(query);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn empty_plural_destination_errors_only_when_reserved_removal_visits_it() {
    let call = "histogram_quantiles(counter_total,\"\",0.25,0.75)";
    for delayed in [false, true] {
        for (source, removes_names, expected) in [
            (call.to_owned(), delayed, vec![0.25_f64, 0.75]),
            (format!("sum({call})"), false, vec![1.0]),
            (format!("sum(-({call}))"), !delayed, vec![-1.0]),
            (format!("sum(abs({call}))"), !delayed, vec![1.0]),
        ] {
            let mut provider = FixtureProvider::new(2, 1, 2);
            for (index, series) in provider.series.iter_mut().enumerate() {
                series.labels[1].1 = b"same".to_vec();
                series.labels.push((
                    b"le".to_vec(),
                    if index == 0 {
                        b"1".to_vec()
                    } else {
                        b"+Inf".to_vec()
                    },
                ));
            }
            let engine = Engine::default();
            let control = Control::default();
            let mut settings = options(delayed);
            settings.parser.experimental_functions = true;
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            let outcome =
                query.collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control);
            if removes_names {
                let error = outcome.unwrap_err();
                let ExecutionError::Evaluation(EvaluationError::WrappedRuntime(message)) = &error
                else {
                    panic!("unexpected empty-name failure: {error:?}");
                };
                assert_eq!(
                    &**message,
                    b"unexpected error: runtime error: index out of range [0] with length 0"
                );
                drop(error);
            } else {
                let (result, _) = outcome.unwrap();
                assert_eq!(result.series.len(), expected.len(), "{source}");
                for (series, value) in result.series.iter().zip(expected) {
                    assert_eq!(float_bits(&series.points[0]), value.to_bits(), "{source}");
                }
                if source == call {
                    assert!(
                        result
                            .series
                            .iter()
                            .all(|series| series.labels.0[0].name.is_empty())
                    );
                }
                drop(result);
            }
            provider.assert_closed();
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn subquery_count_keeps_fixed_float_and_native_children_in_one_slot() {
    fn native(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram {
                count: 1.0,
                zero_count: 1.0,
                sum: 1.0,
                ..crate::histogram::FloatHistogram::default()
            },
        );
        sample
    }
    for page_size in [1, 17, 1024] {
        for histogram in [false, true] {
            let mut peaks = vec![];
            for count in [1024, 100_000] {
                let engine = Engine::default();
                let mut provider = FixtureProvider::new(1, page_size, 1);
                if histogram {
                    provider.series[0].source.sample = native;
                }
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("count_over_time((counter_total @1)[{count}s:1s])").as_bytes(),
                        EngineOptions::default(),
                        &control,
                    )
                    .unwrap();
                let (result, observed) = query
                    .collect(
                        &provider,
                        QueryRequest::Instant {
                            time_ms: count as i64 * 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(result.series.len(), 1);
                assert_eq!(
                    float_bits(&result.series[0].points[0]),
                    (count as f64).to_bits()
                );
                peaks.push(observed.memory[MemoryKind::Workspace as usize].peak);
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    1
                );
                assert_eq!(
                    observed.memory[MemoryKind::ProviderHeld as usize].current,
                    0
                );
                provider.assert_closed();
                drop((result, query));
                engine.accounting.snapshot().assert_memory_released();
            }
            // The fixed input participates once per inner second. The count
            // owns only one current producer value and a tally for the one output.
            assert_eq!(peaks[0], peaks[1]);
            assert!(peaks[0] >= crate::eval::series::TYPED_SLOT_BYTES);
        }
    }
}

#[test]
fn subquery_keeps_one_computed_ring_and_bounded_raw_history() {
    for body in ["counter_total", "(counter_total*1)"] {
        let mut peaks = vec![];
        for count in [1024, 100_000] {
            let engine = Engine::default();
            let provider = FixtureProvider::new(count, 1, 1);
            let control = Control::default();
            let query = engine
                .compile(
                    format!("count_over_time({body}[{count}s:1s])").as_bytes(),
                    EngineOptions {
                        lookback_ms: 1,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let (result, observed) = query
                .collect(
                    &provider,
                    QueryRequest::Instant {
                        time_ms: count as i64 * 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(
                float_bits(&result.series[0].points[0]),
                (count as f64).to_bits()
            );
            assert!(observed.samples_fetched >= count as u64);
            assert!(observed.samples_fetched <= 8 * count as u64 + 16);
            assert!(observed.work <= 5000 * count as u64);
            assert_eq!(
                observed.samples_fetched,
                provider.series[0]
                    .source
                    .counters
                    .samples_returned
                    .load(Ordering::Relaxed) as u64
            );
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .peak
                    .load(Ordering::Relaxed),
                1
            );
            assert_eq!(
                observed.memory[MemoryKind::ProviderHeld as usize].current,
                0
            );
            peaks.push((
                observed.memory[MemoryKind::Workspace as usize].peak,
                observed.memory[MemoryKind::ProviderHeld as usize].peak,
            ));
            provider.assert_closed();
            drop((result, query));
            engine.accounting.snapshot().assert_memory_released();
        }
        // There is one live producer value and one output tally throughout.
        // Longer history neither widens the computed ring nor pins extra pages.
        assert_eq!(peaks[0], peaks[1]);
    }
}

#[test]
fn subquery_first_productive_tick_limits_remaining_ring_slots() {
    fn last(_: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(0);
        sample.time_ms = 1_024_000;
        sample
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = last;
    let mut peaks = Vec::new();
    for width in [1, 1024] {
        let query = engine
            .compile(
                format!("count_over_time(counter_total[{width}s:1s])").as_bytes(),
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let (answer, observed) = query
            .collect(
                &provider,
                QueryRequest::Instant { time_ms: 1_024_000 },
                &control,
            )
            .unwrap();
        assert_eq!(answer.series.len(), 1);
        assert_eq!(float_bits(&answer.series[0].points[0]), 1.0f64.to_bits());
        peaks.push(observed.memory[MemoryKind::Workspace as usize].peak);
        drop((answer, query));
        engine.accounting.snapshot().assert_memory_released();
    }
    // Both grids have exactly one possible tick from first production to the end.
    assert_eq!(peaks[0], peaks[1]);
    provider.assert_closed();
}

#[test]
fn direct_subquery_streams_growing_history_without_retaining_output() {
    for body in ["vector(1)", "counter_total", "(counter_total*1)"] {
        let mut peaks = vec![];
        for count in [1024, 100_000] {
            let engine = Engine::default();
            let provider = FixtureProvider::new(if body == "vector(1)" { 1 } else { count }, 1, 1);
            let control = Control::default();
            let query = engine
                .compile(
                    format!("{body}[{count}s:1s]").as_bytes(),
                    EngineOptions::default(),
                    &control,
                )
                .unwrap();
            let mut sink = RecordingSink::default();
            let report = query.execute_reported(
                &provider,
                QueryRequest::Instant {
                    time_ms: count as i64 * 1000,
                },
                &control,
                &mut sink,
            );
            report.result.as_ref().unwrap();
            assert_eq!(sink.chunks, count);
            assert!(sink.begun && sink.committed && !sink.aborted);
            assert_eq!(report.observations.output_samples, count as u64);
            assert!(report.observations.samples_fetched <= 4 * count as u64 + 16);
            assert!(report.observations.work <= 5000 * count as u64);
            assert_eq!(
                report.observations.memory[MemoryKind::Result as usize].peak,
                0
            );
            peaks.push(report.observations.memory[MemoryKind::Workspace as usize].peak);
            provider.assert_closed();
            drop((report, query, sink));
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(peaks[0], peaks[1]);
    }
}

#[test]
fn direct_subquery_keeps_one_raw_page_as_series_cardinality_grows() {
    for body in ["counter_total", "(counter_total*1)"] {
        for page_size in [1, 17, 1024] {
            for metrics in [2, 257] {
                let engine = Engine::default();
                let mut provider = FixtureProvider::new(64, page_size, metrics);
                let counters =
                    std::sync::Arc::new(crate::testing::test_storage::CursorCounts::default());
                for series in &mut provider.series {
                    series.source.counters = counters.clone();
                }
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("{body}[64s:1s]").as_bytes(),
                        EngineOptions::default(),
                        &control,
                    )
                    .unwrap();
                let mut sink = RecordingSink::default();
                let report = query.execute_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 64000 },
                    &control,
                    &mut sink,
                );
                report.result.as_ref().unwrap();
                assert_eq!(sink.chunks, metrics * 64);
                // The inner selector visits every member on the same clock.
                assert_eq!(counters.peak.load(Ordering::Relaxed), metrics);
                assert_eq!(counters.active.load(Ordering::Relaxed), 0);
                assert_eq!(
                    report.observations.samples_fetched,
                    counters.samples_returned.load(Ordering::Relaxed) as u64
                );
                // Each member's cursor holds its own state and pins at most one page of page_size
                // Samples; the floats own no bucket arrays.
                let memory = &report.observations.memory;
                assert_eq!(
                    memory[MemoryKind::ProviderHeld as usize].peak,
                    (metrics * size_of::<crate::testing::test_storage::GeneratedVector<'static>>())
                        as u64,
                );
                // The reader samples the provider's resources after `release(t + 1)`. A one-sample page is
                // trimmed by that release; a larger one still holds later samples and stays pinned.
                let pinned = if page_size == 1 { 0 } else { page_size };
                assert_eq!(
                    memory[MemoryKind::SharedCacheReference as usize].peak,
                    (metrics * pinned * size_of::<crate::testing::samples::Sample>()) as u64,
                );
                provider.assert_closed();
                drop((report, query, sink));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn direct_subquery_aborts_provisional_output_on_failure_cancellation_and_panic() {
    for body in ["vector(1)", "counter_total", "(counter_total*1)"] {
        for phase in 0..3 {
            let engine = Engine::default();
            let provider = FixtureProvider::new(if body == "vector(1)" { 1 } else { 100 }, 1, 1);
            let control = Control::default();
            let query = engine
                .compile(
                    format!("{body}[100s:1s]").as_bytes(),
                    EngineOptions::default(),
                    &control,
                )
                .unwrap();
            let mut sink = RecordingSink {
                fail_after: (phase == 0).then_some(2),
                cancel: (phase == 1).then(|| control.cancellation.clone()),
                panic_after: (phase == 2).then_some(2),
                ..RecordingSink::default()
            };
            let report = query.execute_reported(
                &provider,
                QueryRequest::Instant { time_ms: 100000 },
                &control,
                &mut sink,
            );
            match (&report.result, phase) {
                (Err(ExecutionError::Sink(bytes)), 0) => assert_eq!(&**bytes, b"sink failure"),
                (
                    Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                        crate::storage::Interrupted::Cancelled,
                    ))),
                    1,
                ) => (),
                (Err(ExecutionError::Internal), 2) => (),
                _ => panic!("derived output failure phase: {:?}", report.result),
            }
            assert_eq!(sink.chunks, 2);
            assert!(sink.begun && sink.aborted && !sink.committed);
            assert_eq!(
                report.observations.output_samples,
                if phase == 1 { 2 } else { 1 }
            );
            provider.assert_closed();
            report.assert_retained_callback_error_memory();
            drop((report, query, sink));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn derived_changes_and_resets_report_reached_ties_after_child_acquisition() {
    fn native(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram::default(),
        );
        sample
    }
    for page_size in [1, 17, 1024] {
        for function in ["changes", "resets"] {
            for failure in [false, true] {
                let engine = Engine::default();
                let mut provider = FixtureProvider::new(4, page_size, 2);
                for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
                    series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
                }
                provider.series[1].source.sample = native;
                if failure {
                    provider.series[1].source.fail_page = Some(0);
                }
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("{function}((-{{__name__=~\"a|b\"}})[4s:1s])").as_bytes(),
                        EngineOptions::default(),
                        &control,
                    )
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 4000 },
                    &control,
                );
                if failure {
                    let Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Provider(bytes),
                    ))) = &report.result
                    else {
                        panic!("child acquisition precedes derived helper");
                    };
                    assert_eq!(&**bytes, b"injected page failure");
                } else {
                    let Err(ExecutionError::Evaluation(EvaluationError::Invalid(message))) =
                        &report.result
                    else {
                        panic!("reached source nonadvancing merge");
                    };
                    assert_eq!(
                        *message,
                        if function == "changes" {
                            "changes() cannot advance past equal float and histogram timestamps"
                        } else {
                            "resets() cannot advance past equal float and histogram timestamps"
                        }
                    );
                }
                assert_eq!(report.observations.output_samples, 0);
                provider.assert_closed();
                report.assert_retained_callback_error_memory();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn count_range_history_length_does_not_grow_retained_raw_memory() {
    for page_size in [1, 17, 1024] {
        let mut peaks = vec![];
        for count in [1024, 100_000] {
            let engine = Engine::default();
            let provider = FixtureProvider::new(count, page_size, 1);
            let control = Control::default();
            let query = engine
                .compile(
                    format!("count_over_time(counter_total[{count}s])").as_bytes(),
                    EngineOptions::default(),
                    &control,
                )
                .unwrap();
            let (result, observations) = query
                .collect(
                    &provider,
                    QueryRequest::Instant {
                        time_ms: count as i64 * 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(
                float_bits(&result.series[0].points[0]),
                (count as f64).to_bits()
            );
            // Replay the primed point only: the provider returns what the reader fetches.
            assert_eq!(observations.samples_fetched, count as u64 + 1);
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .samples_returned
                    .load(Ordering::Relaxed),
                count + 1
            );
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .peak
                    .load(Ordering::Relaxed),
                1
            );
            peaks.push(observations.memory[MemoryKind::Workspace as usize].peak);
            provider.assert_closed();
            drop(query);
            drop(result);
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(peaks[0], peaks[1]);
    }
}
#[test]
fn rate_diagnostics_merge_logical_positions_and_windows_without_replay_counts() {
    use crate::model::annotations::AnnotationKind;
    fn overlap(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.start_time_ms = [100, 500, 1500, 2500][index];
        sample
    }
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(2, page_size, 1);
        provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
        provider.series[0].source.sample = diagnostic_sample;
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            let query = engine
                .compile(
                    b"sum(rate(m[2s])) + scalar(sum(rate(m[2s])))",
                    options(delayed),
                    &control,
                )
                .unwrap();
            let (result, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
                .unwrap();
            assert_eq!(float_bits(&result.series[0].points[0]), 1.0f64.to_bits());
            assert_eq!(result.annotations.len(), 1);
            let info = result.annotations.iter().next().unwrap();
            assert_eq!(info.kind, AnnotationKind::PossibleNonCounter);
            assert_eq!(info.span.expect("generated source position").start, 35);
            assert!(info.message.ends_with(b"\"m\" (1:36)"));
        }
        provider.series[0].source.sample = overlap;
        provider.series[0].source.count = 4;
        for delayed in [false, true] {
            for expression in [&b"sum(rate(m[4s]))"[..], &b"delta(m[4s])"[..]] {
                let query = engine
                    .compile(expression, options(delayed), &control)
                    .unwrap();
                let (result, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 2000,
                            end_ms: 4000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                let is_rate = expression[0] == b's';
                assert_eq!(
                    result.series[0]
                        .points
                        .iter()
                        .map(float_bits)
                        .collect::<Vec<_>>(),
                    if is_rate {
                        vec![0.25f64.to_bits(), 0.5f64.to_bits(), 0.75f64.to_bits()]
                    } else {
                        vec![1.5f64.to_bits(), 2.5f64.to_bits(), 4.0f64.to_bits()]
                    }
                );
                if is_rate {
                    assert_eq!(result.annotations.len(), if delayed { 2 } else { 1 });
                    if delayed {
                        let warning = result
                            .annotations
                            .iter()
                            .find(|entry| entry.kind == AnnotationKind::StartTimeOverlap)
                            .unwrap();
                        assert_eq!(warning.occurrences, 3);
                        assert!(warning.message.ends_with(b"\"m\" (3 occurrences) (1:10)"));
                    }
                } else {
                    assert!(result.annotations.is_empty());
                }
            }
        }
        provider.assert_closed();
    }
}

#[test]
fn fixed_range_calls_emit_one_logical_overlap_and_every_output_step() {
    fn overlap(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.start_time_ms = [100, 500, 1500, 2500][index];
        sample
    }
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(4, page_size, 1);
        provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
        provider.series[0].source.sample = overlap;
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            for expression in [
                &b"sum(rate(m[4s] @ 4))"[..],
                &b"sum(rate(m[4s] @ end()))"[..],
                &b"rate(m[4s] @ 4)"[..],
                &b"sum(rate(((m[4s] @ 4))))"[..],
                &b"sum(rate(((m[4s] @ end()))))"[..],
                &b"rate(((m[4s] @ 4)))"[..],
            ] {
                let query = engine
                    .compile(expression, options(delayed), &control)
                    .unwrap();
                let (result, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 2000,
                            end_ms: 4000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(
                    result.series[0]
                        .points
                        .iter()
                        .map(float_bits)
                        .collect::<Vec<_>>(),
                    vec![0.75f64.to_bits(); 3]
                );
                assert_eq!(result.annotations.len(), if delayed { 2 } else { 1 });
                if delayed {
                    let warning = result
                        .annotations
                        .iter()
                        .find(|entry| {
                            entry.kind
                                == crate::model::annotations::AnnotationKind::StartTimeOverlap
                        })
                        .unwrap();
                    assert_eq!(warning.occurrences, 1);
                    assert!(
                        !warning
                            .message
                            .windows(11)
                            .any(|bytes| bytes == b"occurrences")
                    );
                    let position = expression
                        .windows(2)
                        .position(|bytes| bytes == b"m[")
                        .unwrap();
                    assert_eq!(
                        warning.span.expect("generated source position").start,
                        position
                    );
                    assert!(
                        warning
                            .message
                            .ends_with(format!("(1:{})", position + 1).as_bytes())
                    );
                }
            }
        }
        provider.assert_closed();
    }
}

#[test]
fn resets_observes_enabled_start_timestamps_without_changing_changes() {
    fn sample(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.start_time_ms = [100, 1500][index];
        sample.value = crate::testing::samples::SampleValue::Float(5.0);
        sample
    }
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(2, page_size, 1);
        provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
        provider.series[0].source.sample = sample;
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            for expression in [&b"resets(m[2s])"[..], &b"changes(m[2s])"[..]] {
                let query = engine
                    .compile(expression, options(delayed), &control)
                    .unwrap();
                let (result, _) = query
                    .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
                    .unwrap();
                assert_eq!(
                    float_bits(&result.series[0].points[0]),
                    if delayed && expression[0] == b'r' {
                        1.0f64.to_bits()
                    } else {
                        0.0f64.to_bits()
                    }
                );
                assert!(result.annotations.is_empty());
            }
        }
        provider.assert_closed();
    }
}

#[test]
fn scalar_requires_one_float_and_ignores_histograms_in_either_encounter_order() {
    fn histogram(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram {
                count: 1.0,
                sum: 1.0,
                ..crate::histogram::FloatHistogram::default()
            },
        );
        sample
    }
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(1, page_size, 3);
        provider.series[0].labels = vec![
            (b"__name__".to_vec(), b"metric".to_vec()),
            (b"l".to_vec(), b"x".to_vec()),
            (b"type".to_vec(), b"float".to_vec()),
        ];
        provider.series[1].labels = vec![
            (b"__name__".to_vec(), b"metric".to_vec()),
            (b"l".to_vec(), b"y".to_vec()),
            (b"type".to_vec(), b"float".to_vec()),
        ];
        provider.series[1].source.sample = second_value;
        provider.series[2].labels = vec![
            (b"__name__".to_vec(), b"metric".to_vec()),
            (b"l".to_vec(), b"x".to_vec()),
            (b"type".to_vec(), b"histogram".to_vec()),
        ];
        provider.series[2].source.sample = histogram;
        let engine = Engine::default();
        let control = Control::default();
        for reverse in [false, true] {
            if reverse {
                provider.series.swap(0, 2);
            }
            for delayed in [false, true] {
                for (expression, expected) in [
                    (&b"scalar({l=\"x\"})"[..], Some(1.0)),
                    (&b"scalar({type=\"histogram\"})"[..], None),
                    (&b"scalar(metric)"[..], None),
                ] {
                    let query = engine
                        .compile(expression, options(delayed), &control)
                        .unwrap();
                    let request = QueryRequest::Instant { time_ms: 1000 };
                    for report in [
                        query.collect_reported(&provider, request, &control),
                        query.collect_reported(&provider, request, &control),
                    ] {
                        let result = report.result.unwrap();
                        let value = result.scalar.unwrap().1;
                        if let Some(expected) = expected {
                            assert_eq!(value, expected);
                        } else {
                            assert!(value.is_nan());
                        }
                        assert!(result.annotations.is_empty());
                    }
                }
            }
        }
        provider.assert_closed();
    }
}

#[test]
fn scalar_and_vector_binary_ranges_have_stable_rows() {
    let provider = FixtureProvider::new(1, 1, 1);
    let engine = Engine::default();
    let control = Control::default();
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 4000,
        step_ms: 1000,
    };
    for expression in [&b"time() / 2 >= bool 1"[..], &b"1 / -0"[..]] {
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let (result, _) = query.collect(&provider, request, &control).unwrap();
        assert_eq!(result.series.len(), 1);
        assert!(result.series[0].labels.0.is_empty());
        assert_eq!(
            result.series[0]
                .points
                .iter()
                .map(float_bits)
                .collect::<Vec<_>>(),
            if expression[0] == b't' {
                vec![
                    0.0f64.to_bits(),
                    1.0f64.to_bits(),
                    1.0f64.to_bits(),
                    1.0f64.to_bits(),
                ]
            } else {
                vec![f64::NEG_INFINITY.to_bits(); 4]
            }
        );
    }
    for expression in [&b"counter_total * 1"[..], &b"scalar(counter_total * 1)"[..]] {
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let (result, _) = query.collect(&provider, request, &control).unwrap();
        assert_eq!(result.series.len(), 1);
        assert_eq!(result.series[0].points.len(), 4);
    }
    provider.assert_closed();
}

#[test]
fn mapped_range_order_is_deterministic_but_instant_and_fixed_order_are_preserved() {
    fn positive_zero(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.value = crate::testing::samples::SampleValue::Float(0.0);
        sample
    }
    fn negative_zero(index: usize) -> crate::testing::samples::Sample {
        let mut sample = positive_zero(index);
        sample.value = crate::testing::samples::SampleValue::Float(-0.0);
        sample
    }
    fn native_positive(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native_range_sample(index);
        let crate::testing::samples::SampleValue::FloatHistogram(histogram) = &mut sample.value
        else {
            unreachable!()
        };
        histogram.sum = 0.0;
        sample
    }
    fn native_negative(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native_positive(index);
        let crate::testing::samples::SampleValue::FloatHistogram(histogram) = &mut sample.value
        else {
            unreachable!()
        };
        histogram.sum = -0.0;
        sample
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for native in [false, true] {
                let mut provider = FixtureProvider::new(1, page, 2);
                provider.series[0].labels[1].1 = b"b".to_vec();
                provider.series[1].labels[1].1 = b"a".to_vec();
                provider.series[0].source.sample = if native {
                    native_positive
                } else {
                    positive_zero
                };
                provider.series[1].source.sample = if native {
                    native_negative
                } else {
                    negative_zero
                };
                let engine = Engine::default();
                let control = Control::default();
                let mapped = if native {
                    "histogram_sum(counter_total)"
                } else {
                    "counter_total * 1"
                };
                let fixed = if native {
                    "histogram_sum(counter_total @ 1)"
                } else {
                    "counter_total @ 1 * 1"
                };
                for (expression, request, expected) in [
                    (
                        format!("1 / min({mapped}) > bool 0"),
                        QueryRequest::Instant { time_ms: 1000 },
                        1.0f64,
                    ),
                    (
                        format!("1 / min({mapped}) > bool 0"),
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        // The two-entry range map takes Go rotation zero (DESIGN 9).
                        // b's +0 is inserted first and min keeps the first equal value.
                        1.0,
                    ),
                    (
                        format!("1 / min({fixed}) > bool 0"),
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        1.0,
                    ),
                ] {
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let (result, _) = query.collect(&provider, request, &control).unwrap();
                    assert_eq!(result.series.len(), 1, "{expression}");
                    assert!(
                        result.series[0]
                            .points
                            .iter()
                            .all(|point| float_bits(point) == expected.to_bits()),
                        "{expression}"
                    );
                    provider.assert_closed();
                    drop(query);
                    drop(result);
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn mapped_ranges_merge_disjoint_projected_aliases_at_the_source_boundary() {
    fn early(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native_range_sample(index);
        let crate::testing::samples::SampleValue::FloatHistogram(histogram) = &mut sample.value
        else {
            unreachable!()
        };
        histogram.sum = if index == 0 {
            4.0
        } else {
            f64::from_bits(crate::model::value::STALE_NAN_BITS)
        };
        sample
    }
    fn late(_: usize) -> crate::testing::samples::Sample {
        let mut sample = early(0);
        sample.time_ms = 3000;
        sample
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for distinct_units in [false, true] {
                let mut provider = FixtureProvider::new(2, page, 2);
                for (index, series) in provider.series.iter_mut().enumerate() {
                    series.labels = vec![
                        (
                            b"__name__".to_vec(),
                            if index == 0 { b"a" } else { b"b" }.to_vec(),
                        ),
                        (b"__type__".to_vec(), b"histogram".to_vec()),
                        (
                            b"__unit__".to_vec(),
                            if index == 1 && distinct_units {
                                &b"bytes"[..]
                            } else {
                                b"seconds"
                            }
                            .to_vec(),
                        ),
                        (b"job".to_vec(), b"x".to_vec()),
                    ];
                }
                provider.series[0].source.sample = early;
                provider.series[1].source.sample = late;
                provider.series[1].source.count = 1;
                let engine = Engine::default();
                let control = Control::default();
                // Pinned Go rangeEval and unary cleanup merge aliases only at their owners.
                for (expression, negative) in [
                    (&b"histogram_sum({job=\"x\"})"[..], false),
                    (&b"-(histogram_sum({job=\"x\"}))"[..], true),
                ] {
                    let query = engine
                        .compile(expression, options(delayed), &control)
                        .unwrap();
                    let (result, _) = query
                        .collect(
                            &provider,
                            QueryRequest::Range {
                                start_ms: 1500,
                                end_ms: 3500,
                                step_ms: 1000,
                            },
                            &control,
                        )
                        .unwrap();
                    let separate = distinct_units && !negative && !delayed;
                    assert_eq!(result.series.len(), if separate { 2 } else { 1 });
                    let mut times = result
                        .series
                        .iter()
                        .flat_map(|row| row.points.iter().map(|point| point.time_ms))
                        .collect::<Vec<_>>();
                    times.sort_unstable();
                    assert_eq!(times, [1500, 3500]);
                    let expected = if negative { -4.0f64 } else { 4.0 };
                    assert!(result.series.iter().all(|row| {
                        row.points
                            .iter()
                            .all(|point| float_bits(point) == expected.to_bits())
                    }));
                    provider.assert_closed();
                    drop(query);
                    drop(result);
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn delayed_cleanup_failure_keeps_owned_infos_while_ordinary_evaluation_failure_discards_them() {
    let mut provider = FixtureProvider::new(2, 1, 2);
    for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
        series.labels = vec![
            (b"__name__".to_vec(), name.to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
        series.source.sample = diagnostic_sample;
    }
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        let query = engine
            .compile(b"rate({__name__=~\"a|b\"}[2s])", options(delayed), &control)
            .unwrap();
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 2000 }, &control);
        assert!(is_duplicate(report.result.as_ref().unwrap_err()));
        assert_eq!(report.annotations.len(), if delayed { 2 } else { 0 });
        for info in report.annotations.iter() {
            assert!(info.message.ends_with(b"(1:6)"));
        }
        provider.assert_closed();
        drop(query);
        if delayed {
            assert!(engine.accounting.snapshot().memory[MemoryKind::Result as usize].current > 0);
        }
        drop(report);
        assert_eq!(
            engine.accounting.snapshot().memory[MemoryKind::Result as usize].current,
            0
        );
    }
}
#[test]
fn range_function_duplicate_detection_includes_disjoint_timelines() {
    let mut provider = FixtureProvider::new(2, 1, 2);
    for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
        series.labels = vec![
            (b"__name__".to_vec(), name.to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
    }
    provider.series[0].source.sample = early_rate;
    provider.series[1].source.sample = late_rate;
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        let query = engine
            .compile(
                b"sum(rate({__name__=~\"a|b\"}[1s]))",
                options(delayed),
                &control,
            )
            .unwrap();
        let report = query.collect_reported(
            &provider,
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 2000,
                step_ms: 1000,
            },
            &control,
        );
        if !delayed {
            assert!(is_duplicate(&report.result.unwrap_err()));
            assert!(report.annotations.is_empty());
        } else {
            let result = report.result.unwrap();
            assert_eq!(report.annotations.len(), 2);
            for (entry, name) in report.annotations.iter().zip([b"a", b"b"]) {
                assert_eq!(
                    entry.kind,
                    crate::model::annotations::AnnotationKind::PossibleNonCounter
                );
                assert!(entry.message.ends_with(if name == b"a" {
                    &b"\"a\" (1:10)"[..]
                } else {
                    &b"\"b\" (1:10)"[..]
                }));
            }
            assert_eq!(result.series.len(), 1);
            assert_eq!(
                result.series[0]
                    .points
                    .iter()
                    .map(float_bits)
                    .collect::<Vec<_>>(),
                vec![1.125f64.to_bits(); 2]
            );
        }
    }
    provider.assert_closed();
}
#[test]
fn left_child_finishes_before_a_right_scalar_is_read() {
    fn panic_sample(_: usize) -> crate::testing::samples::Sample {
        panic!("right child must not be read");
    }
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[0].source.fail_page = Some(0);
    provider.series[1].labels = vec![(b"__name__".to_vec(), b"other_total".to_vec())];
    provider.series[1].source.sample = panic_sample;
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(
            b"counter_total + scalar(other_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    assert!(matches!(
        query.collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control),
        Err(ExecutionError::Evaluation(EvaluationError::Storage(
            StorageError::Provider(_)
        )))
    ));
    provider.assert_closed();
}
#[test]
fn zero_lookback_uses_the_source_default_and_fractional_rate_keeps_threshold_bits() {
    fn fractional(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000 + index as i64 * 100,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(index as f64),
        }
    }
    let mut provider = FixtureProvider::new(1, 1, 1);
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(
            b"counter_total",
            EngineOptions {
                lookback_ms: 0,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    assert_eq!(
        query
            .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .unwrap()
            .0
            .series
            .len(),
        1
    );
    provider.series[0].labels = vec![(b"__name__".to_vec(), b"m_total".to_vec())];
    provider.series[0].source.count = 2;
    provider.series[0].source.sample = fractional;
    for delayed in [false, true] {
        let query = engine
            .compile(
                b"rate(m_total[1118ms]) > 1.0554561717352413",
                options(delayed),
                &control,
            )
            .unwrap();
        let (result, _) = query
            .collect(&provider, QueryRequest::Instant { time_ms: 1118 }, &control)
            .unwrap();
        assert_eq!(result.series.len(), 1);
        assert_eq!(float_bits(&result.series[0].points[0]), 0x3ff0e32602bf6d74);
    }
    provider.assert_closed();
}
#[test]
fn a_panic_after_provisional_chunks_aborts_and_releases_the_context() {
    let engine = Engine::default();
    let provider = FixtureProvider::new(10, 1, 1);
    let control = Control::default();
    let query = engine
        .compile(b"counter_total", EngineOptions::default(), &control)
        .unwrap();
    let mut sink = RecordingSink {
        panic_after: Some(2),
        ..RecordingSink::default()
    };
    assert!(matches!(
        query.execute(
            &provider,
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 10000,
                step_ms: 1000
            },
            &control,
            &mut sink
        ),
        Err(ExecutionError::Internal)
    ));
    assert_eq!(sink.chunks, 2);
    assert!(sink.aborted && !sink.committed);
    provider.assert_closed();
    assert_eq!(engine.accounting.snapshot().active_executions, 0);
    assert!(
        query
            .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .is_ok()
    );
    provider.assert_closed();
}

#[test]
fn source_group_hash_delimiters_can_merge_distinct_byte_labelsets() {
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[0].labels = vec![
        (b"__name__".to_vec(), b"m".to_vec()),
        (b"a".to_vec(), b"b\xffc\xffd".to_vec()),
        (b"id".to_vec(), b"one".to_vec()),
    ];
    provider.series[1].labels = vec![
        (b"__name__".to_vec(), b"m".to_vec()),
        (b"a".to_vec(), b"b".to_vec()),
        (b"c".to_vec(), b"d".to_vec()),
        (b"id".to_vec(), b"two".to_vec()),
    ];
    provider.series[1].source.sample = second_value;
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        // Both selected keys encode as a FF b FF c FF d FF. The first
        // member supplies the published labels and the two floats add to 3.
        for expression in [
            "sum by(a,c)(m)",
            "sum without(id)(m)",
            "sum by(a,c)(abs(m))",
            "sum without(id)(abs(m))",
        ] {
            let query = engine
                .compile(expression.as_bytes(), options(delayed), &control)
                .unwrap();
            let (result, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(float_bits(&result.series[0].points[0]), 3.0f64.to_bits());
            assert_eq!(result.series[0].labels.0.len(), 1);
            assert_eq!(&*result.series[0].labels.0[0].value, b"b\xffc\xffd");
        }
    }
    provider.assert_closed();
}
#[test]
fn a_group_first_productive_later_still_precedes_a_first_step_group() {
    fn late(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(0.0),
        }
    }
    fn negative(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(-0.0),
        }
    }
    fn positive(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(0.0),
        }
    }
    let mut provider = FixtureProvider::new(1, 1, 3);
    for (series, (group, id, sample)) in provider.series.iter_mut().zip([
        (
            b"a",
            b"A",
            late as fn(usize) -> crate::testing::samples::Sample,
        ),
        (b"b", b"B", negative),
        (b"a", b"C", positive),
    ]) {
        series.labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (b"group".to_vec(), group.to_vec()),
            (b"id".to_vec(), id.to_vec()),
        ];
        series.source.sample = sample;
    }
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        let query = engine
            .compile(b"min(min by(group)(m))", options(delayed), &control)
            .unwrap();
        let (result, _) = query
            .collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 0,
                    end_ms: 1000,
                    step_ms: 1000,
                },
                &control,
            )
            .unwrap();
        assert_eq!(result.series.len(), 1);
        assert_eq!(
            result.series[0]
                .points
                .iter()
                .map(float_bits)
                .collect::<Vec<_>>(),
            vec![0, 0]
        );
    }
    provider.assert_closed();
}

#[test]
fn delayed_cleanup_merges_disjoint_output_chunks_into_one_series() {
    let mut provider = FixtureProvider::new(2, 1, 2);
    for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
        series.labels = vec![
            (b"__name__".to_vec(), name.to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
    }
    provider.series[0].source.sample = early_rate;
    provider.series[1].source.sample = late_rate;
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(b"rate({__name__=~\"a|b\"}[1s])", options(true), &control)
        .unwrap();
    let (result, _) = query
        .collect(
            &provider,
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 2000,
                step_ms: 1000,
            },
            &control,
        )
        .unwrap();
    assert_eq!(result.series.len(), 1);
    assert_eq!(
        result.series[0]
            .points
            .iter()
            .map(|point| (point.time_ms, float_bits(point)))
            .collect::<Vec<_>>(),
        vec![(1000, 1.125f64.to_bits()), (2000, 1.125f64.to_bits())]
    );
    provider.assert_closed();
}
#[test]
fn immutable_dynamic_plan_preserves_original_contexts_during_concurrent_executions() {
    use std::sync::{Arc, Mutex, mpsc};
    struct GatedProvider {
        provider: FixtureProvider,
        entered: mpsc::SyncSender<()>,
        resume: Mutex<mpsc::Receiver<()>>,
        opens: std::sync::atomic::AtomicUsize,
    }
    impl Provider for GatedProvider {
        type Query<'a> = crate::testing::test_storage::FixtureQuery<'a>;
        fn open(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Query<'_>, StorageError> {
            if self.opens.fetch_add(1, Ordering::Relaxed) == 0 {
                self.entered.send(()).unwrap();
                self.resume
                    .lock()
                    .unwrap()
                    .recv_timeout(std::time::Duration::from_secs(5))
                    .unwrap();
            }
            self.provider.open(bounds, control)
        }
    }
    let (entered_tx, entered_rx) = mpsc::sync_channel(1);
    let (resume_tx, resume_rx) = mpsc::sync_channel(1);
    let provider = Arc::new(GatedProvider {
        provider: FixtureProvider::new(10, 1, 2),
        entered: entered_tx,
        resume: Mutex::new(resume_rx),
        opens: std::sync::atomic::AtomicUsize::new(0),
    });
    let engine = Engine::default();
    let control = Control::default();
    let query = Arc::new(
        engine
            .compile(b"sum(count_over_time(counter_total[step()+1s])) + start() + end() + range() + step()", EngineOptions {
                parser: ParserOptions { experimental_functions: true, ..ParserOptions::default() },
                ..EngineOptions::default()
            }, &control)
            .unwrap(),
    );
    let other_query = query.clone();
    let other_provider = provider.clone();
    let first = std::thread::spawn(move || {
        other_query.collect(
            &*other_provider,
            QueryRequest::Instant { time_ms: 1000 },
            &Control::default(),
        )
    });
    entered_rx
        .recv_timeout(std::time::Duration::from_secs(5))
        .unwrap();
    let second = query.collect(
        &*provider,
        QueryRequest::Range {
            start_ms: 2000,
            end_ms: 5000,
            step_ms: 2000,
        },
        &control,
    );
    resume_tx.send(()).unwrap();
    let first = first.join().unwrap();
    for (result, expected) in [
        (first, vec![4.0_f64.to_bits()]),
        (second, vec![16.0_f64.to_bits(), 18.0_f64.to_bits()]),
    ] {
        let (result, _) = result.unwrap();
        assert_eq!(
            result.series[0]
                .points
                .iter()
                .map(float_bits)
                .collect::<Vec<_>>(),
            expected
        );
    }
    assert_eq!(engine.accounting.snapshot().peak_executions, 2);
    assert_eq!(engine.accounting.snapshot().active_executions, 0);
    provider.provider.assert_closed();
}

#[test]
fn info_reference_cancellation_discards_partial_request_flags() {
    let engine = Engine::default();
    let query = engine
        .compile(
            b"abs(info(m @ 1 or n @ 2))",
            EngineOptions {
                parser: ParserOptions {
                    experimental_functions: true,
                    ..ParserOptions::default()
                },
                ..EngineOptions::default()
            },
            &Control::default(),
        )
        .unwrap();
    let control = Control::default();
    let account = query.execution_accounting();
    let flags = crate::plan::preprocess::evaluation_flags(
        &query.expression,
        MemoryKind::Workspace,
        &control,
        &account,
        None,
        |_| {
            control.cancellation.cancel();
            Ok(false)
        },
    );
    assert!(matches!(flags, Err(Interrupted::Cancelled)));
    assert!(account.snapshot().memory[MemoryKind::Workspace as usize].peak > 0);
    account.snapshot().assert_memory_released();
    drop((account, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn info_duration_errors_precede_request_flags_and_provider_open() {
    let engine = Engine::default();
    let provider = FixtureProvider::new(10, 1, 1);
    let control = Control::default();
    for source in [
        b"info(m offset (1s/(1-1)))".as_slice(),
        b"info(m, {foo=\"bar\"} offset (1s/(1-1)))",
    ] {
        let query = engine
            .compile(
                source,
                EngineOptions {
                    parser: ParserOptions {
                        experimental_functions: true,
                        duration_expressions: true,
                        ..ParserOptions::default()
                    },
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let mut sink = RecordingSink::default();
        let error = query
            .execute(
                &provider,
                QueryRequest::Instant { time_ms: 1000 },
                &control,
                &mut sink,
            )
            .unwrap_err();
        assert!(matches!(
            error,
            ExecutionError::Evaluation(EvaluationError::Preparation(_))
        ));
        assert!(!sink.begun && sink.aborted && !sink.committed);
        assert_eq!(provider.counts.scopes_opened.load(Ordering::Relaxed), 0);
        assert_eq!(
            engine.accounting.snapshot().memory[MemoryKind::Workspace as usize].current,
            0
        );
        drop((error, query));
        engine.accounting.snapshot().assert_memory_released();
    }
    provider.assert_closed();
}

#[test]
fn duration_preparation_errors_precede_storage_and_retain_accounted_messages() {
    let engine = Engine::default();
    let provider = FixtureProvider::new(10, 1, 1);
    let control = Control::default();
    for source in [
        &b"count_over_time(counter_total[1s/(1-1)])"[..],
        &b"counter_total[step()*1:step()*1]"[..],
    ] {
        let query = engine
            .compile(source, EngineOptions::default(), &control)
            .unwrap();
        let mut sink = RecordingSink::default();
        let error = query
            .execute(
                &provider,
                QueryRequest::Instant { time_ms: 4000 },
                &control,
                &mut sink,
            )
            .unwrap_err();
        assert!(matches!(
            &error,
            ExecutionError::Evaluation(EvaluationError::Preparation(_))
        ));
        assert!(!sink.begun);
        assert!(sink.aborted);
        assert!(!sink.committed);
        assert_eq!(provider.counts.scopes_opened.load(Ordering::Relaxed), 0);
        assert_eq!(engine.accounting.snapshot().active_executions, 0);
        assert_eq!(
            engine.accounting.snapshot().memory[MemoryKind::Workspace as usize].current,
            0
        );
        drop(query);
        assert!(engine.accounting.snapshot().memory[MemoryKind::Result as usize].current > 0);
        drop(error);
        engine.accounting.snapshot().assert_memory_released();
    }
    provider.assert_closed();
}

#[test]
fn failed_execution_retains_counters_and_releases_partial_output() {
    let engine = Engine::default();
    let provider = FixtureProvider::new(10, 1, 1);
    let control = Control::default();
    let query = engine
        .compile(b"counter_total", EngineOptions::default(), &control)
        .unwrap();
    let mut sink = RecordingSink {
        fail_after: Some(2),
        ..RecordingSink::default()
    };
    let report = query.execute_reported(
        &provider,
        QueryRequest::Range {
            start_ms: 1000,
            end_ms: 10000,
            step_ms: 1000,
        },
        &control,
        &mut sink,
    );
    assert!(matches!(report.result, Err(ExecutionError::Sink(_))));
    assert_eq!(report.observations.output_samples, 1);
    assert!(report.observations.provider_calls > 0 && report.observations.samples_fetched > 0);
    assert_eq!(
        report.observations.memory[MemoryKind::ProviderHeld as usize].current,
        0
    );
    report.assert_retained_callback_error_memory();
    assert!(sink.aborted);
    provider.assert_closed();
    drop(report);
    let cancelled = Control::default();
    cancelled.cancellation.cancel();
    let report = query.collect_reported(
        &provider,
        QueryRequest::Instant { time_ms: 1000 },
        &cancelled,
    );
    assert!(report.result.is_err());
    assert_eq!(
        report.observations.memory[MemoryKind::Result as usize].current,
        0
    );
    assert_eq!(engine.accounting.snapshot().active_executions, 0);
    drop((report, query, sink, provider));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn native_points_are_copied_into_histograms_that_outlive_the_provider() {
    use crate::histogram::Span;
    use crate::testing::samples::{IntegerHistogram, Sample, SampleValue};
    fn native(index: usize) -> Sample {
        let mut spans = Vec::with_capacity(9);
        spans.push(Span {
            offset: 0,
            length: 2,
        });
        let mut buckets = Vec::with_capacity(7);
        buckets.extend([1, 1]);
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::IntegerHistogram(IntegerHistogram {
                schema: -53,
                count: 3,
                sum: 5.0,
                positive_spans: Some(spans),
                positive_buckets: Some(buckets),
                custom_values: Some([1.0, 3.0].into()),
                ..IntegerHistogram::default()
            }),
        }
    }
    let mut provider = FixtureProvider::new(2, 1, 1);
    provider.series[0].source.sample = native;
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(b"counter_total[2s]", EngineOptions::default(), &control)
        .unwrap();
    let (result, observations) = query
        .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
        .unwrap();
    assert_eq!(
        observations.memory[MemoryKind::ProviderHeld as usize].current,
        0
    );
    provider.assert_closed();
    assert_eq!(result.series.len(), 1);
    assert_eq!(result.series[0].points.len(), 2);
    drop(query);
    drop(provider);
    for point in result.series[0].points.iter() {
        let OwnedValue::Histogram(histogram) = &point.value else {
            panic!("expected histogram")
        };
        let value = histogram.as_ref();
        assert_eq!(value.positive_buckets, Some(&[1.0, 2.0][..]));
        assert_eq!(value.custom_values, Some(&[1.0, 3.0][..]));
    }
    drop(result);
    engine.accounting.snapshot().assert_memory_released();
}
#[test]
fn raw_sample_walk_observes_deadline_mid_walk() {
    // One long walk without per-sample clock reads must still stop at an expired deadline.
    let engine = Engine::default();
    let control = Control {
        deadline: Some(std::time::Instant::now() + std::time::Duration::from_millis(2)),
        ..Control::default()
    };
    let provider = FixtureProvider::new(4_000_000, 1024, 1);
    let query = engine
        .compile(
            b"sum_over_time(counter_total[4000000s])",
            options(false),
            &control,
        )
        .unwrap();
    let report = query.collect_reported(
        &provider,
        QueryRequest::Instant {
            time_ms: 4_000_000_000,
        },
        &control,
    );
    assert!(
        matches!(
            report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                Interrupted::Deadline
            ))) | Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Interrupted(Interrupted::Deadline)
            )))
        ),
        "{:?}",
        report.result.as_ref().err()
    );
    assert!(report.observations.samples_fetched < 4_000_000);
    drop(report);
    provider.assert_closed();
}
#[test]
fn raw_sample_walks_amortize_deadline_clock_reads() {
    // Deadline cadence is owned by the walk stride; per-sample sites check cancellation only.
    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(3600);
    for expression in [
        "counter_total",
        "rate(counter_total[2m])",
        "irate(counter_total[2m])",
        "sum(rate(counter_total[2m]))",
        "increase(counter_total[10m])",
        "deriv(counter_total[10m])",
        "avg_over_time(counter_total[10m])",
        "max_over_time(counter_total[10m])",
        "sum_over_time(counter_total[10m])",
        "last_over_time(counter_total[10m])",
        "changes(counter_total[10m])",
        "resets(counter_total[10m])",
        "stddev_over_time(counter_total[10m])",
        "quantile_over_time(0.5, counter_total[10m])",
        "mad_over_time(counter_total[10m])",
        "predict_linear(counter_total[10m], 60)",
        "present_over_time(counter_total[10m])",
        "absent_over_time(counter_total[10m])",
        "timestamp(counter_total)",
    ] {
        let engine = Engine::default();
        let control = Control {
            deadline: Some(deadline),
            ..Control::default()
        };
        let provider = FixtureProvider::new(20_000, 1024, 3);
        let mut engine_options = options(false);
        engine_options.parser.experimental_functions = true;
        let query = engine
            .compile(expression.as_bytes(), engine_options, &control)
            .unwrap();
        crate::storage::clock_reads::take();
        let report = query.collect_reported(
            &provider,
            QueryRequest::Range {
                start_ms: 900_000,
                end_ms: 19_800_000,
                step_ms: 60_000,
            },
            &control,
        );
        let sites = crate::storage::clock_reads::take();
        assert!(report.result.is_ok(), "{expression}");
        let fetched = report.observations.samples_fetched;
        assert!(
            !sites.is_empty() && fetched > 0,
            "{expression}: no observed clock reads"
        );
        // Per-sample sites made about one clock read per fetched sample before the stride.
        for ((file, line), reads) in &sites {
            assert!(
                reads * 4 <= fetched,
                "{expression}: {file}:{line} read the clock {reads} times for {fetched} samples"
            );
        }
        drop(report);
        provider.assert_closed();
    }
}
const CLOCK_SHAPES: [&str; 10] = [
    "counter_total",
    "sum by (job) (rate(counter_total[2m]))",
    "topk(3, counter_total)",
    "quantile by (job) (0.5, counter_total)",
    "counter_total * on(instance) group_left counter_total",
    "count_values(\"v\", counter_total)",
    "sort_desc(counter_total)",
    "label_replace(counter_total, \"x\", \"$1\", \"instance\", \"(.*)\")",
    "quantile_over_time(0.5, counter_total[10m])",
    "sum(rate(counter_total[2m]))",
];
const CLOCK_RANGE: QueryRequest = QueryRequest::Range {
    start_ms: 900_000,
    end_ms: 1_800_000,
    step_ms: 15_000,
};
fn far_deadline() -> Control {
    Control {
        deadline: Some(std::time::Instant::now() + std::time::Duration::from_secs(3600)),
        ..Control::default()
    }
}
fn deadline_interruption(error: &ExecutionError) -> bool {
    matches!(
        error,
        ExecutionError::Evaluation(EvaluationError::Interrupted(Interrupted::Deadline))
            | ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Interrupted(
                Interrupted::Deadline
            )))
    )
}
/// Every reported figure except wall time.
fn reported_figures(
    report: &ExecutionReport<crate::model::result::CollectedResult>,
) -> (String, String) {
    let result = report.result.as_ref().expect("query succeeds");
    let series: Vec<_> = result
        .series
        .iter()
        .map(|series| {
            let points: Vec<_> = series
                .points
                .iter()
                .map(|point| (point.time_ms, float_bits(point)))
                .collect();
            let labels: Vec<_> = series
                .labels
                .0
                .iter()
                .map(|label| (&label.name[..], &label.value[..]))
                .collect();
            format!("{labels:?} {points:?}")
        })
        .collect();
    let observed = &report.observations;
    let figures = format!(
        "{:?} {:?} {:?} {} {} {} {} {}",
        observed.statistics.samples,
        observed.memory,
        observed.cancellation_references,
        observed.provider_calls,
        observed.samples_fetched,
        observed.work,
        observed.output_samples,
        observed.counter_overflowed,
    );
    (format!("{series:?} {:?}", result.scalar), figures)
}
#[test]
fn deadline_clock_budget_keeps_figures_and_bounds_reads_per_check() {
    use crate::storage::{CLOCK_CHECKS, clock_reads};
    for expression in CLOCK_SHAPES {
        let mut figures = Vec::new();
        for deadline in [false, true] {
            let engine = Engine::default();
            let control = if deadline {
                far_deadline()
            } else {
                Control::default()
            };
            let provider = FixtureProvider::new(2_000, 1024, 40);
            let query = engine
                .compile(expression.as_bytes(), options(false), &control)
                .unwrap();
            clock_reads::take_both();
            let report = query.collect_reported(&provider, CLOCK_RANGE, &control);
            let counts = clock_reads::counts();
            figures.push(reported_figures(&report));
            if deadline {
                // Budgeted checks read the clock once per CLOCK_CHECKS, plus once after each scope entry.
                assert!(
                    counts.budgeted_reads
                        <= counts.budgeted.div_ceil(u64::from(CLOCK_CHECKS)) + counts.scopes,
                    "{expression}: {counts:?}"
                );
                let reads = counts.budgeted_reads + counts.unconditional;
                assert!(
                    counts.full() > 0 && reads * 8 <= counts.full(),
                    "{expression}: {reads} clock reads for {counts:?}"
                );
            } else {
                assert_eq!(counts.full(), 0, "{expression}");
            }
            drop(report);
            drop(query);
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(figures[0], figures[1], "{expression}");
    }
}
#[test]
fn deadline_expiring_in_label_comparisons_is_noticed_within_the_clock_budget() {
    use crate::storage::{CLOCK_CHECKS, clock_reads};
    let expression = b"quantile by (job) (0.5, counter_total)";
    let run = |expire: Option<u64>| {
        let engine = Engine::default();
        let control = far_deadline();
        let provider = FixtureProvider::new(2_000, 1024, 40);
        let query = engine
            .compile(expression, options(false), &control)
            .unwrap();
        clock_reads::take_both();
        if let Some(checks) = expire {
            clock_reads::expire_after(checks);
        }
        let report = query.collect_reported(&provider, CLOCK_RANGE, &control);
        let counts = clock_reads::counts();
        let latency = clock_reads::notice_latency();
        let deadline = report.result.as_ref().err().map(deadline_interruption);
        drop(report);
        drop(query);
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
        (counts, latency, deadline)
    };
    let (complete, _, failed) = run(None);
    assert_eq!(failed, None);
    // Most checks of this shape are per-label comparisons that the budget governs.
    assert!(
        complete.budgeted > 10 * complete.unconditional,
        "{complete:?}"
    );
    let mut longest = 0;
    for eighth in 1..8 {
        let at = complete.full() * eighth / 8;
        let (_, latency, deadline) = run(Some(at));
        assert_eq!(deadline, Some(true), "expiry after {at} checks");
        let latency = latency.unwrap();
        assert!(
            (1..=u64::from(CLOCK_CHECKS)).contains(&latency),
            "expiry after {at} checks noticed after {latency}"
        );
        longest = longest.max(latency);
    }
    // The budget is in effect: some expiry waited for a budgeted read.
    assert!(longest > 1);
}
#[test]
fn deadline_expired_before_a_query_or_between_compile_and_execute_is_noticed_at_once() {
    use crate::storage::clock_reads;
    let engine = Engine::default();
    let provider = FixtureProvider::new(2_000, 1024, 4);
    let expired = Control {
        deadline: Some(std::time::Instant::now()),
        ..Control::default()
    };
    assert!(matches!(
        engine.compile(
            b"quantile by (job) (0.5, counter_total)",
            options(false),
            &expired
        ),
        Err(CompileError::Interrupted(Interrupted::Deadline))
    ));
    let control = far_deadline();
    let query = engine
        .compile(
            b"quantile by (job) (0.5, counter_total)",
            options(false),
            &control,
        )
        .unwrap();
    clock_reads::take_both();
    clock_reads::expire_after(0);
    let report = query.collect_reported(&provider, CLOCK_RANGE, &control);
    assert!(
        report.result.as_ref().is_err_and(deadline_interruption),
        "{:?}",
        report.result.as_ref().err()
    );
    // The entry's first full check read the clock.
    assert_eq!(clock_reads::notice_latency(), Some(1));
    assert_eq!(report.observations.samples_fetched, 0);
    drop(report);
    drop(query);
    provider.assert_closed();
    engine.accounting.snapshot().assert_memory_released();
}
