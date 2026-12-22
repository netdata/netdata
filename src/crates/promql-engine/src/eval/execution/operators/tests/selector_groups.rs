// SPDX-License-Identifier: GPL-3.0-or-later
//! Aggregations of a selector or of a window: groups, reads and failures.
use super::*;

fn nan_counter(_: usize) -> Sample {
    Sample {
        time_ms: 1000,
        start_time_ms: 0,
        value: SampleValue::Float(f64::NAN),
    }
}

#[test]
fn grouped_raw_selector_without_preserves_labels_and_sum() {
    let query = Engine::default()
        .compile(
            b"sum without(instance)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let provider = FixtureProvider::new(4, 1, 2);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
    assert_eq!(answer.series.len(), 1);
    assert_eq!(floats(&answer.series[0]), [(4000, 8f64.to_bits())]);
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .any(|label| { &label.name[..] == b"job" && &label.value[..] == b"worker" })
    );
    assert!(
        !answer.series[0]
            .labels
            .0
            .iter()
            .any(|label| { &label.name[..] == b"instance" })
    );
    observations.assert_memory_released();
}

#[test]
fn grouped_raw_selector_by_name_preserves_the_metric_label() {
    let query = Engine::default()
        .compile(
            b"sum by(__name__)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let provider = FixtureProvider::new(4, 1, 2);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
    assert_eq!(answer.series.len(), 1);
    assert_eq!(floats(&answer.series[0]), [(4000, 8f64.to_bits())]);
    assert!(
        answer.series[0].labels.0.iter().any(|label| {
            &label.name[..] == b"__name__" && &label.value[..] == b"counter_total"
        })
    );
    observations.assert_memory_released();
}

#[test]
fn grouped_raw_selector_groups_on_explicit_metadata() {
    let query = Engine::default()
        .compile(
            b"sum by(__type__,__unit__)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut provider = FixtureProvider::new(4, 1, 2);
    for series in &mut provider.series {
        series
            .labels
            .push((b"__type__".to_vec(), b"counter".to_vec()));
        series
            .labels
            .push((b"__unit__".to_vec(), b"request".to_vec()));
        series.labels.sort_by(|a, b| a.0.cmp(&b.0));
    }
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
    assert_eq!(answer.series.len(), 1);
    assert_eq!(floats(&answer.series[0]), [(4000, 8f64.to_bits())]);
    for (name, value) in [(b"__type__", b"counter"), (b"__unit__", b"request")] {
        assert!(
            answer.series[0]
                .labels
                .0
                .iter()
                .any(|label| { &label.name[..] == name && &label.value[..] == value })
        );
    }
    observations.assert_memory_released();
}

#[test]
fn grouped_raw_selector_admits_a_label_only_matcher() {
    let query = Engine::default()
        .compile(
            br#"sum({job="worker"})"#,
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let provider = FixtureProvider::new(4, 1, 2);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
    assert_eq!(answer.series.len(), 1);
    assert!(answer.series[0].labels.0.is_empty());
    assert_eq!(floats(&answer.series[0]), [(4000, 8f64.to_bits())]);
    observations.assert_memory_released();
}

#[test]
fn grouped_raw_selector_mixed_input_publishes_the_go_warning() {
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum by(job)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[1].source.sample = |_| Sample {
        time_ms: 1000,
        start_time_ms: 0,
        value: SampleValue::FloatHistogram(Default::default()),
    };
    let output = EngineAccounting::default();
    let output_query = output.query();
    let mut sink = Collector::new(&output_query);
    let report = query.execute_reported(
        &provider,
        QueryRequest::Instant { time_ms: 1000 },
        &Control::default(),
        &mut sink,
    );
    report.result.as_ref().unwrap();
    provider.assert_closed();
    let answer = sink.take().unwrap();
    assert!(answer.series.is_empty());
    assert_eq!(answer.annotations.len(), 1);
    assert_eq!(
        answer.annotations.iter().next().unwrap().kind,
        AnnotationKind::MixedFloatsHistogramsAggregation
    );
    drop((answer, report, sink, query));
    output_query.snapshot().assert_memory_released();
    drop(output_query);
    output.snapshot().assert_memory_released();
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn a_raw_sum_retains_one_groups_buckets_when_all_members_carry() {
    fn histogram<const N: usize>(_: usize) -> Sample {
        Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: N as f64,
                sum: N as f64,
                positive_spans: Some(
                    vec![crate::histogram::Span {
                        offset: 0,
                        length: N as u32,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0; N].into()),
                ..Default::default()
            }),
        }
    }

    fn peak<const N: usize>() -> u64 {
        let engine = Engine::default();
        let query = engine
            .compile(
                b"sum(counter_total)",
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 64);
        for series in &mut provider.series {
            series.source.sample = histogram::<N>;
        }
        let (answer, observations) = collect(&query, &provider, range(1000, 3000, 1000));
        assert_eq!(answer.series.len(), 1);
        assert_eq!(answer.series[0].points.len(), 3);
        for point in &answer.series[0].points {
            let OwnedValue::Histogram(sum) = &point.value else {
                panic!("expected histogram sum")
            };
            assert_eq!(sum.as_ref().count, (64 * N) as f64);
        }
        let peak = observations.memory[MemoryKind::Workspace as usize].peak;
        drop((answer, query));
        observations.assert_memory_released();
        engine.accounting.snapshot().assert_memory_released();
        peak
    }

    // One group may own its running sum, compensation and arithmetic temporaries.
    // Its 64 source histograms belong to their respective storage cursors.
    let (small, large) = (peak::<8>(), peak::<160>());
    assert!(
        large <= small + 8 * (160 - 8) * 8,
        "eight buckets {small}, 160 buckets {large}"
    );
}

#[test]
fn raw_sum_borrows_exact_hits_and_replays_only_live_carried_histograms() {
    fn histogram(index: usize) -> Sample {
        Sample {
            time_ms: [1000, 4000][index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 1.0,
                sum: 3.0,
                ..Default::default()
            }),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(b"sum(counter_total)", EngineOptions::default(), &control)
        .unwrap();
    for page in [1, 17] {
        let mut provider = FixtureProvider::new(2, page, 1);
        provider.series[0].source.sample = histogram;
        provider.series[0].source.fail_window_ms = Some(1000);
        provider.series[0].source.failure_message = Some(b"injected replay failure");
        let mut sink = Transaction::default();
        let report =
            query.execute_reported(&provider, range(1000, 2000, 1000), &control, &mut sink);
        assert!(
            matches!(report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(ref message)))) if message.as_ref() == b"injected replay failure"),
            "page {page}, outcome {:?}, provisional {}",
            report.result,
            sink.points
        );
        assert_eq!((sink.points, sink.commits, sink.aborts), (1, 0, 1));
        assert!(report.annotations.is_empty());
        provider.assert_closed();
        assert_eq!(
            report.observations.memory[MemoryKind::BorrowedView as usize].current,
            0
        );
        drop(report);

        // A stale marker terminates the first run. A later exact hit starts a fresh one.
        let mut stale = FixtureProvider::new(3, page, 1);
        stale.series[0].source.sample = |index| match index {
            0 => histogram(0),
            1 => Sample {
                time_ms: 2000,
                start_time_ms: 0,
                value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            },
            _ => histogram(1),
        };
        stale.series[0].source.fail_window_ms = Some(1000);
        let (answer, observations) = collect(&query, &stale, range(1000, 4000, 1000));
        assert_eq!(
            answer.series[0]
                .points
                .iter()
                .map(|p| p.time_ms)
                .collect::<Vec<_>>(),
            [1000, 4000]
        );
        drop(answer);
        observations.assert_memory_released();
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_raw_selector_typed_sum_preserves_the_histogram() {
    let query = Engine::default()
        .compile(
            b"sum by(job)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(2, page, 1);
        provider.series[0].source.sample = |index| Sample {
            time_ms: if index == 0 { 1000 } else { 4000 },
            start_time_ms: if index == 0 { 500 } else { 3500 },
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: (index + 1) as f64,
                sum: (3 * (index + 1)) as f64,
                ..Default::default()
            }),
        };
        let (answer, observations) = collect(&query, &provider, range(1000, 5000, 1000));
        assert_eq!(answer.series.len(), 1, "page {page}");
        assert_eq!(answer.series[0].points.len(), 5, "page {page}");
        for (index, point) in answer.series[0].points.iter().enumerate() {
            let OwnedValue::Histogram(value) = &point.value else {
                panic!("expected a native histogram")
            };
            let value = value.as_ref();
            let selected = if index < 3 { 1 } else { 2 };
            assert_eq!(
                (value.count.to_bits(), value.sum.to_bits()),
                (
                    (selected as f64).to_bits(),
                    ((3 * selected) as f64).to_bits()
                ),
                "page {page} tick {index}"
            );
        }
        observations.assert_memory_released();
    }
}

#[test]
fn raw_count_and_group_cover_fixed_moving_and_metadata_clocks() {
    let control = Control::default();
    let engine = Engine::default();
    for (operator, value) in [("count", 2.0_f64), ("group", 1.0)] {
        for grouping in ["by(job)", "without(instance)", "by(__type__,__unit__)"] {
            let expression = format!("{operator} {grouping} (counter_total)");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(4, 1, 2);
            for series in &mut provider.series {
                series
                    .labels
                    .push((b"__type__".to_vec(), b"counter".to_vec()));
                series
                    .labels
                    .push((b"__unit__".to_vec(), b"requests".to_vec()));
                series.labels.sort_by(|a, b| a.0.cmp(&b.0));
            }
            let (answer, observations) =
                collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
            assert_eq!(answer.series.len(), 1, "{expression}");
            assert_eq!(
                floats(&answer.series[0]),
                [(4000, value.to_bits())],
                "{expression}"
            );
            assert_eq!(observations.statistics.samples.samples_read, 2);
            observations.assert_memory_released();
            provider.assert_closed();
        }

        let expression = format!("{operator} by(job)(counter_total @ 2)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(4, 17, 2);
        let (answer, observations) = collect(&query, &provider, range(3000, 5000, 1000));
        assert_eq!(answer.series.len(), 1);
        assert_eq!(
            floats(&answer.series[0]),
            [3000, 4000, 5000].map(|time| (time, value.to_bits()))
        );
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        let short_provider = FixtureProvider::new(4, 17, 2);
        let (short_answer, short_observations) =
            collect(&query, &short_provider, range(3000, 3000, 1000));
        assert_eq!(floats(&short_answer.series[0]), [(3000, value.to_bits())]);
        assert_eq!(
            short_observations
                .statistics
                .samples
                .total_queryable_samples,
            2
        );
        assert_eq!(
            short_observations.statistics.samples.samples_read,
            observations.statistics.samples.samples_read
        );
        observations.assert_memory_released();
        short_observations.assert_memory_released();
        provider.assert_closed();
        short_provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_count_and_group_preserve_mixed_membership_and_failure_order() {
    let control = Control::default();
    let engine = Engine::default();
    for operator in ["count", "group"] {
        let expression = format!("{operator} by(job)(counter_total)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 2);
        provider.series[1].source.sample = |_| Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(Default::default()),
        };
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
        let expected: f64 = if operator == "count" { 2.0 } else { 1.0 };
        assert_eq!(floats(&answer.series[0]), [(1000, expected.to_bits())]);
        assert!(answer.annotations.is_empty());
        observations.assert_memory_released();
        provider.assert_closed();

        for failing in [0, 1] {
            for fixed in [false, true] {
                let expression = if fixed {
                    format!("{operator} by(job)(counter_total @ 2)")
                } else {
                    format!("{operator} by(job)(counter_total)")
                };
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let mut provider = FixtureProvider::new(2, 1, 2);
                provider.series[failing].source.failure_message = if failing == 0 {
                    Some(b"count/group member a")
                } else {
                    Some(b"count/group member b")
                };
                provider.series[failing].source.fail_page = Some(0);
                let mut sink = Transaction::default();
                let report =
                    query.execute_reported(&provider, range(1000, 2000, 1000), &control, &mut sink);
                let expected = if failing == 0 {
                    b"count/group member a".as_slice()
                } else {
                    b"count/group member b".as_slice()
                };
                assert!(matches!(
                    &report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message))))
                        if &message[..] == expected
                ));
                assert_eq!((sink.commits, sink.aborts), (0, 1));
                provider.assert_closed();
                report.assert_retained_callback_error_memory();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_min_and_max_cover_moving_fixed_and_nan_values() {
    let control = Control::default();
    let engine = Engine::default();
    for (operator, moving_expected, fixed_expected) in
        [("min", 4.0_f64, 2.0_f64), ("max", 8.0_f64, 4.0_f64)]
    {
        let expression = format!("{operator} by(job)(counter_total)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        provider.series[1].source.sample = doubled_counter;
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
        assert_eq!(
            floats(&answer.series[0]),
            [(4000, moving_expected.to_bits())],
            "{expression}"
        );
        observations.assert_memory_released();
        provider.assert_closed();

        for (first_nan, second_nan) in [(true, false), (false, true), (true, true)] {
            let mut provider = FixtureProvider::new(1, 1, 2);
            for (series, nan) in provider.series.iter_mut().zip([first_nan, second_nan]) {
                series.source.sample = if nan { nan_counter } else { two_counter };
            }
            let (answer, observations) =
                collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
            let expected = if first_nan && second_nan {
                f64::NAN.to_bits()
            } else {
                2f64.to_bits()
            };
            assert_eq!(floats(&answer.series[0]), [(1000, expected)]);
            observations.assert_memory_released();
            provider.assert_closed();
        }

        let expression = format!("{operator} by(job)(counter_total @ 2)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 17, 2);
        provider.series[1].source.sample = doubled_counter;
        let (answer, observations) = collect(&query, &provider, range(3000, 5000, 1000));
        assert_eq!(
            floats(&answer.series[0]),
            [3000, 4000, 5000].map(|time| (time, fixed_expected.to_bits())),
            "{expression}"
        );
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_stddev_and_stdvar_cover_moving_fixed_and_nonfinite_values() {
    let control = Control::default();
    let engine = Engine::default();
    for (operator, moving_expected, fixed_expected) in
        [("stddev", 2.0_f64, 1.0_f64), ("stdvar", 4.0_f64, 1.0_f64)]
    {
        let expression = format!("{operator} by(job)(counter_total)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        provider.series[1].source.sample = doubled_counter;
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
        assert_eq!(
            floats(&answer.series[0]),
            [(4000, moving_expected.to_bits())],
            "{expression}"
        );
        observations.assert_memory_released();
        provider.assert_closed();

        let mut provider = FixtureProvider::new(1, 1, 2);
        provider.series[0].source.sample = nan_counter;
        provider.series[1].source.sample = two_counter;
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
        let [(time, value)] = floats(&answer.series[0])[..] else {
            panic!("expected one spread result")
        };
        assert_eq!(time, 1000);
        assert!(f64::from_bits(value).is_nan(), "{expression}");
        observations.assert_memory_released();
        provider.assert_closed();

        let expression = format!("{operator} by(job)(counter_total @ 2)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 17, 2);
        provider.series[1].source.sample = doubled_counter;
        let (answer, observations) = collect(&query, &provider, range(3000, 5000, 1000));
        assert_eq!(
            floats(&answer.series[0]),
            [3000, 4000, 5000].map(|time| (time, fixed_expected.to_bits())),
            "{expression}"
        );
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_extrema_and_spread_ignore_histograms_and_warn_on_mixed_inputs() {
    let control = Control::default();
    let engine = Engine::default();
    for (operator, token, float_result) in [
        ("min", TokenKind::MIN, 1.0_f64),
        ("max", TokenKind::MAX, 1.0_f64),
        ("stddev", TokenKind::STDDEV, 0.0_f64),
        ("stdvar", TokenKind::STDVAR, 0.0_f64),
    ] {
        for fixed in [false, true] {
            let modifier = if fixed { " @ 1" } else { "" };
            let expression = format!("{operator} by(job)(counter_total{modifier})");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let request = if fixed {
                range(1000, 2000, 1000)
            } else {
                QueryRequest::Instant { time_ms: 1000 }
            };

            let mut provider = FixtureProvider::new(1, 1, 2);
            for series in &mut provider.series {
                series.source.sample = |_| Sample {
                    time_ms: 1000,
                    start_time_ms: 0,
                    value: SampleValue::FloatHistogram(Default::default()),
                };
            }
            let (answer, _observations, output) = collect_with_account(&query, &provider, request);
            assert!(answer.series.is_empty(), "{expression}");
            assert_eq!(answer.annotations.len(), 1, "{expression}");
            assert_eq!(
                answer.annotations.iter().next().unwrap().kind,
                AnnotationKind::HistogramIgnoredInAggregation(token)
            );
            drop(answer);
            output.snapshot().assert_memory_released();
            provider.assert_closed();

            let mut provider = FixtureProvider::new(1, 1, 2);
            provider.series[1].source.sample = |_| Sample {
                time_ms: 1000,
                start_time_ms: 0,
                value: SampleValue::FloatHistogram(Default::default()),
            };
            let (answer, _observations, output) = collect_with_account(&query, &provider, request);
            let expected = if fixed {
                vec![
                    (1000, float_result.to_bits()),
                    (2000, float_result.to_bits()),
                ]
            } else {
                vec![(1000, float_result.to_bits())]
            };
            assert_eq!(floats(&answer.series[0]), expected, "{expression}");
            assert_eq!(answer.annotations.len(), 1, "{expression}");
            assert_eq!(
                answer.annotations.iter().next().unwrap().kind,
                AnnotationKind::HistogramIgnoredInAggregation(token)
            );
            drop(answer);
            output.snapshot().assert_memory_released();
            provider.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

fn check_fixed_group_window(request: QueryRequest, times: &[i64]) {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum by (__name__) (rate(counter_total[3s] @ 4))",
            EngineOptions {
                delayed_name_removal: true,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(4, 1, 1);
    let (answer, cost) = collect(&query, &provider, request);
    // At @4 the interval (1s, 4s] contains 2, 3, 4. The counter rises by one per second.
    assert_eq!(answer.series.len(), 1);
    assert!(answer.series[0].labels.0.is_empty());
    assert!(
        floats(&answer.series[0])
            .into_iter()
            .eq(times.iter().map(|t| (*t, 1f64.to_bits())))
    );
    assert!(answer.annotations.is_empty());
    let stats = cost.statistics.samples;
    assert_eq!(
        (stats.total_queryable_samples, stats.samples_read),
        (3 * times.len() as u64, 3)
    );
    assert_eq!(
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed),
        1
    );
    drop((answer, query));
    cost.assert_memory_released();
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn fixed_group_window_closes_exact_endpoint_once() {
    check_fixed_group_window(QueryRequest::Instant { time_ms: 4_000 }, &[4_000]);
    check_fixed_group_window(range(0, 2_000, 1_000), &[0, 1_000, 2_000]);
}

#[test]
fn fixed_group_window_bounds_use_lookup_before_late_requests() {
    check_fixed_group_window(range(8_500, 10_500, 1_000), &[8_500, 9_500, 10_500]);
    check_fixed_group_window(range(6_000, 8_000, 1_000), &[6_000, 7_000, 8_000]);
}

fn rates_with_distinct_units(samples: usize) -> FixtureProvider {
    let mut provider = FixtureProvider::new(samples, 1, 2);
    for (series, unit) in provider
        .series
        .iter_mut()
        .zip([b"bytes".as_slice(), b"seconds"])
    {
        series.labels = vec![
            (b"__name__".to_vec(), b"m_total".to_vec()),
            (b"__unit__".to_vec(), unit.to_vec()),
            (b"job".to_vec(), b"one".to_vec()),
        ];
    }
    provider.series[1].source.sample = doubled_counter;
    provider
}

#[test]
fn grouped_rate_checks_the_inner_labels_before_delayed_cleanup() {
    let control = Control::default();
    let engine = Engine::default();
    let request = range(4_000, 6_000, 1_000);
    for (expression, keeps_job) in [
        ("sum by(job)(rate(m_total[2s]))", true),
        (
            "avg_over_time((sum by(job)(rate(m_total[2s])))[2s:1s])",
            true,
        ),
        ("sum by(__name__)(rate(m_total[2s]))", false),
    ] {
        for delayed in [false, true] {
            let provider = rates_with_distinct_units(6);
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
            if !delayed {
                assert_overlapping_window_rows(&query, &provider, request, 0);
                continue;
            }
            let (answer, cost) = collect(&query, &provider, request);
            // The input counter slopes are 1 and 2. Both the sum and its rolling mean are 3.
            assert_eq!(answer.series.len(), 1);
            let series = &answer.series[0];
            if keeps_job {
                assert!(
                    matches!(&series.labels.0[..], [label] if &*label.name == b"job" && &*label.value == b"one")
                );
            } else {
                assert!(series.labels.0.is_empty());
            }
            assert_eq!(
                floats(series),
                [4_000, 5_000, 6_000].map(|t| (t, 3f64.to_bits()))
            );
            assert!(answer.annotations.is_empty());
            drop((answer, query));
            cost.assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn matcher_selected_rate_groups_apply_identity_at_the_child_and_root() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = binary_provider(4, 1, &[b"a_total", b"b_total"]);
    for member in &mut provider.series {
        member.labels.retain(|(name, _)| name != b"instance");
    }
    provider.series[1].source.sample = doubled_counter;
    provider.filter_selectors = true;
    let request = range(3_000, 4_000, 1_000);
    for delayed in [false, true] {
        for key in ["job", "__name__"] {
            let query = engine
                .compile(
                    format!(r#"sum by ({key})(rate({{job="worker"}}[3s]))"#).as_bytes(),
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..Default::default()
                    },
                    &control,
                )
                .unwrap();
            if !delayed || key == "__name__" {
                // Immediate rate fails in the child. Delayed cleanup discards one provisional
                // representative at each of 3s and 4s when the two group names are removed.
                assert_overlapping_window_rows(
                    &query,
                    &provider,
                    request,
                    if delayed { 2 } else { 0 },
                );
                continue;
            }
            let (answer, cost, account) = collect_with_account(&query, &provider, request);
            let [row] = &*answer.series else {
                panic!("expected both rates in one job")
            };
            assert!(
                matches!(&row.labels.0[..], [l] if &*l.name == b"job" && &*l.value == b"worker")
            );
            // Slopes 1 and 2, three input points per member per tick.
            assert_eq!(
                floats(row),
                [(3000, 3f64.to_bits()), (4000, 3f64.to_bits())]
            );
            assert_eq!(cost.statistics.samples.total_queryable_samples, 12);
            assert!(answer.annotations.is_empty());
            drop((answer, query));
            account.snapshot().assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_rate_cleans_distinct_groups_only_after_aggregation() {
    let engine = Engine::default();
    let control = Control::default();
    for expression in [
        "sum by(__unit__)(rate(m_total[2s]))",
        "sum without(job)(rate(m_total[2s]))",
    ] {
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    delayed_name_removal: true,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let request = range(2_000, 4_000, 1_000);
        let provider = rates_with_distinct_units(4);
        let mut sink = Transaction::default();
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        // Both units are group keys; removing them after aggregation leaves overlapping points.
        assert!(
            matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                    "vector cannot contain metrics with the same labelset"
                )))
            ),
            "{expression}"
        );
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        assert!(report.annotations.is_empty());
        provider.assert_closed();

        let mut provider = rates_with_distinct_units(2);
        provider.series[1].source.sample = |i| doubled_counter(i + 2);
        let (answer, cost) = collect(&query, &provider, request);
        // Each group now has a pair at a different tick. Delayed cleanup joins both points.
        assert_eq!(answer.series.len(), 1);
        assert!(answer.series[0].labels.0.is_empty());
        assert_eq!(
            floats(&answer.series[0]),
            [(2_000, 1f64.to_bits()), (4_000, 2f64.to_bits())]
        );
        assert!(answer.annotations.is_empty());
        drop((answer, query));
        cost.assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_raw_selector_resumes_sparse_future_pages() {
    let query = Engine::default()
        .compile(
            b"sum by(job)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(2, page, 2);
        for series in &mut provider.series {
            series.source.sample = |index| Sample {
                time_ms: if index == 0 { 1000 } else { 4000 },
                start_time_ms: if index == 0 { 500 } else { 3500 },
                value: SampleValue::Float((index + 1) as f64),
            };
        }
        let (answer, observations) = collect(&query, &provider, range(1000, 6000, 1000));
        assert_eq!(answer.series.len(), 1, "page {page}");
        assert_eq!(
            floats(&answer.series[0]),
            [
                (1000, 2f64.to_bits()),
                (2000, 2f64.to_bits()),
                (3000, 2f64.to_bits()),
                (4000, 4f64.to_bits()),
                (5000, 4f64.to_bits()),
                (6000, 4f64.to_bits()),
            ],
            "page {page}"
        );
        assert_eq!(
            observations.statistics.samples.total_queryable_samples, 12,
            "page {page}"
        );
        assert_eq!(
            observations.statistics.samples.samples_read, 12,
            "page {page}"
        );
        observations.assert_memory_released();
    }
}

#[test]
fn grouped_raw_selector_failure_drains_every_remaining_tick() {
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum by(job)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for mode in ["open", "read"] {
        let mut provider = FixtureProvider::new(2, 1, 2);
        provider.series[0].source.sample = |index| Sample {
            time_ms: if index == 0 { 1000 } else { 4000 },
            start_time_ms: 0,
            value: SampleValue::Float((index + 1) as f64),
        };
        provider.series[1].source.failure_message = Some(b"member b failure");
        if mode == "open" {
            provider.series[1].source.fail_open = true;
        } else {
            provider.series[1].source.fail_page = Some(0);
        }
        let mut sink = Transaction::default();
        let report = query.execute_reported(
            &provider,
            range(2000, 4000, 1000),
            &Control::default(),
            &mut sink,
        );
        assert!(matches!(
            &report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message))))
                if &message[..] == b"member b failure"
        ));
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            3,
            "{mode}"
        );
        assert_eq!(
            report.observations.statistics.samples.samples_read, 3,
            "{mode}"
        );
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
        report.assert_retained_callback_error_memory();
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_member_failures_keep_roster_order_and_forward_reads_are_accounted() {
    fn member_a(index: usize) -> Sample {
        let time_ms = (index as i64 + 1) * 1000;
        Sample {
            time_ms,
            start_time_ms: time_ms - 100,
            value: SampleValue::Float(index as f64 + 1.0),
        }
    }
    fn member_b(index: usize) -> Sample {
        let time_ms = (index as i64 + 1) * 1000;
        Sample {
            time_ms,
            start_time_ms: time_ms - 100,
            value: SampleValue::Float(6.0 - index as f64),
        }
    }

    let engine = Engine::default();
    for expression in [
        "sum by (job)(changes(counter_total[3s]))",
        "sum by (job)(changes(counter_total[3s]) + 0)",
    ] {
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    lookback_ms: 750,
                    ..Default::default()
                },
                &Control::default(),
            )
            .unwrap();
        for page in [1, 17, 1024] {
            for (mode, mask) in [("healthy", 0), ("a-only", 1), ("b-only", 2), ("both", 3)] {
                let mut provider = FixtureProvider::new(5, page, 2);
                provider.series[0].source.sample = member_a;
                provider.series[1].source.sample = member_b;
                provider.series[1].source.count = 3;
                for (ordinal, row) in provider.series.iter_mut().enumerate() {
                    let count = row.source.count;
                    row.source.failure_message = Some(if ordinal == 0 {
                        b"member a: data ends at 5000"
                    } else {
                        b"member b: data ends at 3000"
                    });
                    if mask & (1 << ordinal) != 0 {
                        row.source.fail_position = Some(count.div_ceil(page));
                    }
                }
                let mut sink = Transaction::default();
                let report = query.execute_reported(
                    &provider,
                    range(2000, 6250, 1000),
                    &Control::default(),
                    &mut sink,
                );
                let counts = &provider.series[0].source.counters;
                if mask == 0 {
                    report.result.as_ref().unwrap();
                    assert_eq!((sink.commits, sink.aborts), (1, 0));
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        21
                    );
                    assert_eq!(counts.opened.load(Ordering::Relaxed), 2);
                    // Five points from member A and three from B feed all 21 memberships.
                    assert_eq!(report.observations.samples_fetched, 8);
                } else {
                    let (message, logical) = match mode {
                        "a-only" | "both" => (&b"member a: data ends at 5000"[..], 11),
                        "b-only" => (&b"member b: data ends at 3000"[..], 18),
                        _ => unreachable!(),
                    };
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(actual)))) if &actual[..] == message),
                        "{expression} page={page} mode={mode}"
                    );
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        logical,
                        "{expression} page={page} mode={mode}"
                    );
                    assert_eq!(
                        report.observations.statistics.samples.samples_read, 8,
                        "{expression} page={page} mode={mode}"
                    );
                    assert_eq!((sink.commits, sink.aborts), (0, 1));
                    report.assert_retained_callback_error_memory();
                }
                provider.assert_closed();
                if mask == 0 {
                    report.observations.assert_memory_released();
                } else {
                    drop(report);
                }
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_open_failure_arbitrates_an_earlier_required_read() {
    let provider_count = 5;
    let mut provider = FixtureProvider::new(provider_count, 1, 2);
    provider.series[0].source.fail_position = Some(provider_count);
    provider.series[0].source.failure_message = Some(b"member a: data ends at 5000");
    provider.series[1].source.fail_open = true;
    provider.series[1].source.failure_message =
        Some(b"member b: cursor_open failed before its first sample");
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum by (job)(changes(counter_total[3s]))",
            EngineOptions {
                lookback_ms: 750,
                ..Default::default()
            },
            &Control::default(),
        )
        .unwrap();
    let mut sink = Transaction::default();
    let report = query.execute_reported(
        &provider,
        range(2000, 6250, 1000),
        &Control::default(),
        &mut sink,
    );
    assert!(matches!(
        &report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message))))
            if &message[..] == b"member a: data ends at 5000"
    ));
    assert_eq!(
        report
            .observations
            .statistics
            .samples
            .total_queryable_samples,
        11
    );
    assert_eq!(report.observations.statistics.samples.samples_read, 5);
    assert_eq!((sink.commits, sink.aborts), (0, 1));
    provider.assert_closed();
    report.assert_retained_callback_error_memory();
    drop((report, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_window_keeps_float_order_across_a_mixed_tick() {
    let engine = Engine::default();
    for (op, first, last) in [("sum", 6f64, 18f64), ("avg", 2f64, 6f64)] {
        let query = engine
            .compile(
                format!("{op} by (job) (last_over_time(counter_total[1s]))").as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let mut provider = FixtureProvider::new(3, 1, 3);
        fn point<const N: usize>(i: usize) -> Sample {
            Sample {
                time_ms: (i as i64 + 1) * 1000,
                start_time_ms: 0,
                value: if N == 2 && i == 1 {
                    SampleValue::FloatHistogram(Default::default())
                } else {
                    SampleValue::Float((N * (i + 1)) as f64)
                },
            }
        }
        provider.series[0].source.sample = point::<1>;
        provider.series[1].source.sample = point::<2>;
        provider.series[2].source.sample = point::<3>;
        // (1, 2, 3) and (3, 6, 9) survive. The middle mixed group warns once.
        let (answer, _, account) = collect_with_account(&query, &provider, range(1000, 3000, 1000));
        assert_eq!(answer.series.len(), 1);
        assert_eq!(
            floats(&answer.series[0]),
            [(1000, first.to_bits()), (3000, last.to_bits())]
        );
        assert_eq!(answer.annotations.len(), 1);
        assert_eq!(
            answer.annotations.iter().next().unwrap().kind,
            AnnotationKind::MixedFloatsHistogramsAggregation
        );
        drop(answer);
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_rate_uses_one_cursor_per_member_and_releases_a_short_member() {
    let q = Engine::default()
        .compile(
            b"sum by(job)(rate(counter_total[5m]))",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let request = range(600_000, 1_200_000, 15_000);
    let mut fetched: Vec<u64> = Vec::new();
    for page in [1, 17, 1024] {
        let p = || {
            let mut p = FixtureProvider::new(1_210, page, 3);
            p.series[1].source.count = 650;
            p.series[2].source.count = 0;
            p
        };
        let source = p();
        let (got, observed) = collect(&q, &source, request);
        assert_eq!(got.series.len(), 1);
        reference::check(&q, None, &got, &observed);
        let counts = &source.series[0].source.counters;
        assert_eq!(counts.opened.load(Ordering::Relaxed), 3);
        // Delivered points are counted once and must not depend on the provider page size.
        fetched.push(observed.samples_fetched);
        observed.assert_memory_released();
    }
    assert!(
        fetched.windows(2).all(|pair| pair[0] == pair[1]),
        "{fetched:?}"
    );
}

#[test]
fn cancellation_after_provisional_group_output_closes_the_whole_roster() {
    let q = Engine::default()
        .compile(
            b"avg by(job)(avg_over_time(counter_total[4s]))",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let s = FixtureProvider::new(24, 2, 3);
    let control = Control::default();
    let mut sink = Transaction {
        cancel_on_chunk: Some(control.cancellation.clone()),
        ..Default::default()
    };
    let request = range(4_000, 20_000, 1_000);
    let report = q.execute_reported(&s, request, &control, &mut sink);
    assert!(report.result.is_err());
    assert_eq!((sink.points, sink.commits, sink.aborts), (1, 0, 1));
    s.assert_closed();
    assert_eq!(collect(&q, &s, request).0.series[0].points.len(), 17);
}
