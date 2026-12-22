// SPDX-License-Identifier: GPL-3.0-or-later
//! sort() and its kin: order, reads and failures.
use super::*;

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
