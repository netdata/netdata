// SPDX-License-Identifier: GPL-3.0-or-later
//! Range arguments in parentheses, which Prometheus evaluates as a matrix.
use super::*;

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
