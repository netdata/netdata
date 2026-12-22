// SPDX-License-Identifier: GPL-3.0-or-later
//! Windows that move with the step: what a tick reads, folds and releases.
use super::*;

#[test]
fn moving_windows_read_only_as_far_as_the_final_tick_requires() {
    fn exact(i: usize) -> Sample {
        Sample {
            time_ms: (i as i64 + 1) * 60_000,
            ..crate::testing::test_storage::counter(i)
        }
    }
    fn with_successor(i: usize) -> Sample {
        let mut sample = exact(i);
        if i == 9 {
            sample.time_ms = 570_000;
        } else if i == 10 {
            sample.time_ms = 610_000;
            sample.value = SampleValue::Float(999.);
        }
        sample
    }
    let control = Control::default();
    let engine = Engine::default();
    for expr in [
        "rate(counter_total[5m])",
        "max_over_time(counter_total[5m])",
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let cases: [(fn(usize) -> Sample, usize, i64, usize, bool); 5] = [
            (exact, 10, 600_000, 10, true),
            (with_successor, 11, 625_000, 11, true),
            (with_successor, 11, 625_000, 10, false),
            (with_successor, 10, 625_000, 10, false),
            (with_successor, 11, 605_000, 10, false),
        ];
        for (samples, count, end, fail_page, succeeds) in cases {
            let mut provider = FixtureProvider::new(count, 1, 1);
            provider.series[0].source.sample = samples;
            provider.series[0].source.fail_position = Some(fail_page);
            let report = query.collect_reported(&provider, range(300_000, end, 60_000), &control);
            if succeeds {
                let answer = report.result.unwrap();
                let last = answer.series[0].points.last().unwrap();
                assert_eq!(last.time_ms, 600_000);
                if expr.starts_with("max") {
                    assert!(matches!(last.value, OwnedValue::Float(10.0)));
                }
            } else {
                assert!(matches!(report.result, Err(ExecutionError::Evaluation(
                    EvaluationError::Storage(StorageError::Provider(ref message))
                )) if &message[..] == b"injected page failure"));
            }
            provider.assert_closed();
        }
    }
}

#[test]
fn moving_histogram_headers_use_the_original_buckets_for_reset_detection() {
    use crate::histogram::{FloatHistogram, Span};

    fn sample(index: usize) -> Sample {
        let buckets = if index == 0 { [4., 2.] } else { [2., 4.] };
        Sample {
            time_ms: [2000, 3000][index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: 6.,
                sum: [12., 18.][index],
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 2,
                    }]
                    .into(),
                ),
                positive_buckets: Some(buckets.to_vec().into()),
                ..Default::default()
            }),
        }
    }

    let engine = Engine::default();
    let control = Control::default();
    for (function, count, sum, avg) in [
        ("irate", 6_f64, 18_f64, 3_f64),
        ("idelta", 0_f64, 6_f64, f64::INFINITY),
    ] {
        for (header, expected) in [("count", count), ("sum", sum), ("avg", avg)] {
            let expression = format!("histogram_{header}({function}(counter_total[3s]))");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(2, 1, 1);
            provider.series[0].source.sample = sample;
            let (answer, work) = collect(&query, &provider, range(3000, 5000, 1000));
            let [row] = &answer.series[..] else {
                panic!("expected one productive series");
            };
            assert_eq!(
                floats(row),
                [(3000, expected.to_bits()), (4000, expected.to_bits())]
            );
            let stats = work.statistics.samples;
            assert_eq!(stats.total_queryable_samples, 55);
            // The samples at 2s and 3s each contribute one bucket-free header.
            assert_eq!(stats.samples_read, 22);
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_replay_keeps_the_forward_cursor_after_an_exact_stale_endpoint() {
    const TIMES: [i64; 6] = [7500, 8500, 8750, 9000, 9750, 10000];

    fn sample(index: usize) -> Sample {
        let sum = if matches!(index, 2 | 3) {
            f64::from_bits(STALE_NAN_BITS)
        } else {
            7.
        };
        Sample {
            time_ms: TIMES[index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 7.,
                zero_count: 7.,
                sum,
                ..Default::default()
            }),
        }
    }

    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"histogram_count(sum_over_time(counter_total[2s]))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(TIMES.len(), 1, 1);
    provider.series[0].source.sample = sample;
    // The point contract carries this through forward delivery: the assertion lives in the
    // delivered values below.
    let (answer, work) = collect(&query, &provider, range(9000, 10000, 1000));
    assert_eq!(
        floats(&answer.series[0]),
        [(9000, 14_f64.to_bits()), (10000, 21_f64.to_bits())]
    );
    drop(answer);
    work.assert_memory_released();
}

#[test]
fn moving_header_replay_keeps_the_first_members_inferred_reset() {
    use crate::histogram::{FloatHistogram, NOT_RESET, Span, UNKNOWN_RESET};

    fn sample(index: usize) -> Sample {
        let buckets = if index == 0 { [8.0, 2.0] } else { [2.0, 8.0] };
        Sample {
            time_ms: [6000, 7000, 8000][index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint: if index == 2 { NOT_RESET } else { UNKNOWN_RESET },
                count: 10.0,
                sum: 20.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 2,
                    }]
                    .into(),
                ),
                positive_buckets: Some(buckets.to_vec().into()),
                ..Default::default()
            }),
        }
    }

    let engine = Engine::default();
    let control = Control::default();
    for (function, count) in [("sum", 20.0_f64), ("avg", 10.0)] {
        let expression = format!("histogram_count({function}_over_time(counter_total[2s]))");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for first in [7000, 8000] {
            let mut provider = FixtureProvider::new(3, 1, 1);
            provider.series[0].source.sample = sample;
            let (answer, work) = collect(&query, &provider, range(first, 8000, 1000));
            let steps = if first == 7000 { 2 } else { 1 };
            assert_eq!(answer.series.len(), 1);
            let expected: Vec<_> = (0..steps)
                .map(|i| (first + i * 1000, count.to_bits()))
                .collect();
            assert_eq!(floats(&answer.series[0]), expected);
            let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
            if first == 7000 {
                assert!(matches!(
                    &notes[..],
                    [AnnotationKind::HistogramCounterResetCollision(_)]
                ));
            } else {
                assert!(notes.is_empty());
            }
            let stats = work.statistics.samples;
            assert_eq!(stats.total_queryable_samples, 22 * steps as u64);
            // At 7s the first window consumes two headers. At 8s one more is new.
            assert_eq!(stats.samples_read, 11 * (1 + steps as u64));
            assert_eq!(work.samples_fetched, 1 + steps as u64);
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1
            );
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn moving_sum_and_average_replay_only_the_histogram_suffix_after_a_float() {
    use crate::histogram::FloatHistogram;

    fn sample(index: usize) -> Sample {
        let amount = [1., 16., 4., 8., 32., 64.][index];
        let value = match index {
            0 | 2 | 3 => SampleValue::FloatHistogram(FloatHistogram {
                count: amount,
                zero_count: amount,
                sum: amount,
                ..Default::default()
            }),
            _ => SampleValue::Float(amount),
        };
        Sample {
            time_ms: 1000 * (index as i64 + 1),
            start_time_ms: 0,
            value,
        }
    }

    let engine = Engine::default();
    for (name, hist_value, float_value) in [("sum", 12_f64, 96_f64), ("avg", 6_f64, 48_f64)] {
        let expression = format!("{name}_over_time(counter_total[2s])");
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        for page_size in [1, 4] {
            let mut provider = FixtureProvider::new(6, page_size, 1);
            provider.series[0].source.sample = sample;
            let (answer, _) = collect(&query, &provider, range(2000, 6000, 1000));
            let [row] = &answer.series[..] else {
                panic!("expected one series")
            };
            let [histogram, float] = &row.points[..] else {
                panic!("expected two pure windows")
            };
            assert_eq!((histogram.time_ms, float.time_ms), (4000, 6000));
            let OwnedValue::Histogram(value) = &histogram.value else {
                panic!("expected histogram")
            };
            assert_eq!(value.as_ref().count.to_bits(), hist_value.to_bits());
            assert_eq!(value.as_ref().sum.to_bits(), hist_value.to_bits());
            assert!(
                matches!(float.value, OwnedValue::Float(v) if v.to_bits() == float_value.to_bits())
            );
            assert_eq!(
                answer
                    .annotations
                    .iter()
                    .map(|note| note.kind)
                    .collect::<Vec<_>>(),
                [AnnotationKind::MixedFloatsHistograms]
            );
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1
            );
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn float_windows_drain_before_histograms_beyond_a_gap() {
    fn sample(index: usize) -> Sample {
        let value = match index {
            0 | 1 => SampleValue::Float([2., 4.][index]),
            4 => SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            _ => {
                let count = [0., 0., 3., 5., 0., 7.][index];
                SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                    count,
                    sum: count,
                    zero_count: count,
                    ..Default::default()
                })
            }
        };
        Sample {
            time_ms: [500, 1400, 6700, 7100, 8250, 11500][index],
            start_time_ms: 0,
            value,
        }
    }

    let query = Engine::default()
        .compile(
            b"sum_over_time(counter_total[2s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    // No sample lands on a tick. The last float window ends at 3 s, before the next live sample.
    for page_size in [1, 4, 17] {
        let mut provider = FixtureProvider::new(6, page_size, 1);
        provider.series[0].source.sample = sample;
        let (answer, work) = collect(&query, &provider, range(2000, 12000, 1000));
        let [series] = &answer.series[..] else {
            panic!("expected one series");
        };
        let actual: Vec<_> = series
            .points
            .iter()
            .map(|point| {
                let (histogram, sum) = match &point.value {
                    OwnedValue::Float(value) => (false, *value),
                    OwnedValue::Histogram(value) => (true, value.as_ref().sum),
                };
                (point.time_ms, histogram, sum)
            })
            .collect();
        assert_eq!(
            actual,
            [
                (2000, false, 6.),
                (3000, false, 4.),
                (7000, true, 3.),
                (8000, true, 8.),
                (9000, true, 5.),
                (12000, true, 7.),
            ]
        );
        assert!(answer.annotations.is_empty());
        work.assert_memory_released();
    }
}

#[test]
fn moving_histogram_rates_apply_resets_after_subtraction_in_source_order() {
    use crate::histogram::{COUNTER_RESET, FloatHistogram, NOT_RESET, UNKNOWN_RESET};

    fn sample(index: usize) -> Sample {
        let count = [1e16, 1e16, 1., 3.][index];
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint: [UNKNOWN_RESET, NOT_RESET, COUNTER_RESET, COUNTER_RESET][index],
                count,
                zero_count: count,
                sum: count,
                ..Default::default()
            }),
        }
    }

    let engine = Engine::default();
    let control = Control::default();
    for (name, expected) in [
        ("increase", [6.666666666666666_f64, 8.]),
        ("rate", [1.6666666666666665_f64, 2.]),
        ("delta", [-1.3333333333333328e16_f64, -1.999999999999999e16]),
    ] {
        let expression = format!("{name}(counter_total[4s])");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page_size in [1, 17] {
            let mut provider = FixtureProvider::new(4, page_size, 1);
            provider.series[0].source.sample = sample;
            let (answer, _) = collect(&query, &provider, range(4000, 5000, 1000));
            let [series] = &answer.series[..] else {
                panic!("expected one series")
            };
            assert_eq!(series.points.len(), 2);
            for (point, want) in series.points.iter().zip(expected) {
                let OwnedValue::Histogram(histogram) = &point.value else {
                    panic!("expected histogram at {}", point.time_ms);
                };
                assert_eq!(histogram.as_ref().count.to_bits(), want.to_bits());
                assert_eq!(histogram.as_ref().sum.to_bits(), want.to_bits());
            }
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1
            );
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn moving_instant_rates_require_two_members_in_each_window_and_use_the_last_pair() {
    use crate::histogram::{COUNTER_RESET, FloatHistogram, NOT_RESET};

    fn sample(index: usize) -> Sample {
        let (time_ms, count, hint) = [
            (1000, 10., NOT_RESET),
            (2500, 3., COUNTER_RESET),
            (5500, 4., NOT_RESET),
            (6500, 5., NOT_RESET),
        ][index];
        Sample {
            time_ms,
            start_time_ms: 0,
            value: if index == 2 {
                SampleValue::Float(count)
            } else {
                SampleValue::FloatHistogram(FloatHistogram {
                    reset_hint: hint,
                    count,
                    zero_count: count,
                    sum: count,
                    ..Default::default()
                })
            },
        }
    }

    for (name, expected) in [("irate", 2_f64), ("idelta", -7_f64)] {
        let engine = Engine::default();
        let expr = format!("{name}(counter_total[3s])");
        let query = engine
            .compile(
                expr.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = sample;
        let (answer, _) = collect(&query, &provider, range(3000, 7000, 2000));
        let [row] = &answer.series[..] else {
            panic!("expected one productive series")
        };
        let [point] = &row.points[..] else {
            panic!("only the first tick has a like-typed pair")
        };
        let OwnedValue::Histogram(value) = &point.value else {
            panic!("expected histogram")
        };
        assert_eq!(point.time_ms, 3000);
        assert_eq!(value.as_ref().count.to_bits(), expected.to_bits());
        assert_eq!(value.as_ref().sum.to_bits(), expected.to_bits());
        let notes: Vec<_> = answer.annotations.iter().map(|n| n.kind).collect();
        assert!(notes.contains(&AnnotationKind::MixedFloatsHistograms));
        assert_eq!(
            notes.contains(&AnnotationKind::NativeHistogramNotGauge),
            name == "idelta"
        );
        assert_eq!(notes.len(), if name == "irate" { 1 } else { 2 });
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        drop((answer, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn moving_float_and_scalar_maps_preserve_the_source_start_rate() {
    fn singleton(_: usize) -> Sample {
        Sample {
            time_ms: 1800,
            start_time_ms: 1000,
            value: SampleValue::Float(6.0),
        }
    }

    let engine = Engine::default();
    let control = Control::default();
    for start_timestamps in [false, true] {
        for delayed_name_removal in [false, true] {
            let query = engine
                .compile(
                    b"round(rate(counter_total[3s]) * 25 * 60) == 3000",
                    EngineOptions {
                        start_timestamps,
                        delayed_name_removal,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(1, 1, 1);
            provider.series[0].source.sample = singleton;
            let (answer, cost) = collect(&query, &provider, range(2000, 5000, 1000));
            let actual: Vec<_> = answer.series.iter().flat_map(floats).collect();
            let expected: Vec<_> = if start_timestamps {
                [2000, 3000]
                    .map(|time| (time, 3000.0_f64.to_bits()))
                    .to_vec()
            } else {
                Vec::new()
            };
            assert_eq!(actual, expected);
            assert!(answer.annotations.is_empty());
            assert_eq!(cost.statistics.samples.total_queryable_samples, 3);
            drop((answer, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn moving_rate_uses_a_single_source_start_only_inside_the_window() {
    fn singleton(_: usize) -> Sample {
        Sample {
            time_ms: 1800,
            start_time_ms: 1000,
            value: SampleValue::Float(6.),
        }
    }

    fn histogram(index: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 6.,
                sum: 12.,
                zero_count: 6.,
                ..Default::default()
            }),
            ..singleton(index)
        }
    }

    let engine = Engine::default();
    let query = engine
        .compile(
            b"rate(counter_total[3s])",
            EngineOptions {
                start_timestamps: true,
                ..Default::default()
            },
            &Control::default(),
        )
        .unwrap();
    for typed in [false, true] {
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.sample = if typed { histogram } else { singleton };
        let (answer, _) = collect(&query, &provider, range(2000, 5000, 1000));
        let points = &answer.series[0].points;
        assert_eq!(
            points.iter().map(|p| p.time_ms).collect::<Vec<_>>(),
            [2000, 3000]
        );
        for point in points.iter() {
            match &point.value {
                OwnedValue::Float(value) if !typed => assert_eq!(*value, 2.),
                OwnedValue::Histogram(value) if typed => {
                    assert_eq!(value.as_ref().count, 2.);
                    assert_eq!(value.as_ref().sum, 4.);
                }
                _ => panic!("unexpected rate output"),
            }
        }
        assert!(answer.annotations.iter().next().is_none());
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn moving_histogram_resets_use_the_hint_and_the_enabled_start_timestamp() {
    use crate::histogram::{COUNTER_RESET, FloatHistogram, NOT_RESET};

    fn histogram(index: usize) -> Sample {
        let (time_ms, start_time_ms, reset_hint) = [
            (1000, 200, NOT_RESET),
            (2000, 500, COUNTER_RESET),
            (3000, 2500, NOT_RESET),
        ][index];
        Sample {
            time_ms,
            start_time_ms,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint,
                count: 4.,
                zero_count: 4.,
                ..Default::default()
            }),
        }
    }

    for (starts, expected) in [(false, [1., 1., 0., 0.]), (true, [1., 2., 1., 0.])] {
        let control = Control::default();
        let engine = Engine::default();
        let query = engine
            .compile(
                b"resets(counter_total[3s])",
                EngineOptions {
                    start_timestamps: starts,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(3, 1, 1);
        provider.series[0].source.sample = histogram;
        let (result, _) = collect(&query, &provider, range(2000, 5000, 1000));
        assert_eq!(
            floats(&result.series[0]),
            [2000, 3000, 4000, 5000]
                .into_iter()
                .zip(expected.map(f64::to_bits))
                .collect::<Vec<_>>(),
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        drop((result, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn a_completed_moving_tick_keeps_its_memberships_when_the_next_read_fails() {
    let control = Control::default();
    let engine = Engine::default();
    for expr in [
        "changes(counter_total[2s])",
        "count_over_time(counter_total[2s])",
        "deriv(counter_total[2s])",
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(3, 1, 1);
        provider.series[0].source.fail_position = Some(3);
        let output = EngineAccounting::default().query();
        let mut sink = Collector::new(&output);
        let report =
            query.execute_reported(&provider, range(2000, 4000, 1000), &control, &mut sink);
        assert!(matches!(report.result, Err(ExecutionError::Evaluation(
            EvaluationError::Storage(StorageError::Provider(ref message))
        )) if message.as_ref() == b"injected page failure"));
        let stats = report.observations.statistics.samples;
        // The windows ending at 2s and 3s each contain two points.
        assert_eq!(
            (stats.total_queryable_samples, stats.samples_read),
            (4, 3),
            "{expr}"
        );
        assert!(sink.take().is_none());
        provider.assert_closed();
        drop((report, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn a_stored_window_counts_completed_members_and_stages_only_productive_values() {
    fn mixed(i: usize) -> Sample {
        let value = match i {
            0 => SampleValue::Float(99.), // Excluded left endpoint.
            1 => SampleValue::Float(9.),
            2 => SampleValue::FloatHistogram(Default::default()),
            _ => SampleValue::Float(7.),
        };
        Sample {
            value,
            ..crate::testing::test_storage::counter(i)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    for (fixed, request, ticks) in [
        (false, QueryRequest::Instant { time_ms: 4000 }, 1),
        (true, range(6000, 9000, 1000), 4),
    ] {
        let source = if fixed {
            "max_over_time(counter_total[3s] @ 4)"
        } else {
            "max_over_time(counter_total[3s])"
        };
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for fail_second in [false, true] {
            let mut provider = FixtureProvider::new(4, 1, 2);
            provider.series[0].source.sample = mixed;
            provider.series[1].source.fail_page = fail_second.then_some(0);
            let account = EngineAccounting::default().query();
            let report =
                query.collect_request_reported_in(&provider, request.into(), &control, &account);
            let counts = &provider.series[0].source.counters;
            assert_eq!(counts.opened.load(Ordering::Relaxed), 2);
            assert_eq!(counts.peak.load(Ordering::Relaxed), 1);
            let samples = report.observations.statistics.samples;
            if fail_second {
                assert!(report.result.is_err());
                assert!(report.annotations.is_empty());
                assert_eq!(report.observations.output_samples, 0);
                let complete = if fixed { 0 } else { 13 };
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    (complete, complete)
                );
            } else {
                let answer = report.result.as_ref().unwrap();
                assert_eq!(answer.series.len(), 2);
                for (series, value) in answer.series.iter().zip([9.0_f64, 4.0]) {
                    assert_eq!(series.points.len(), ticks);
                    for p in &series.points {
                        assert!(
                            matches!(p.value, OwnedValue::Float(f) if f.to_bits() == value.to_bits())
                        );
                    }
                }
                assert_eq!(
                    answer.annotations.iter().next().unwrap().kind,
                    AnnotationKind::HistogramIgnoredInMixedRange
                );
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    (16 * ticks as u64, 16)
                );
            }
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn computed_clock_maps_preserve_the_fixed_child_and_the_request_ticks() {
    let engine = Engine::default();
    let mut options = EngineOptions {
        start_timestamps: true,
        ..EngineOptions::default()
    };
    options.parser.experimental_functions = true;
    let ticks = [(1500, 1.5_f64), (2500, 2.5), (3500, 3.5)];
    for (expression, productive) in [
        ("timestamp(last_over_time(counter_total[2s] @ 3))", true),
        (
            "timestamp(last_over_time(counter_total[2s] @ 3) > 100)",
            false,
        ),
        (
            "start_timestamp(last_over_time(counter_total[2s] @ 3))",
            false,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options, &Control::default())
            .unwrap();
        let provider = FixtureProvider::new(5, 1, 1);
        let (answer, cost) = collect(&query, &provider, range(1500, 3500, 1000));
        assert!(answer.annotations.is_empty(), "{expression}");
        if productive {
            assert_eq!(answer.series.len(), 1);
            assert_eq!(
                floats(&answer.series[0]),
                ticks.map(|(t, v)| (t, v.to_bits()))
            );
        } else {
            assert!(answer.series.is_empty(), "{expression}");
        }
        let samples = cost.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (6, 2)
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1,
            "{expression}"
        );
        drop(answer);
        cost.assert_memory_released();
    }
}

#[test]
fn a_fixed_prediction_fits_at_each_request_tick_on_one_reader() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [(6100, 0.1), (7177, 0.2), (8000, 0.4)][index];
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }

    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"predict_linear(counter_total[2s] @ 8, 300.5)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(3, 1, 1);
    provider.series[0].source.sample = sample;
    let account = EngineAccounting::default().query();
    let report = query.collect_request_reported_in(
        &provider,
        range(8192, 11000, 1237).into(),
        &control,
        &account,
    );
    let answer = report.result.as_ref().unwrap();
    assert_eq!(answer.series.len(), 1);
    assert_eq!(
        floats(&answer.series[0]),
        [
            (8192, 0x4047_6f40_c04e_a67e),
            (9429, 0x4047_87bc_7493_13a7),
            (10666, 0x4047_a038_28d7_80db),
        ]
    );
    let stats = report.observations.statistics.samples;
    assert_eq!((stats.total_queryable_samples, stats.samples_read), (9, 3));
    assert_eq!(
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed),
        1
    );
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();

    let prediction = "predict_linear(counter_total[2s] @ 8, 300.5)";
    for (expression, expected) in [
        (
            format!("timestamp({prediction} < 47)"),
            vec![(8192, 8.192_f64.to_bits())],
        ),
        (
            format!("absent({prediction} < 47)"),
            vec![(9429, 1.0_f64.to_bits()), (10666, 1.0_f64.to_bits())],
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(3, 1, 1);
        provider.series[0].source.sample = sample;
        let (answer, cost) = collect(&query, &provider, range(8192, 11000, 1237));
        assert!(answer.annotations.is_empty(), "{expression}");
        assert_eq!(answer.series.len(), 1, "{expression}");
        assert_eq!(floats(&answer.series[0]), expected, "{expression}");
        let samples = cost.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (9, 3)
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        drop(answer);
        cost.assert_memory_released();
    }
}

#[test]
fn a_fixed_histogram_sum_replays_one_handle_and_publishes_once_per_tick() {
    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"sum_over_time(counter_total[3s] @ 4)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(4, 1, 2);
    provider.series[0].source.sample = |i| Sample {
        value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
            count: 1.0,
            sum: (i + 1) as f64,
            ..Default::default()
        }),
        ..crate::testing::test_storage::counter(i)
    };
    let account = EngineAccounting::default().query();
    let report = query.collect_request_reported_in(
        &provider,
        range(6000, 9000, 1000).into(),
        &control,
        &account,
    );
    let answer = report.result.as_ref().unwrap();
    assert_eq!(answer.series.len(), 2);
    for (tick, (h, f)) in answer.series[0]
        .points
        .iter()
        .zip(&answer.series[1].points)
        .enumerate()
    {
        assert_eq!(
            (h.time_ms, f.time_ms),
            (6000 + 1000 * tick as i64, h.time_ms)
        );
        let OwnedValue::Histogram(value) = &h.value else {
            panic!("expected histogram sum")
        };
        assert_eq!((value.as_ref().count, value.as_ref().sum), (3.0, 9.0));
        assert!(matches!(f.value, OwnedValue::Float(9.0)));
    }
    assert_eq!(answer.series[0].points.len(), 4);
    assert_eq!(answer.series[1].points.len(), 4);
    let counts = &provider.series[0].source.counters;
    assert_eq!(counts.opened.load(Ordering::Relaxed), 2);
    assert_eq!(counts.peak.load(Ordering::Relaxed), 1);
    let stats = report.observations.statistics.samples;
    assert_eq!(stats.total_queryable_samples, stats.samples_read * 4);
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();
}

#[test]
fn moving_windows_check_productive_output_labels_across_metric_names() {
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [false, true] {
        let query = engine
            .compile(
                br#"sum_over_time({job="worker"}[2s])"#,
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        for colliding in [false, true] {
            let mut provider = FixtureProvider::new(4, 1, 2);
            provider.filter_selectors = true;
            provider.series[0].labels[0].1 = b"a".to_vec();
            provider.series[1].labels[0].1 = b"b".to_vec();
            if colliding {
                provider.series[1].labels[1].1 = b"0".to_vec();
            }
            let request = range(2000, 4000, 1000);
            if colliding {
                // At 2, 3 and 4s the first member sums to 3, 5 and 7. Immediate
                // mode rejects the matrix (engine.go:2512-2515). Delayed cleanup
                // runs after the body (1249-1252), so those three points have
                // reached the sink. Abort discards them (netdata-promql.h:648-652).
                let provisional = if delayed { 3 } else { 0 };
                assert_overlapping_window_rows(&query, &provider, request, provisional);
            } else {
                let (answer, cost) = collect(&query, &provider, request);
                assert!(answer.annotations.is_empty());
                assert_eq!(answer.series.len(), 2);
                for (ordinal, row) in answer.series.iter().enumerate() {
                    let instance = ordinal.to_string();
                    let labels: Vec<_> = row
                        .labels
                        .0
                        .iter()
                        .map(|label| (&label.name[..], &label.value[..]))
                        .collect();
                    assert_eq!(
                        labels,
                        [
                            (b"instance".as_slice(), instance.as_bytes()),
                            (b"job", b"worker")
                        ]
                    );
                    assert_eq!(
                        floats(row),
                        [(2000, 3.0_f64), (3000, 5.), (4000, 7.)]
                            .map(|(time, value)| (time, value.to_bits()))
                    );
                }
                let samples = cost.statistics.samples;
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    (12, 8)
                );
                drop(answer);
                cost.assert_memory_released();
            }
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                2
            );
            provider.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn prepared_range_supplies_the_provider_bounds_and_the_moving_window() {
    struct ObservedBounds {
        data: FixtureProvider,
        bounds: std::cell::Cell<Option<TimeBounds>>,
    }
    impl Provider for ObservedBounds {
        type Query<'a> = <FixtureProvider as Provider>::Query<'a>;
        fn open(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Query<'_>, StorageError> {
            self.bounds.set(Some(bounds));
            self.data.open(bounds, control)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"count_over_time(counter_total[step()*3])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = ObservedBounds {
        data: FixtureProvider::new(10, 1, 1),
        bounds: Default::default(),
    };
    let report = query.collect_reported(&provider, range(6000, 10000, 2000), &control);
    let answer = report.result.unwrap();
    let bounds = provider.bounds.get().unwrap();
    assert_eq!((bounds.start_ms, bounds.end_ms), (1, 10000));
    assert_eq!(
        floats(&answer.series[0]),
        [6000, 8000, 10000].map(|time| (time, 6.0_f64.to_bits()))
    );
    assert_eq!(
        report
            .observations
            .statistics
            .samples
            .total_queryable_samples,
        18
    );
    assert_eq!(report.observations.statistics.samples.samples_read, 10);
    provider.data.assert_closed();
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

/// One window of eight points read at its end: the fourth float is a stale marker.
fn single_window_float(index: usize) -> Sample {
    Sample {
        value: SampleValue::Float(if index == 3 {
            f64::from_bits(STALE_NAN_BITS)
        } else {
            [1., 3., 2., 0., 5., 4., 6., 9.][index]
        }),
        ..crate::testing::test_storage::counter(index)
    }
}

/// A native histogram of two populated buckets; `sum` stale marks the whole sample stale.
fn single_window_native(index: usize, sum: f64) -> Sample {
    use crate::histogram::{FloatHistogram, Span};
    Sample {
        value: SampleValue::FloatHistogram(FloatHistogram {
            count: 3.0 * (index + 1) as f64,
            sum,
            positive_spans: Some(
                vec![Span {
                    offset: 0,
                    length: 2,
                }]
                .into(),
            ),
            positive_buckets: Some(vec![(index + 1) as f64, 2.0 * (index + 1) as f64].into()),
            ..Default::default()
        }),
        ..crate::testing::test_storage::counter(index)
    }
}

#[test]
fn single_windows_credit_each_live_member_once() {
    // The product figure that the kernel tests through `testing::live_window` do not pin.
    fn native(index: usize) -> Sample {
        single_window_native(index, (index + 1) as f64)
    }
    fn mixed(index: usize) -> Sample {
        if index % 2 == 0 {
            single_window_float(index)
        } else {
            native(index)
        }
    }
    fn stale_histograms(index: usize) -> Sample {
        if index == 0 {
            single_window_float(index)
        } else {
            single_window_native(index, f64::from_bits(STALE_NAN_BITS))
        }
    }
    // Floats weigh 1 and these histograms 12 each (`statistics::weight`, as Prometheus counts a
    // histogram's buckets and fields); stale samples are not read. Floats: 8 - 1 stale = 7.
    // Native: 8 x 12 = 96. Mixed: 4 floats + 4 x 12 = 52. Stale histograms: the one float.
    type Data = (fn(usize) -> Sample, u64);
    let float: Data = (single_window_float, 7);
    let native: Data = (native, 96);
    let mixed: Data = (mixed, 52);
    let stale: Data = (stale_histograms, 1);
    let control = Control::default();
    let options = EngineOptions {
        parser: crate::frontend::ast::ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let floats = [
        "sum_over_time",
        "avg_over_time",
        "count_over_time",
        "present_over_time",
        "min_over_time",
        "max_over_time",
        "last_over_time",
        "first_over_time",
        "stdvar_over_time",
        "stddev_over_time",
        "changes",
        "resets",
        "rate",
        "increase",
        "delta",
        "irate",
        "idelta",
        "deriv",
        "mad_over_time",
    ]
    .map(|function| (format!("{function}(counter_total[8s])"), float))
    .into_iter()
    .chain([
        ("predict_linear(counter_total[8s], 1)".to_owned(), float),
        (
            "quantile_over_time(0.5, counter_total[8s])".to_owned(),
            float,
        ),
    ]);
    let histograms = [
        "sum_over_time",
        "avg_over_time",
        "count_over_time",
        "last_over_time",
        "rate",
        "increase",
    ]
    .into_iter()
    .flat_map(|function| {
        [native, mixed, stale].map(|data| (format!("{function}(counter_total[8s])"), data))
    });
    for (expression, (sample, read)) in floats.chain(histograms) {
        let query = Engine::default()
            .compile(expression.as_bytes(), options, &control)
            .unwrap();
        // Page 3 leaves a partial last page.
        for page in [1, 3, 17, 1024] {
            let mut provider = FixtureProvider::new(8, page, 1);
            provider.series[0].source.sample = sample;
            let account = EngineAccounting::default().query();
            let report = query.collect_request_reported_in(
                &provider,
                QueryRequest::Instant { time_ms: 8000 }.into(),
                &control,
                &account,
            );
            report.result.as_ref().unwrap();
            assert_eq!(
                report.observations.statistics.samples.samples_read, read,
                "{expression} page={page}"
            );
            // One cursor reads every page and serves every replay pass of the kernel.
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1,
                "{expression} page={page}"
            );
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn single_window_provider_failure_credits_no_read_of_the_failed_window() {
    let control = Control::default();
    for expression in [
        "first_over_time(counter_total[8s])",
        "changes(counter_total[8s])",
        "min_over_time(counter_total[8s])",
        "deriv(counter_total[8s])",
    ] {
        let query = Engine::default()
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        // The page that holds the fifth point fails.
        for (page, fail_position) in [(1, 4), (3, 1), (17, 0)] {
            let mut provider = FixtureProvider::new(8, page, 1);
            provider.series[0].source.sample = single_window_float;
            provider.series[0].source.fail_position = Some(fail_position);
            let account = EngineAccounting::default().query();
            let report = query.collect_request_reported_in(
                &provider,
                QueryRequest::Instant { time_ms: 8000 }.into(),
                &control,
                &account,
            );
            assert!(
                matches!(&report.result, Err(ExecutionError::Evaluation(
                    EvaluationError::Storage(StorageError::Provider(message))
                )) if message.as_ref() == b"injected page failure"),
                "{expression} page={page}"
            );
            // A stored window counts its units while it reads and credits them only after the read
            // returned (`stored_window` `reduce_stored`); the provider error returns first. Prometheus
            // reports the same for this read failing at the fifth point: 0 queryable, 0 read.
            let samples = report.observations.statistics.samples;
            assert_eq!(
                (samples.total_queryable_samples, samples.samples_read),
                (0, 0),
                "{expression} page={page}"
            );
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn median_counts_overlap_once_per_window_and_opens_one_cursor_per_series() {
    let control = Control::default();
    let compiled = Engine::default()
        .compile(
            b"quantile_over_time(0.5,counter_total[4s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    for (step, units) in [(4000, 12), (2000, 20)] {
        let mut provider = FixtureProvider::new(12, 3, 1);
        provider.series[0].source.sample = |i| Sample {
            time_ms: (i as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(i as f64 + 1.),
        };
        let (actual, stats) = collect(&compiled, &provider, range(4000, 12000, step));
        assert_eq!(
            floats(&actual.series[0]),
            (4000..=12000)
                .step_by(step as usize)
                .map(|t| (t, (t as f64 / 1000. - 1.5).to_bits()))
                .collect::<Vec<_>>()
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        assert_eq!(stats.statistics.samples.total_queryable_samples, units);
        assert_eq!(stats.statistics.samples.samples_read, 12);
        stats.assert_memory_released();
    }
}

#[test]
fn moving_literal_filters_keep_source_ticks_memberships_and_rate_info() {
    let engine = Engine::default();
    let control = Control::default();
    let request = range(3000, 5000, 1000);
    for (expression, rows, expected, units, info) in [
        ("m > 3", 2, vec![(4000, 4.0), (5000, 5.0)], 6, false),
        ("rate(m[2s]) > 2", 0, vec![], 12, true),
        (
            "sum by(job)(100 * rate(m[2s]))",
            1,
            vec![(3000, 200.0), (4000, 200.0), (5000, 200.0)],
            12,
            true,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(5, 1, 2);
        for row in &mut provider.series {
            row.labels[0].1 = b"m".to_vec();
        }
        let account = EngineAccounting::default().query();
        let report =
            query.collect_request_reported_in(&provider, request.into(), &control, &account);
        let answer = report.result.as_ref().unwrap();
        assert_eq!(answer.series.len(), rows);
        for series in &answer.series {
            assert_eq!(
                floats(series),
                expected
                    .iter()
                    .map(|&(t, v): &(i64, f64)| (t, v.to_bits()))
                    .collect::<Vec<_>>()
            );
        }
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            units
        );
        let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
        let expected_notes = if info {
            vec![AnnotationKind::PossibleNonCounter]
        } else {
            vec![]
        };
        assert_eq!(notes, expected_notes);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            2
        );
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn parsed_range_folds_and_maps_account_memberships() {
    let engine = Engine::default();
    let control = Control::default();
    let request = range(600_000, 1_200_000, 15_000);
    let mut fetched: Vec<u64> = Vec::new();
    for (expression, avg) in [
        ("abs(rate(counter_total[5m]))", false),
        ("abs((avg_over_time(counter_total[5m])))", true),
    ] {
        fetched.clear();
        let q = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page_size in [1, 17, 1024] {
            let p = FixtureProvider::new(1_210, page_size, 2);
            let (answer, stats) = collect(&q, &p, request);
            assert_eq!(answer.series.len(), 2);
            assert!(answer.annotations.is_empty());
            assert_eq!(
                (
                    answer.header.start_ms,
                    answer.header.end_ms,
                    answer.header.step_ms
                ),
                (600_000, 1_200_000, 15_000)
            );
            for (index, row) in answer.series.iter().enumerate() {
                let id = index.to_string();
                let labels: Vec<_> = row
                    .labels
                    .0
                    .iter()
                    .map(|l| (&l.name[..], &l.value[..]))
                    .collect();
                assert_eq!(
                    labels,
                    [(b"instance".as_slice(), id.as_bytes()), (b"job", b"worker")]
                );
                let expected: Vec<_> = (600..=1200)
                    .step_by(15)
                    .map(|t| (t * 1000, if avg { t as f64 - 149.5 } else { 1. }.to_bits()))
                    .collect();
                assert_eq!(floats(row), expected);
            }
            let counts = &p.series[0].source.counters;
            assert_eq!(counts.opened.load(Ordering::Relaxed), 2);
            // Delivered points are counted once and must not depend on the provider page size.
            fetched.push(stats.samples_fetched);
            assert_eq!(stats.statistics.samples.total_queryable_samples, 24_600);
            // Each of the 41 ticks admits 300 points from each of the two sources.
            // At a 15s step, a point can be in 20 live rate windows.
            assert_eq!(p.counts.folds.load(Ordering::Relaxed), 24_600);
            assert_eq!(p.counts.max_windows.load(Ordering::Relaxed), 20);
            stats.assert_memory_released();
        }
        assert!(
            fetched.windows(2).all(|pair| pair[0] == pair[1]),
            "{fetched:?}"
        );
    }
}

#[test]
fn overlapping_increase_expires_each_reset_at_its_left_edge() {
    fn sample(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float([5.0, 1.0, 4.0, 1.0, 3.0, 5.0, 8.0, 1.0][index]),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let query = Engine::default()
        .compile(
            b"increase(counter_total[3s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(8, page_size, 1);
        provider.series[0].source.sample = sample;
        let (answer, stats) = collect(&query, &provider, range(4000, 8000, 2000));
        // The three windows are [1,4,1], [1,3,5], [5,8,1]. Their unscaled
        // differences are all 4. The first two windows start at 1 and
        // therefore use a 0.5s zero crossing. The last uses the full 1s left gap.
        assert_eq!(
            floats(&answer.series[0]),
            [
                (4000, 5.0_f64.to_bits()),
                (6000, 5.0_f64.to_bits()),
                (8000, 6.0_f64.to_bits())
            ]
        );
        assert_eq!(stats.statistics.samples.total_queryable_samples, 9);
        assert_eq!(stats.statistics.samples.samples_read, 7);
        assert_eq!(stats.samples_fetched, 7);
        drop(answer);
        stats.assert_memory_released();
    }
}

#[test]
fn wider_steps_reduce_average_fold_work_on_the_same_source_span() {
    let q = Engine::default()
        .compile(
            b"avg_over_time(counter_total[5m])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let p = FixtureProvider::new(1_210, 17, 2);
    let (answer, stats) = collect(&q, &p, range(600_000, 1_200_000, 60_000));
    assert_eq!(answer.series[0].points.len(), 11);
    assert_eq!(p.counts.folds.load(Ordering::Relaxed), 6600);
    assert_eq!(p.counts.max_windows.load(Ordering::Relaxed), 5);
    // The union of the 11 windows is (300s, 1200s] for each source.
    assert_eq!(stats.samples_fetched, 1800);
    drop(answer);
    stats.assert_memory_released();
}

#[test]
fn disjoint_instant_rate_releases_raw_history_during_acquisition() {
    let query = Engine::default()
        .compile(
            b"irate(counter_total[32s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for page_size in [1, 17, 1024] {
        let provider = FixtureProvider::new(64, page_size, 1);
        let (answer, stats) = collect(&query, &provider, range(32000, 64000, 32000));
        // The last two samples differ by one over one second in both disjoint windows.
        assert_eq!(
            floats(&answer.series[0]),
            [(32000, 1.0_f64.to_bits()), (64000, 1.0_f64.to_bits())]
        );
        assert_eq!(stats.statistics.samples.total_queryable_samples, 64);
        assert_eq!(stats.statistics.samples.samples_read, 64);
        assert_eq!(stats.samples_fetched, 64);
        drop(answer);
        stats.assert_memory_released();

        // Read the series' pinning cursor directly for the physical lifetime witness.
        let control = Control::default();
        let account = EngineAccounting::default().query();
        let source = &provider.series[0].source;
        let bounds = TimeBounds {
            start_ms: 1,
            end_ms: 64000,
        };
        let mut reader =
            crate::eval::series::open_cursor(source, bounds, &control, &account).unwrap();
        let mut row = crate::eval::series::Row::new(&control, &account);
        let scan = MovingScan {
            ticks: TimeBounds {
                start_ms: 32000,
                end_ms: 64000,
            },
            schedule: WindowSchedule {
                step_ms: 32000,
                width: 32000,
                range_ns: 32_000_000_000,
                max_windows: 1,
            },
            statistics_only: false,
        };
        let mut work = WindowWork::default();
        for tick in [32000, 64000] {
            scan.advance_disjoint_window(
                WindowOperator::Instant {
                    counter: true,
                    start_timestamps: false,
                },
                &mut reader,
                tick,
                None,
                &mut row,
                &mut work,
            )
            .unwrap()
            .expect("forward reduction");
            assert_eq!(reader.keep_from(), Some(tick + 1));
        }
        assert_eq!(source.counters.peak_pinned_pages.load(Ordering::Relaxed), 1);
        reader.close(&row).unwrap();
        drop((reader, row));
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn disjoint_delta_and_regression_fetch_each_input_once() {
    // Samples equal their time in seconds. Delta extrapolates the 31s endpoint
    // difference to 32s. The slope is one, with a one-second prediction horizon.
    for (expression, values) in [
        ("delta(counter_total[32s])", [32.0_f64; 2]),
        ("deriv(counter_total[32s])", [1.0; 2]),
        ("predict_linear(counter_total[32s], 1)", [33.0, 65.0]),
    ] {
        let query = Engine::default()
            .compile(
                expression.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        for page_size in [1, 17, 1024] {
            let provider = FixtureProvider::new(64, page_size, 1);
            let (answer, stats) = collect(&query, &provider, range(32000, 64000, 32000));
            assert_eq!(
                floats(&answer.series[0]),
                [(32000, values[0].to_bits()), (64000, values[1].to_bits())],
                "{expression}"
            );
            assert_eq!(stats.statistics.samples.total_queryable_samples, 64);
            assert_eq!(stats.samples_fetched, 64, "{expression}");
            drop(answer);
            stats.assert_memory_released();
        }
    }
}

#[test]
fn overlapping_regressions_use_the_request_clock_with_a_source_offset() {
    let query = Engine::default()
        .compile(
            b"predict_linear(counter_total[3s] offset 1s, time())",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let provider = FixtureProvider::new(8, 17, 1);
    let (answer, stats) = collect(&query, &provider, range(5000, 9000, 2000));
    // At request tick T, the last source time is T-1s. The source value equals
    // its time, so the slope is 1, the intercept is T, and the horizon is T.
    assert_eq!(
        floats(&answer.series[0]),
        [
            (5000, 10.0_f64.to_bits()),
            (7000, 14.0_f64.to_bits()),
            (9000, 18.0_f64.to_bits())
        ]
    );
    assert_eq!(stats.statistics.samples.total_queryable_samples, 9);
    drop(answer);
    stats.assert_memory_released();
}

#[test]
fn windows_expire_counts_pairs_and_first_operands_across_gaps() {
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(
                [
                    1.0,
                    2.0,
                    f64::from_bits(STALE_NAN_BITS),
                    4.0,
                    5.0,
                    f64::from_bits(STALE_NAN_BITS),
                    2.0,
                    3.0,
                ][index],
            ),
        }
    }

    // At 6s, (2s, 6s] holds only 4s and 5s. Go functions.go:545–549,
    // 588–625 caps the 2s left gap at 0.5s and keeps the 1s right gap.
    // The unit slope gives 2.5 over the window and 2.5 / 4 per second.
    // The others span 3s plus a 1s left gap. At 7s and 8s the fall 5 -> 2
    // adds a reset correction of 5 to the raw difference of -2.
    for (name, values) in [
        ("irate", [1.0_f64; 5]),
        ("idelta", [2.0, 1.0, 1.0, -3.0, 1.0]),
        ("count_over_time", [3.0, 3.0, 2.0, 3.0, 3.0]),
        ("present_over_time", [1.0; 5]),
        // The markers at 3s and 6s cannot open or end a live interval.
        ("first_over_time", [1.0, 2.0, 4.0, 4.0, 5.0]),
        ("last_over_time", [4.0, 5.0, 5.0, 2.0, 3.0]),
        ("changes", [2.0, 2.0, 1.0, 2.0, 2.0]),
        ("resets", [0.0, 0.0, 0.0, 1.0, 1.0]),
        ("delta", [4.0, 4.0, 2.5, -8.0 / 3.0, -8.0 / 3.0]),
        ("increase", [4.0, 4.0, 2.5, 4.0, 4.0]),
        ("rate", [1.0, 1.0, 0.625, 1.0, 1.0]),
    ] {
        let query = Engine::default()
            .compile(
                format!("{name}(counter_total[4s])").as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        for page_size in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(8, page_size, 1);
            provider.series[0].source.sample = sample;
            let (answer, stats) = collect(&query, &provider, range(4000, 8000, 1000));
            let expected = values.map(f64::to_bits);
            assert_eq!(
                floats(&answer.series[0])
                    .iter()
                    .map(|point| point.1)
                    .collect::<Vec<_>>(),
                expected,
                "{name}"
            );
            // The five windows have 3, 3, 2, 3 and 3 live members. All eight
            // stored positions are visited once. The two stale markers add no credits.
            assert_eq!(stats.statistics.samples.total_queryable_samples, 14);
            assert_eq!(stats.statistics.samples.samples_read, 6);
            assert_eq!(stats.samples_fetched, 8);
            drop(answer);
            stats.assert_memory_released();
        }
    }

    // Three identical members contribute 1 each at 4s and 8s. The
    // overlapping schedule also sees 3 * 0.625 at 6s and two more
    // logical participations per member, with the same physical reads.
    let query = Engine::default()
        .compile(
            b"sum(rate(counter_total[4s]))",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for (step, units) in [(4000, 6), (2000, 8)] {
        let mut provider = FixtureProvider::new(8, 1, 3);
        for series in &mut provider.series {
            series.source.sample = sample;
        }
        let (answer, stats) = collect(&query, &provider, range(4000, 8000, step));
        let mut expected = vec![(4000, 3.0_f64.to_bits()), (8000, 3.0_f64.to_bits())];
        if step == 2000 {
            expected.insert(1, (6000, 1.875_f64.to_bits()));
        }
        assert_eq!(answer.series.len(), 1);
        assert_eq!(floats(&answer.series[0]), expected);
        assert_eq!(stats.statistics.samples.total_queryable_samples, 3 * units);
        assert_eq!(stats.statistics.samples.samples_read, 3 * 6);
        assert_eq!(stats.samples_fetched, 3 * 8);
        drop(answer);
        stats.assert_memory_released();
    }
}

#[test]
fn disjoint_numerical_windows_keep_live_nan_mixed_and_overflow_rules() {
    fn sample(index: usize) -> Sample {
        let value = match index {
            0 => SampleValue::Float(3.0),
            1 | 4 | 11 => SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            2 => SampleValue::Float(7.0),
            3 => SampleValue::FloatHistogram(Default::default()),
            5 => SampleValue::Float(4.0),
            6 => SampleValue::Float(f64::NAN),
            7 | 8 => SampleValue::Float(1.0),
            _ => SampleValue::Float(f64::MAX),
        };
        Sample {
            value,
            ..crate::testing::test_storage::counter(index)
        }
    }

    for (name, first, last) in [
        ("sum", 10.0, f64::INFINITY),
        ("avg", 5.0, f64::MAX),
        ("stdvar", 4.0, 0.0),
        ("stddev", 2.0, 0.0),
    ] {
        let query = Engine::default()
            .compile(
                format!("{name}_over_time(counter_total[3s])").as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let mut provider = FixtureProvider::new(12, 1, 1);
        provider.series[0].source.sample = sample;
        let (answer, stats, account) =
            collect_with_account(&query, &provider, range(3000, 12000, 3000));
        // (3, 7) have population variance 4. Only variance and deviation keep
        // the singleton float in the mixed window. The last mean avoids MAX + MAX.
        let mut points = floats(&answer.series[0]).into_iter();
        assert_eq!(points.next(), Some((3000, f64::to_bits(first))), "{name}");
        let note = if matches!(name, "stdvar" | "stddev") {
            assert_eq!(points.next(), Some((6000, 0.0_f64.to_bits())));
            AnnotationKind::HistogramIgnoredInMixedRange
        } else {
            AnnotationKind::MixedFloatsHistograms
        };
        assert_eq!(
            answer
                .annotations
                .iter()
                .map(|note| note.kind)
                .collect::<Vec<_>>(),
            [note]
        );
        let (time, bits) = points.next().unwrap();
        assert_eq!(time, 9000);
        assert!(f64::from_bits(bits).is_nan());
        assert_eq!(points.next(), Some((12000, last.to_bits())), "{name}");
        assert_eq!(points.next(), None);
        // Eight live floats plus one empty histogram weighing eleven units.
        let samples = stats.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (19, 19)
        );
        assert_eq!(stats.samples_fetched, 12);
        // The delivery snapshot still includes the mixed-window annotation.
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn disjoint_float_average_reads_gap_points_without_folding_or_replaying_them() {
    let query = Engine::default()
        .compile(
            b"avg_over_time(counter_total[2s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for page_size in [1, 17] {
        let provider = FixtureProvider::new(8, page_size, 1);
        let (answer, stats) = collect(&query, &provider, range(2000, 8000, 3000));
        // The open-left windows contain (1, 2), (4, 5), and (7, 8). The scan still
        // reaches 3 and 6 across the gaps, but they neither participate nor get replayed.
        assert_eq!(
            floats(&answer.series[0]),
            [
                (2000, 1.5_f64.to_bits()),
                (5000, 4.5_f64.to_bits()),
                (8000, 7.5_f64.to_bits()),
            ]
        );
        assert_eq!(stats.statistics.samples.total_queryable_samples, 6);
        assert_eq!(stats.statistics.samples.samples_read, 6);
        assert_eq!(stats.samples_fetched, 8);
        drop(answer);
        stats.assert_memory_released();
    }
}

#[test]
fn overlapping_executions_of_one_compiled_query_keep_their_own_driver_and_grid() {
    use std::{sync::mpsc, time::Duration};
    struct Paused<'a> {
        source: &'a FixtureProvider,
        entered: mpsc::SyncSender<()>,
        resume: mpsc::Receiver<()>,
    }
    impl Provider for Paused<'_> {
        type Query<'a>
            = crate::testing::test_storage::FixtureQuery<'a>
        where
            Self: 'a;
        fn open(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Query<'_>, StorageError> {
            self.entered.send(()).unwrap();
            self.resume.recv_timeout(Duration::from_secs(30)).unwrap();
            self.source.open(bounds, control)
        }
    }
    let engine = Engine::default();
    let q = engine
        .compile(
            b"avg_over_time(counter_total[4s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let source = FixtureProvider::new(12, 1, 1);
    let (entered, waiting) = mpsc::sync_channel(1);
    let (resume, paused) = mpsc::sync_channel(1);
    let private = std::thread::scope(|scope| {
        let query = &q;
        let p = Paused {
            source: &source,
            entered,
            resume: paused,
        };
        let pending = scope.spawn(move || {
            query
                .collect_reported(&p, range(4000, 6000, 1000), &Control::default())
                .result
                .unwrap()
        });
        waiting.recv_timeout(Duration::from_secs(30)).unwrap();
        let current = q
            .collect_reported(&source, range(8000, 8000, 1000), &Control::default())
            .result
            .unwrap();
        resume.send(()).unwrap();
        assert_eq!(floats(&current.series[0]), [(8000, 6.5_f64.to_bits())]);
        pending.join().unwrap()
    });
    assert_eq!(
        floats(&private.series[0]),
        [
            (4000, 2.5_f64.to_bits()),
            (5000, 3.5_f64.to_bits()),
            (6000, 4.5_f64.to_bits())
        ]
    );
    assert_eq!(engine.accounting.snapshot().peak_executions, 2);
    source.assert_closed();
}

fn sparse_counter(i: usize) -> Sample {
    Sample {
        time_ms: [0, 1000, 2000, 2500, 3000, 4000, 8500][i],
        start_time_ms: 0,
        value: SampleValue::Float(
            [
                99.,
                18_014_398_509_481_984.,
                0.,
                f64::from_bits(STALE_NAN_BITS),
                1.,
                0.,
                4.,
            ][i],
        ),
    }
}

#[test]
fn parsed_rate_preserves_reset_order_gaps_and_non_counter_info() {
    let engine = Engine::default();
    let control = Control::default();
    let q = engine
        .compile(b"abs(rate(m[4s]))", EngineOptions::default(), &control)
        .unwrap();
    let request = range(4000, 12_000, 2000);
    let provider = |size| {
        let mut p = FixtureProvider::new(7, size, 1);
        p.series[0].labels[0].1 = b"m".to_vec();
        p.series[0].source.sample = sparse_counter;
        p
    };
    for size in [1, 17, 1024] {
        let (answer, stats) = collect(&q, &provider(size), request);
        let points = floats(&answer.series[0]);
        assert_eq!(points[0], (4000, (1.0f64 / 3.0).to_bits()));
        assert!(points.iter().all(|(t, _)| *t < 8000));
        reference::check(&q, None, &answer, &stats);
    }
}

#[test]
fn moving_timestamp_folds_keep_sample_times_across_types_and_ties() {
    fn sample(index: usize) -> Sample {
        let value = match index {
            2 | 4 => SampleValue::FloatHistogram(Default::default()),
            3 => SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            5 => SampleValue::Float(f64::NAN),
            6 | 7 => SampleValue::Float(3.0),
            _ => SampleValue::Float(-0.0),
        };
        Sample {
            time_ms: (index as i64 - 4) * 1000,
            value,
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    let extrema = [
        Some(-3),
        Some(-3),
        None,
        None,
        Some(1),
        Some(2),
        Some(3),
        Some(3),
    ];
    for (name, expected, mixed_note) in [
        (
            "ts_of_first_over_time",
            [-4, -3, -2, 0, 0, 1, 2, 3].map(Some),
            false,
        ),
        (
            "ts_of_last_over_time",
            [0, -2, 0, 0, 1, 2, 3, 3].map(Some),
            false,
        ),
        ("ts_of_min_over_time", extrema, true),
        ("ts_of_max_over_time", extrema, true),
    ] {
        let query = Engine::default()
            .compile(
                format!("{name}(counter_total[2s])").as_bytes(),
                options,
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(8, 1, 1);
        provider.series[0].source.sample = sample;
        let (answer, obs) = collect(&query, &provider, range(-3000, 4000, 1000));
        let want: Vec<_> = expected
            .into_iter()
            .enumerate()
            .filter_map(|(i, v)| v.map(|s| ((i as i64 - 3) * 1000, (s as f64).to_bits())))
            .collect();
        assert_eq!(floats(&answer.series[0]), want, "{name}");
        assert!(
            !answer.series[0]
                .labels
                .0
                .iter()
                .any(|label| &*label.name == b"__name__")
        );
        assert_eq!(
            answer
                .annotations
                .iter()
                .map(|note| note.kind)
                .collect::<Vec<_>>(),
            if mixed_note {
                vec![AnnotationKind::HistogramIgnoredInMixedRange]
            } else {
                vec![]
            }
        );
        assert_eq!(obs.statistics.samples.total_queryable_samples, 53, "{name}");
        assert_eq!(obs.statistics.samples.samples_read, 27);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
    }
}

#[test]
fn moving_first_shares_a_selected_histogram_until_its_last_window_closes() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = match index {
            0 => (
                2000,
                SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                    count: 3.,
                    sum: 30.,
                    custom_values: Some(vec![1., 2., 3., 4.].into()),
                    ..Default::default()
                }),
            ),
            1 => (2500, SampleValue::Float(-0.0)),
            _ => (3500, SampleValue::Float(42.)),
        };
        Sample {
            time_ms,
            value,
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"first_over_time(counter_total[3s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(3, 1, 1);
    provider.series[0].source.sample = sample;
    let account = EngineAccounting::default().query();
    let report = query.collect_request_reported_in(
        &provider,
        range(2000, 5000, 1000).into(),
        &control,
        &account,
    );
    let answer = report.result.as_ref().unwrap();
    assert!(answer.annotations.is_empty());
    let points = &answer.series[0].points;
    assert_eq!(points.len(), 4);
    for (index, point) in points[..3].iter().enumerate() {
        assert_eq!(point.time_ms, 2000 + index as i64 * 1000);
        let OwnedValue::Histogram(value) = &point.value else {
            panic!("expected the first histogram");
        };
        assert_eq!(value.as_ref().sum, 30.);
        assert!(value.as_ref().custom_values.is_none());
    }
    assert_eq!(points[3].time_ms, 5000);
    assert!(matches!(points[3].value, OwnedValue::Float(v) if v.to_bits() == (-0.0f64).to_bits()));
    let stats = report.observations.statistics.samples;
    assert_eq!(
        (stats.total_queryable_samples, stats.samples_read),
        (44, 15)
    );
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();
}

#[test]
fn moving_last_owns_the_selected_histogram_across_ticks() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = match index {
            0 => (1000, SampleValue::Float(4.0)),
            1 => (
                2000,
                SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                    count: 3.0,
                    sum: 30.0,
                    custom_values: Some(vec![1., 2., 3., 4.].into()),
                    ..Default::default()
                }),
            ),
            2 => (3000, SampleValue::Float(f64::from_bits(STALE_NAN_BITS))),
            _ => (5000, SampleValue::Float(-0.0)),
        };
        Sample {
            time_ms,
            value,
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    for (expr, sum) in [
        ("last_over_time(counter_total[3s])", 30.0),
        ("last_over_time(counter_total[3s]) * 2", 60.0),
    ] {
        let query = Engine::default()
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = sample;
        let account = EngineAccounting::default().query();
        let report = query.collect_request_reported_in(
            &provider,
            range(2000, 5000, 1000).into(),
            &control,
            &account,
        );
        let answer = report.result.as_ref().unwrap();
        let points = &answer.series[0].points;
        assert_eq!(points.len(), 4);
        for (index, point) in points[..3].iter().enumerate() {
            assert_eq!(point.time_ms, 2000 + index as i64 * 1000);
            let OwnedValue::Histogram(histogram) = &point.value else {
                panic!("expected selected histogram");
            };
            assert_eq!(histogram.as_ref().sum, sum);
            assert!(histogram.as_ref().custom_values.is_none());
        }
        assert!(
            matches!(points[3].value, OwnedValue::Float(f) if f.to_bits() == (-0.0f64).to_bits())
        );
        assert!(answer.annotations.is_empty());
        let samples = report.observations.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (42, 15)
        );
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn mixed_moving_float_reductions_credit_histogram_only_ticks() {
    fn sample(index: usize) -> Sample {
        let value = match index {
            1 => SampleValue::Float(3.),
            4 => SampleValue::Float(-1.),
            5 => SampleValue::Float(7.),
            _ => SampleValue::FloatHistogram(Default::default()),
        };
        Sample {
            value,
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    for (name, expected) in [
        ("min_over_time", [3., 3., -1., -1.]),
        ("max_over_time", [3., 3., -1., 7.]),
        ("stdvar_over_time", [0., 0., 0., 16.]),
        ("stddev_over_time", [0., 0., 0., 4.]),
    ] {
        let query = Engine::default()
            .compile(
                format!("{name}(counter_total[2s])").as_bytes(),
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(6, 1, 1);
        provider.series[0].source.sample = sample;
        let account = EngineAccounting::default().query();
        let report = query.collect_request_reported_in(
            &provider,
            range(2000, 6000, 1000).into(),
            &control,
            &account,
        );
        let answer = report.result.as_ref().unwrap();
        let points: Vec<_> = [2000, 3000, 5000, 6000]
            .into_iter()
            .zip(expected)
            .map(|(tick, value): (_, f64)| (tick, value.to_bits()))
            .collect();
        assert_eq!(floats(&answer.series[0]), points, "{name}");
        assert_eq!(
            answer
                .annotations
                .iter()
                .map(|note| note.kind)
                .collect::<Vec<_>>(),
            [AnnotationKind::HistogramIgnoredInMixedRange]
        );
        let samples = report.observations.statistics.samples;
        // The histogram-only tick at 4000 contributes 22 units without an output point.
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (60, 36)
        );
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn moving_counts_keep_cardinality_and_histogram_weight_across_windows() {
    fn sample(index: usize) -> Sample {
        use crate::histogram::FloatHistogram;
        use crate::testing::samples::IntegerHistogram;
        let value = match index {
            // These unused bounds survive at an exact endpoint in the reference iterator.
            0 => SampleValue::FloatHistogram(FloatHistogram {
                custom_values: Some(vec![1., 2., 3., 4.].into()),
                ..Default::default()
            }),
            1 => SampleValue::IntegerHistogram(IntegerHistogram::default()),
            2 => SampleValue::Float(f64::NAN),
            _ => SampleValue::FloatHistogram(FloatHistogram {
                sum: f64::from_bits(STALE_NAN_BITS),
                ..Default::default()
            }),
        };
        Sample {
            time_ms: (index as i64 + 2) * 1000,
            start_time_ms: 0,
            value,
        }
    }

    for (function, values) in [
        ("count_over_time", [1., 2., 3., 2., 1.]),
        ("present_over_time", [1.; 5]),
    ] {
        let control = Control::default();
        let query = Engine::default()
            .compile(
                format!("{function}(counter_total[3s])").as_bytes(),
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = sample;
        let (answer, stats) = collect(&query, &provider, range(2000, 7000, 1000));
        let expected: Vec<_> = (2_i64..=6)
            .zip(values)
            .map(|(s, value): (_, f64)| (s * 1000, value.to_bits()))
            .collect();
        assert_eq!(floats(&answer.series[0]), expected);
        assert!(answer.annotations.is_empty());
        let samples = stats.statistics.samples;
        // The two histograms weigh 13 and 11. The ordinary NaN weighs one.
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (75, 25)
        );
        stats.assert_memory_released();
    }
}

#[test]
fn singletons_and_stale_points_have_separate_membership_and_read_counts() {
    fn counter(i: usize) -> Sample {
        let (time, value) = [
            (500, 10.),
            (1000, 14.),
            (1500, 2.),
            (2000, f64::from_bits(STALE_NAN_BITS)),
            (2500, 6.),
            (5000, 12.),
            (5500, 15.),
        ][i];
        Sample {
            time_ms: time,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    let engine = Engine::default();
    for function in [
        "min_over_time",
        "max_over_time",
        "count_over_time",
        "present_over_time",
        "last_over_time",
        "increase",
        "delta",
        "irate",
    ] {
        let q = engine
            .compile(
                format!("{function}(counter_total[2s])").as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let mut p = FixtureProvider::new(7, 1, 1);
        p.series[0].source.sample = counter;
        let (answer, stats) = collect(&q, &p, range(1000, 7000, 1000));
        let samples = stats.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (12, 6),
            "{function}"
        );
        let endpoints = matches!(function, "increase" | "delta" | "irate");
        assert_eq!(
            answer.series[0].points.len(),
            if endpoints { 4 } else { 7 },
            "{function}"
        );
        stats.assert_memory_released();
    }
}
