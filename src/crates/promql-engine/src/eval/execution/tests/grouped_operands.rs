// SPDX-License-Identifier: GPL-3.0-or-later
//! Operations between aggregations, and aggregations of operations.
use super::*;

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
