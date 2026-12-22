// SPDX-License-Identifier: GPL-3.0-or-later
//! Anchored and smoothed selectors.
use super::*;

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
