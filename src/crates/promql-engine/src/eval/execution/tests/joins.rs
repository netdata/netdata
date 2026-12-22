// SPDX-License-Identifier: GPL-3.0-or-later
//! Operations between two vectors at several steps: results, reads and failures.
use super::*;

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
        assert!(!last.contains(&0), "a series that no step reads: {last:?}");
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
            }
        }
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
fn joins_below_a_function_or_parentheses_keep_values_and_release_memory() {
    let request = QueryRequest::Range {
        start_ms: 2000,
        end_ms: 3000,
        step_ms: 1000,
    };
    for page in [1, 17, 1024] {
        // Every stored sample is 1. NaN: no rate changes.
        for (expression, rows, values) in [
            ("abs(a_total / on(instance,member) b_total)", 4, [1.0, 1.0]),
            (
                "abs(sum by(instance)(a_total) / on(instance) sum by(instance)(b_total))",
                2,
                [1.0, 1.0],
            ),
            (
                "abs((a_total*2) / on(instance,member) abs(b_total))",
                4,
                [2.0, 2.0],
            ),
            (
                "(sum by(instance)(a_total) / on(instance) sum by(instance)(b_total))",
                2,
                [1.0, 1.0],
            ),
            (
                "abs(sum by(instance)(rate(a_total[3s])) / on(instance) sum by(instance)(rate(b_total[3s])))",
                2,
                [f64::NAN, f64::NAN],
            ),
            (
                "abs(sum by(instance)(sum_over_time(a_total[3s])) / on(instance) sum by(instance)(sum_over_time(b_total[3s])))",
                2,
                [1.0, 1.0],
            ),
            (
                "clamp_min((a_total / on(instance,member) b_total),scalar(vector(time())))",
                4,
                [2.0, 3.0],
            ),
            (
                "abs(sum by(instance)(a_total @ 2) / on(instance) sum by(instance)(b_total))",
                2,
                [1.0, 1.0],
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
                let result = report.result.as_ref().unwrap();
                assert_eq!(result.series.len(), rows, "{expression}");
                assert!(report.annotations.is_empty(), "{expression}");
                for row in &*result.series {
                    assert_eq!(row.points.len(), 2, "{expression}");
                    for ((point, time_ms), value) in row.points.iter().zip([2000, 3000]).zip(values)
                    {
                        assert_eq!(point.time_ms, time_ms, "{expression}");
                        let actual = f64::from_bits(float_bits(point));
                        assert!(
                            actual == value || actual.is_nan() && value.is_nan(),
                            "{expression}: {actual}"
                        );
                    }
                }
                provider.assert_closed();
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
        assert!(
            !complete.contains(&0),
            "a series that no step reads: {complete:?}"
        );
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
                input.assert_closed();
                drop(report);
                account.snapshot().assert_memory_released();
            }
        }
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
