// SPDX-License-Identifier: GPL-3.0-or-later
//! Anchored and smoothed selectors and windows.
use super::*;

#[test]
fn fractional_anchored_and_smoothed_calls_share_physical_membership_and_arithmetic_clocks() {
    fn dense(index: usize) -> Sample {
        Sample {
            time_ms: 996 + index as i64,
            start_time_ms: 0,
            value: SampleValue::Float([4., 90., 5., 20., 23., 7., 11., 30.][index]),
        }
    }

    let engine = Engine::default();
    let mut provider = FixtureProvider::new(8, 1, 1);
    provider.series[0].source.sample = dense;
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    options.lookback_ms = 2;

    // At 1000 ms, 2.5 ms range + 0.5 ms offset puts the arithmetic start at 997.
    // The widened matrix admits 997 (value 90), so delta is 23 - 90 and three pairs change.
    for (function, modifier, expected) in [
        ("delta", "anchored", [-67.0f64, 2.0, -9.0]),
        ("delta", "smoothed", [-67.0f64, 2.0, -9.0]),
        ("changes", "anchored", [3.0f64; 3]),
    ] {
        for fixed in [false, true] {
            let at = if fixed { " @ 1" } else { "" };
            let expression =
                format!("{function}(counter_total[0.0025] {modifier} offset 0.0005{at})");
            let query = engine
                .compile(expression.as_bytes(), options, &Control::default())
                .unwrap();
            let (answer, _) = collect(&query, &provider, range(1000, 1002, 1));
            let expected = if fixed { [expected[0]; 3] } else { expected };
            assert_eq!(answer.series.len(), 1);
            let points: Vec<_> = expected
                .into_iter()
                .enumerate()
                .map(|(i, value)| (1000 + i as i64, value.to_bits()))
                .collect();
            assert_eq!(floats(&answer.series[0]), points, "{expression}");
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn extended_selectors_preserve_the_value_and_source_clocks() {
    fn sample(index: usize) -> Sample {
        let (time_ms, start_time_ms, value) = [
            (3500, 1000, 1.0),
            (4500, 2000, 4.0),
            (5500, 3000, 8.0),
            (7000, 4000, 16.0),
        ][index];
        Sample {
            time_ms,
            start_time_ms,
            value: SampleValue::Float(value),
        }
    }
    let engine = Engine::default();
    let mut options = EngineOptions {
        lookback_ms: 1000,
        start_timestamps: true,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    options.parser.experimental_functions = true;
    for (expression, first, second) in [
        ("counter_total anchored", 4.0_f64, 8.0_f64),
        ("timestamp(counter_total smoothed)", 4.5, 5.5),
        ("start_timestamp(counter_total smoothed)", 2.0, 3.0),
        ("timestamp(abs(counter_total anchored))", 5.0, 6.0),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options, &Control::default())
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = sample;
        let (result, observed) = collect(&query, &provider, range(5000, 6000, 1000));
        assert_eq!(
            floats(&result.series[0]),
            [(5000, first.to_bits()), (6000, second.to_bits())],
            "{expression}"
        );
        assert!(result.annotations.is_empty());
        assert_eq!(observed.statistics.samples.total_queryable_samples, 2);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        drop(result);
        observed.assert_memory_released();
    }
}

#[test]
fn sorting_a_smoothed_selector_keeps_its_child_notes_on_empty_rows() {
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions {
        lookback_ms: 3_000,
        ..Default::default()
    };
    options.parser.extended_range_selectors = true;
    for (selector, range_warning) in [("m smoothed", true), ("m @ 1 smoothed", false)] {
        let query = engine
            .compile(format!("sort({selector})").as_bytes(), options, &control)
            .unwrap();
        let mut provider = binary_provider(2, 1, &[b"m"]);
        provider.series[0].source.sample = |i| {
            if i == 0 {
                crate::testing::test_storage::counter(i)
            } else {
                zero_histogram(i)
            }
        };
        let (answer, cost, account) =
            collect_with_account(&query, &provider, range(1_000, 2_000, 1_000));
        // Both lookup spans contain the float at 1s and the histogram at 2s.
        assert!(answer.series.is_empty());
        assert_eq!(
            answer
                .annotations
                .iter()
                .filter(|n| n.kind == AnnotationKind::MixedFloatsHistograms)
                .count(),
            1
        );
        assert_eq!(
            answer
                .annotations
                .iter()
                .filter(|n| n.kind == AnnotationKind::SortInRangeQuery)
                .count(),
            usize::from(range_warning)
        );
        assert_eq!(cost.statistics.samples.total_queryable_samples, 0);
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn moving_smoothed_selectors_share_float_brackets_and_publish_on_the_request_clock() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [
            (4000, -99.),
            (4500, 4.),
            (5500, 8.),
            (6000, f64::from_bits(STALE_NAN_BITS)),
            (6500, 16.),
            (7500, 32.),
            (8000, f64::from_bits(STALE_NAN_BITS)),
        ][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let mut options = EngineOptions {
        lookback_ms: 1000,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    let query = Engine::default()
        .compile(
            b"counter_total smoothed offset -1s",
            options,
            &Control::default(),
        )
        .unwrap();
    let mut provider = FixtureProvider::new(7, 1, 1);
    provider.series[0].source.sample = sample;
    let (result, observed) = collect(&query, &provider, range(4000, 6000, 500));
    assert_eq!(
        floats(&result.series[0]),
        [
            (4000, 6.0_f64),
            (4500, 8.),
            (5000, 12.),
            (5500, 16.),
            (6000, 24.)
        ]
        .map(|(time, value)| (time, value.to_bits()))
    );
    assert!(result.annotations.is_empty());
    assert_eq!(observed.statistics.samples.total_queryable_samples, 0);
    // Four live inputs at 4.5, 5.5, 6.5 and 7.5 seconds bracket the centers.
    assert_eq!(observed.statistics.samples.samples_read, 4);
    assert_eq!(
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed),
        1
    );
    drop(result);
    observed.assert_memory_released();
}

#[test]
fn smoothed_selector_interpolates_once_on_its_source_clock() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [(4000, 100.), (4500, 4.), (5500, 8.), (6000, 100.)][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let engine = Engine::default();
    let mut options = EngineOptions {
        lookback_ms: 1000,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    for (expression, request, times, expected) in [
        (
            "counter_total smoothed",
            QueryRequest::Instant { time_ms: 5000 },
            vec![5000],
            6.0_f64,
        ),
        (
            "abs(counter_total @ 5 smoothed)",
            range(7000, 9000, 1000),
            vec![7000, 8000, 9000],
            6.0,
        ),
        (
            "timestamp(abs(counter_total smoothed))",
            QueryRequest::Instant { time_ms: 5000 },
            vec![5000],
            5.0,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options, &Control::default())
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = sample;
        let (result, observed) = collect(&query, &provider, request);
        let points = times
            .into_iter()
            .map(|t| (t, expected.to_bits()))
            .collect::<Vec<_>>();
        assert_eq!(floats(&result.series[0]), points);
        assert!(result.annotations.is_empty());
        assert_eq!(observed.statistics.samples.total_queryable_samples, 0);
        assert_eq!(observed.statistics.samples.samples_read, 3);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        drop(result);
        observed.assert_memory_released();
    }
}

#[test]
fn smoothed_native_selector_reads_the_widened_population_once() {
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions {
        lookback_ms: 1000,
        ..Default::default()
    };
    options.parser.extended_range_selectors = true;
    let mut provider = FixtureProvider::new(4, 1, 1);
    provider.series[0].source.sample = |index| {
        let (time_ms, count) = [(4000, 100.), (4500, 4.), (5500, 8.), (6000, 100.)][index];
        Sample {
            time_ms,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count,
                zero_count: count,
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    };
    for (expression, header) in [
        ("counter_total smoothed", false),
        ("histogram_count(counter_total smoothed)", true),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options, &control)
            .unwrap();
        let (result, observed) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 5000 });
        let count = match (&result.series[0].points[0].value, header) {
            (OwnedValue::Float(count), true) => *count,
            (OwnedValue::Histogram(histogram), false) => histogram.as_ref().count,
            _ => panic!("expected native interpolation"),
        };
        // Smoothing admits (4s, 6s], so only the 4.5s, 5.5s and 6s positions
        // are fetched. At 5s, the bracketing counts 4 and 8 give 6.
        assert_eq!(count, 6.0);
        assert_eq!(observed.statistics.samples.total_queryable_samples, 0);
        assert_eq!(observed.samples_fetched, 3);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn disjoint_native_extensions_release_each_member_without_replay() {
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions {
        lookback_ms: 2000,
        ..Default::default()
    };
    options.parser.extended_range_selectors = true;
    let mut provider = FixtureProvider::new(24, 1, 1);
    provider.series[0].source.sample = |index| {
        let count = (index + 1) as f64;
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count,
                zero_count: count,
                sum: count,
                // Inactive custom bounds are discarded before a nonterminal
                // exponential point is charged (matrixIterSlice's copy).
                custom_values: (index == 2).then(|| vec![1., 2.].into()),
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    };
    // At 10s the anchored read covers (0,10] and smoothing covers (0,12].
    // The vector alone spans (8,12]. Each second adds one count. At the
    // physical width the next window begins exactly where the first ends.
    for (expr, width, expected) in [
        ("rate(counter_total[8s] anchored)", 10, [1.0, 1.0]),
        ("increase(counter_total[8s] smoothed)", 12, [8.0, 8.0]),
        ("delta(counter_total[8s] smoothed)", 12, [8.0, 8.0]),
        ("counter_total smoothed", 4, [10.0, 14.0]),
    ] {
        for expression in [expr.to_string(), format!("histogram_count({expr})")] {
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            let step = width * 1000;
            for (request, ticks) in [
                (QueryRequest::Instant { time_ms: 10000 }, 1),
                (range(10000, 10000 + step, step), 2),
            ] {
                let (answer, work) = collect(&query, &provider, request);
                let points = &answer.series[0].points;
                assert_eq!(points.len(), ticks);
                for (point, expected) in points.iter().zip(expected) {
                    let count = match &point.value {
                        OwnedValue::Float(value) => *value,
                        OwnedValue::Histogram(value) => value.as_ref().count,
                    };
                    assert_eq!(count, expected, "{expression}");
                }
                let delivered = width as u64 * ticks as u64;
                assert_eq!(work.samples_fetched, delivered, "{expression}");
                // Go charges 176 / 16 units per empty native histogram.
                // Smoothed vector selectors have no logical matrix credit.
                let stats = work.statistics.samples;
                if width == 4 {
                    assert_eq!(stats.total_queryable_samples, 0, "{expression}");
                } else {
                    assert_eq!(
                        stats.total_queryable_samples,
                        11 * delivered,
                        "{expression}"
                    );
                    assert_eq!(stats.samples_read, 11 * delivered, "{expression}");
                }
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn smoothed_native_validation_stops_at_the_selected_right_neighbor_on_error() {
    use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};
    let mut provider = FixtureProvider::new(3, 1, 1);
    provider.series[0].source.sample = |index| {
        let histogram = if index == 2 {
            FloatHistogram::default()
        } else {
            FloatHistogram {
                schema: CUSTOM_BUCKETS_SCHEMA,
                count: 1.,
                positive_spans: Some(
                    vec![Span {
                        offset: -(index as i32),
                        length: 1,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.].into()),
                custom_values: Some(vec![1. + index as f64].into()),
                ..Default::default()
            }
        };
        Sample {
            time_ms: [2000, 11000, 12000][index],
            value: SampleValue::FloatHistogram(histogram),
            start_time_ms: 0,
        }
    };
    let control = Control::default();
    let mut options = EngineOptions {
        lookback_ms: 2000,
        ..Default::default()
    };
    options.parser.extended_range_selectors = true;
    let engine = Engine::default();
    let query = engine
        .compile(b"delta(counter_total[8s] smoothed)", options, &control)
        .unwrap();
    // At 10s the custom buckets at 2s and 11s must be reconciled. The negative
    // index at 11s fails before the exponential histogram at 12s can intervene.
    let report = query.collect_reported(
        &provider,
        QueryRequest::Instant { time_ms: 10000 },
        &control,
    );
    assert!(
        matches!(&report.result,
        Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(msg)))
            if msg.ends_with(b"index out of range [-1]")),
        "{:?}",
        report.result
    );
    provider.assert_closed();
}

#[test]
fn stored_extended_rates_keep_boundary_resets_in_reference_order() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [
            (2000, 1000.),
            (6500, 100.),
            (7500, 5.),
            (9000, 80.),
            (11000, 20.),
            (15000, 50.),
        ][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let mut options = EngineOptions {
        lookback_ms: 5000,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    let control = Control::default();
    for (modifier, increase, delta, members) in [
        ("anchored", 80.0_f64, -20.0_f64, 3_u64),
        ("smoothed", 87.5_f64, -2.5_f64, 5_u64),
    ] {
        for (function, value) in [
            ("increase", increase),
            ("delta", delta),
            ("rate", increase / 3.),
        ] {
            for (fixed, request, ticks) in [
                ("", QueryRequest::Instant { time_ms: 10000 }, 1_u64),
                (" @ 8 offset -2s", range(18000, 21000, 1000), 4_u64),
            ] {
                let expression = format!("{function}(counter_total[3s] {modifier}{fixed})");
                let compiled = Engine::default()
                    .compile(expression.as_bytes(), options, &control)
                    .unwrap();
                let mut data = FixtureProvider::new(6, 1, 1);
                data.series[0].source.sample = sample;
                let (result, observed) = collect(&compiled, &data, request);
                assert_eq!(result.series.len(), 1);
                let results = floats(&result.series[0]);
                assert_eq!(results.len(), ticks as usize);
                assert!(
                    results.iter().all(|(_, bits)| *bits == value.to_bits()),
                    "{expression}: {results:?}"
                );
                assert!(result.annotations.is_empty());
                assert_eq!(
                    observed.statistics.samples.total_queryable_samples,
                    members * ticks
                );
                assert_eq!(observed.statistics.samples.samples_read, members);
                assert_eq!(
                    data.series[0]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    1
                );
                drop(result);
                observed.assert_memory_released();
            }
        }
    }
}

#[test]
fn moving_smoothed_rates_complete_on_the_widened_clock_and_share_a_bracket() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [
            (5700, 9.0),
            (6500, 3.0),
            (7100, 5.0),
            (7900, 4.0),
            (8200, 2.0),
            (9250, 8.0),
            (10000, 11.0),
            (10750, 3.0),
            (11300, 7.0),
            (11500, 2.0),
        ][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    let mut options = EngineOptions {
        lookback_ms: 1000,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    let compiled = Engine::default()
        .compile(b"increase(counter_total[2s] smoothed)", options, &control)
        .unwrap();
    let mut provider = FixtureProvider::new(10, 1, 1);
    provider.series[0].source.sample = sample;
    let (answer, work) = collect(&compiled, &provider, range(8000, 10500, 2500));
    // The sample at 8200 is the first tick's right bracket and the second tick's left bracket.
    assert_eq!(
        floats(&answer.series[0]),
        [
            (8000, 0x4021_1555_5555_5555),
            (10500, 0x4022_9249_2492_4924)
        ]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 12);
    // The two widened windows cover every input from 5700 through 11500 ms.
    assert_eq!(work.statistics.samples.samples_read, 10);
    assert_eq!(work.samples_fetched, 10);
    assert_eq!(
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed),
        1
    );
    drop(answer);
    work.assert_memory_released();
}

#[test]
fn anchored_windows_do_not_publish_before_the_first_sample() {
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    let query = engine
        .compile(b"increase(counter_total[2s] anchored)", options, &control)
        .unwrap();
    let provider = FixtureProvider::new(3, 17, 1);
    let request = range(0, 5000, 1000);
    let (answer, observations) = collect(&query, &provider, request);
    reference::check(&query, None, &answer, &observations);
    observations.assert_memory_released();
    provider.assert_closed();
}

#[test]
fn moving_anchored_transitions_expire_a_shared_predecessor_at_each_ticks_left_edge() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [
            (0, 9.0),
            (2000, f64::from_bits(STALE_NAN_BITS)),
            (4000, 2.0),
        ][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let engine = Engine::default();
    for (width, lookback, last, expected, units) in [
        (
            "3s",
            2000,
            7000,
            vec![(4000, 1.0_f64), (5000, 0.), (6000, 0.)],
            5,
        ),
        ("2s", 3000, 6000, vec![(4000, 1.0_f64), (5000, 0.)], 4),
    ] {
        let mut options = EngineOptions {
            lookback_ms: lookback,
            ..EngineOptions::default()
        };
        options.parser.extended_range_selectors = true;
        for name in ["changes", "resets"] {
            let query = engine
                .compile(
                    format!("{name}(counter_total[{width}] anchored)").as_bytes(),
                    options,
                    &Control::default(),
                )
                .unwrap();
            let mut provider = FixtureProvider::new(3, 1, 1);
            provider.series[0].source.sample = sample;
            let (answer, cost) = collect(&query, &provider, range(4000, last, 1000));
            assert_eq!(
                floats(&answer.series[0]),
                expected
                    .iter()
                    .map(|(t, v)| (*t, v.to_bits()))
                    .collect::<Vec<_>>()
            );
            assert_eq!(cost.statistics.samples.total_queryable_samples, units);
            // The live predecessor at 0s and the interior at 4s are each read once.
            assert_eq!(cost.statistics.samples.samples_read, 2);
            // The one intervening stale marker is delivered but contributes no units.
            assert_eq!(cost.samples_fetched, 3);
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
}

#[test]
fn anchored_transitions_count_the_widened_matrix_and_compare_only_its_last_baseline() {
    fn sample(i: usize) -> Sample {
        let (seconds, value) = [
            (2, 1.),
            (4, 100.),
            (5, 0.),
            (7, 10.),
            (8, 8.),
            (9, 20.),
            (10, 2.),
        ][i];
        Sample {
            time_ms: seconds * 1000,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(i)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut options = EngineOptions {
        lookback_ms: 5000,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    for (name, expected) in [("changes", 3.0_f64), ("resets", 2.)] {
        for (modifier, request, ticks) in [
            ("", QueryRequest::Instant { time_ms: 10000 }, 1),
            (" @ 12 offset 2s", range(1000, 4000, 1000), 4),
        ] {
            let query = engine
                .compile(
                    format!("{name}(counter_total[3s] anchored{modifier})").as_bytes(),
                    options,
                    &control,
                )
                .unwrap();
            for (count, members, productive) in [(7, 6, true), (4, 3, false)] {
                let mut data = FixtureProvider::new(count, 1, 1);
                data.series[0].source.sample = sample;
                let (result, observed) = collect(&query, &data, request);
                assert_eq!(result.series.len(), usize::from(productive));
                if productive {
                    assert_eq!(result.series[0].points.len(), ticks);
                    assert!(
                        floats(&result.series[0])
                            .iter()
                            .all(|(_, bits)| *bits == expected.to_bits())
                    );
                }
                assert!(result.annotations.is_empty());
                assert_eq!(
                    observed.statistics.samples.total_queryable_samples,
                    members * ticks as u64
                );
                assert_eq!(observed.statistics.samples.samples_read, members);
                assert_eq!(
                    data.series[0]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    1
                );
                drop(result);
                observed.assert_memory_released();
            }
        }
    }
}
