// SPDX-License-Identifier: GPL-3.0-or-later
//! Sample totals and annotations of queries that fail, are cancelled or publish in parts.
use super::*;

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
        // The two lookups read the points that they select once. Each completed request tick
        // counts both again.
        assert_eq!(samples.samples_read, 2);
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

/// Runs `(query, start, end, step, total queryable samples, samples read)` over twelve samples a
/// series, one a second. The figures are those of the pinned Prometheus oracle on the same series.
fn assert_sample_figures(lookback_ms: i64, cases: &[(&str, i64, i64, i64, u64, u64)]) {
    let engine = Engine::default();
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    options.parser.experimental_functions = true;
    options.lookback_ms = lookback_ms;
    for &(source, start_ms, end_ms, step_ms, total, read) in cases {
        let query = engine
            .compile(source.as_bytes(), options, &control)
            .unwrap();
        let request = if step_ms == 0 {
            QueryRequest::Instant { time_ms: start_ms }
        } else {
            QueryRequest::Range {
                start_ms,
                end_ms,
                step_ms,
            }
        };
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(12, page, 4);
            provider.filter_selectors = true;
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = |index| crate::testing::samples::Sample {
                value: crate::testing::samples::SampleValue::Float([1.0, 3.0, 4.0, 8.0][index % 4]),
                ..crate::testing::test_storage::counter(index)
            };
            provider.series[3].labels = vec![
                (b"__name__".to_vec(), b"target_info".to_vec()),
                (b"instance".to_vec(), b"0".to_vec()),
                (b"job".to_vec(), b"worker".to_vec()),
                (b"version".to_vec(), b"1".to_vec()),
            ];
            let report = query.collect_reported(&provider, request, &control);
            assert!(report.result.is_ok(), "{source}");
            let samples = report.observations.statistics.samples;
            assert_eq!(
                (samples.total_queryable_samples, samples.samples_read),
                (total, read),
                "{source} {start_ms} {end_ms} {step_ms}, page {page}"
            );
            provider.assert_closed();
        }
    }
}

#[test]
fn samples_read_counts_a_selected_sample_at_each_step_and_a_window_sample_once() {
    assert_sample_figures(
        300_000,
        &[
            // An instant selector reads its sample again at each step, unless `@` fixes the step.
            ("p", 3000, 9500, 500, 14, 14),
            ("p @ 3", 3000, 9500, 500, 14, 1),
            ("sum(counter_total)", 1500, 9500, 500, 34, 34),
            (
                "sum by (job) (counter_total offset 1s)",
                -3000,
                9000,
                2000,
                8,
                8,
            ),
            ("timestamp(p)", 3000, 9500, 500, 14, 14),
            ("timestamp(p @ 3)", 3000, 9500, 500, 14, 1),
            // Go reads the parameter of an aggregation at each step, also with `@`.
            (
                "quantile(scalar(timestamp(p @ 3)) / 10, counter_total)",
                3000,
                5000,
                1000,
                9,
                9,
            ),
            (
                "quantile(scalar(p @ 3) / 10, counter_total)",
                3000,
                5000,
                1000,
                9,
                9,
            ),
            ("p smoothed", 3000, 9500, 500, 0, 0),
            ("histogram_count(p smoothed)", 3000, 9500, 500, 0, 0),
            ("info(counter_total)", 4000, 4000, 0, 3, 3),
            ("info(counter_total)", 3000, 9000, 2000, 12, 12),
            // A matrix counts the samples of the extended range.
            ("p[2s]", 4000, 4000, 0, 2, 2),
            ("p[2s] anchored", 4500, 4500, 0, 4, 4),
            ("p[2s] smoothed", 4500, 4500, 0, 4, 4),
            // In an aggregation parameter, a matrix in parentheses is read before the function call.
            (
                "quantile(scalar(absent_over_time((p[2s]))), vector(2))",
                4000,
                4000,
                0,
                2,
                2,
            ),
            (
                "quantile(scalar(absent_over_time((p[2s] smoothed))), vector(2))",
                4500,
                4500,
                0,
                4,
                4,
            ),
            // Overlapping windows read their samples once.
            ("sum_over_time(p[2s])", 4000, 12000, 1000, 18, 10),
            ("rate(p[2s] smoothed)", 4500, 12500, 4000, 36, 12),
            // The samples between two windows are not read.
            ("sum_over_time(p[2s])", 4000, 12000, 4000, 6, 6),
            ("quantile_over_time(0.5, p[2s])", 4000, 12000, 4000, 6, 6),
            ("mad_over_time(p[2s])", 4000, 12000, 4000, 6, 6),
            ("deriv(p[2s])", 4000, 12000, 4000, 6, 6),
            ("rate(p[2s])", 4000, 12000, 4000, 6, 6),
            // The first sample comes after the first windows.
            ("sum_over_time(p[2s])", -4000, 12000, 4000, 6, 6),
            ("rate(p[2s])", -4000, 12000, 4000, 6, 6),
            ("deriv(p[2s])", -4000, 12000, 4000, 6, 6),
            ("rate(p[2s])", -1000, 11000, 2000, 11, 11),
            ("rate(p[2s] anchored)", -1000, 11000, 3000, 26, 11),
        ],
    );
    // The first sample, at 1 s, is between two windows, which begin 3 s before each step.
    assert_sample_figures(
        1000,
        &[
            ("rate(p[2s] anchored)", -4000, 12000, 4000, 9, 9),
            ("rate(p[2s] anchored)", -5000, 10000, 5000, 6, 6),
        ],
    );
}

#[test]
fn samples_read_leaves_out_the_subquery_steps_between_two_windows() {
    assert_sample_figures(
        300_000,
        &[
            ("sum_over_time(p[2s:500ms])", 4000, 12000, 1000, 36, 20),
            ("sum_over_time(p[1s:500ms])", 4000, 12000, 4000, 6, 6),
            ("rate(p[1s:500ms])", 4000, 12000, 4000, 6, 6),
            (
                "quantile_over_time(0.5, p[1s:500ms])",
                4000,
                12000,
                4000,
                6,
                6,
            ),
            (
                "sum_over_time(p[1s:500ms] offset 1s)",
                4000,
                12000,
                4000,
                6,
                6,
            ),
            // The first step, at 5 s, is in no window.
            ("sum_over_time(p[300ms:1s])", 4500, 12000, 1500, 3, 3),
            // What it reads before the first step does not count either.
            (
                "sum_over_time(quantile_over_time(scalar(p), p[2s])[300ms:1s])",
                4500,
                12000,
                1500,
                3,
                6,
            ),
            // With `@` the call runs once, so all steps of its subquery are in its window.
            ("sum_over_time(p[1s:500ms] @ 7)", 4000, 12000, 4000, 6, 2),
            (
                "sum_over_time(rate(p[2s])[1s:500ms])",
                4000,
                12000,
                4000,
                6,
                5,
            ),
            (
                "sum_over_time(info(counter_total)[1s:1s])",
                3000,
                9000,
                3000,
                6,
                9,
            ),
            (
                "sum_over_time(sum_over_time(p[1s:500ms])[1s:500ms])",
                4000,
                12000,
                4000,
                6,
                7,
            ),
            // Go gives the steps of a subquery with `@` to the windows that it would have without.
            (
                "predict_linear(p[2s:500ms] @ 5, 1)",
                4000,
                6000,
                1000,
                12,
                8,
            ),
            (
                "sum_over_time(predict_linear(p[500ms:1s] @ 5, 1)[1s:500ms])",
                4000,
                12000,
                4000,
                0,
                3,
            ),
            // Three subqueries deep, a step that any of the outer two does not use counts for none.
            (
                "sum_over_time(sum_over_time(predict_linear(p[2s:1s] @ 7, 1)[2s:1s])[2s:1s])",
                6000,
                10000,
                4000,
                4,
                6,
            ),
            (
                "quantile_over_time(scalar(p), sum_over_time(predict_linear(p[2s:1s] @ 5, 1)[3s:1s] @ 7)[2s:1s] @ 7)",
                4000,
                8000,
                4000,
                6,
                2,
            ),
        ],
    );
}

#[test]
fn the_work_of_a_query_does_not_grow_with_the_square_of_the_series() {
    use crate::histogram::FloatHistogram;
    use crate::testing::samples::{Sample, SampleValue};
    fn native(index: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: 2.0,
                sum: 1.0,
                zero_count: 2.0,
                ..FloatHistogram::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let provider = |count: usize| {
        let names = [
            "m",
            "n",
            "native",
            "bucket",
            "bucket",
            "target_info",
            "named",
        ];
        let mut provider = FixtureProvider::new(8, 1024, names.len() * count);
        provider.filter_selectors = true;
        for (index, series) in provider.series.iter_mut().enumerate() {
            let name = names[index % names.len()];
            series.labels = vec![(b"__name__".to_vec(), name.into())];
            let instance = (index / names.len()).to_string().into_bytes();
            series.labels.push((b"instance".to_vec(), instance));
            if name == "native" {
                series.source.sample = native;
            } else if name == "bucket" {
                let bound: &[u8] = if index % names.len() == 3 {
                    b"+Inf"
                } else {
                    b"1"
                };
                series.labels.push((b"le".to_vec(), bound.into()));
            } else if name == "target_info" {
                series.labels.push((b"version".to_vec(), b"1".to_vec()));
            } else if name == "named" {
                series.labels[0].1 = format!("named{index}").into_bytes();
            }
        }
        provider
    };
    let providers = [40, 320].map(provider);
    for expression in [
        "abs(m)",
        "m > 1",
        "m + on (instance) n",
        "m or on (instance) n",
        "sum by (instance) (m)",
        "topk(1000, m)",
        "topk by (instance) (1, m)",
        "limitk(1000, m)",
        "quantile by (instance) (0.5, m)",
        "count_values by (instance) ('v', m)",
        "sort(m)",
        "label_replace(m, 'x', '$1', 'instance', '(.*)')",
        "last_over_time((abs(m))[3s:1s])",
        "histogram_count(native)",
        "histogram_quantile(0.5, native)",
        "histogram_quantile(0.5, bucket)",
        "histogram_fraction(0, 1, bucket)",
        "histogram_quantiles(native, 'q', 0.1, 0.9)",
        "histogram_quantiles(bucket, 'q', 0.1, 0.9)",
        "info(m)",
        "info(m, {version='1'})",
        // A note for each name.
        "rate({__name__=~'named.*'}[3s])",
        "histogram_quantile(0.5, {__name__=~'named.*'}) or m",
    ] {
        // The aggregation keeps the collector of these tests out of the figure.
        let expression = format!("count({expression})");
        for delayed in [false, true] {
            let work = providers.each_ref().map(|provider| {
                let engine = Engine::default();
                let control = Control::default();
                let mut settings = options(delayed);
                settings.parser.experimental_functions = true;
                let query = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let request = QueryRequest::Range {
                    start_ms: 4_000,
                    end_ms: 8_000,
                    step_ms: 1_000,
                };
                let (result, observed) = query.collect(provider, request, &control).unwrap();
                assert_eq!(result.series[0].points.len(), 5, "{expression}");
                observed.work
            });
            // Eight times the series. A sort takes a little more, a scan for each series 64 times.
            assert!(work[1] < 14 * work[0], "{expression}: {work:?}");
        }
    }
}

#[test]
fn the_cost_of_a_query_does_not_grow_with_the_square_of_the_steps() {
    // Every step has a new value: a new row of count_values, or a note with a new parameter.
    let mut provider = FixtureProvider::new(801, 1024, 1);
    provider.series[0].labels[0].1 = b"m".to_vec();
    for expression in [
        "count_values('v', m)",
        "count_values('v', m) * on (v) count_values('v', m)",
        "count_values('v', m) and count_values('v', m)",
        "m * on () group_right () count_values('v', m)",
        "topk(2, count_values('v', m))",
        "topk by (v) (2, count_values('v', m))",
        "limitk by (v) (1, count_values('v', m))",
        "sum by (v) (count_values('v', m))",
        "min by (v) (-count_values('v', m))",
        "quantile(0.5, count_values('v', m))",
        "quantile by (v) (0.5, count_values('v', m))",
        "quantile_over_time(time(), m[2s])",
        "histogram_quantile(time(), m) or m",
    ] {
        let expression = format!("count({expression})");
        for delayed in [false, true] {
            let cost = [100, 800].map(|steps| {
                let engine = Engine::default();
                let control = Control::default();
                let mut settings = options(delayed);
                settings.parser.experimental_functions = true;
                let query = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let request = QueryRequest::Range {
                    start_ms: 1_000,
                    end_ms: steps * 1_000,
                    step_ms: 1_000,
                };
                let (result, observed) = query.collect(&provider, request, &control).unwrap();
                assert_eq!(
                    result.series[0].points.len(),
                    steps as usize,
                    "{expression}"
                );
                let acquired: u64 = observed.memory.iter().map(|memory| memory.acquired).sum();
                [observed.work, acquired]
            });
            // Eight times the steps. A scan of the rows or the notes at each step takes 64 times the
            // work, and a structure for all of them that each step makes, 64 times the memory.
            assert!(cost[1][0] < 14 * cost[0][0], "{expression}: work {cost:?}");
            assert!(
                cost[1][1] < 14 * cost[0][1],
                "{expression}: memory {cost:?}"
            );
        }
    }
}
