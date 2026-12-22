// SPDX-License-Identifier: GPL-3.0-or-later
//! absent() and absent_over_time().
use super::*;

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
