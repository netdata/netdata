// SPDX-License-Identifier: GPL-3.0-or-later
//! When a query opens and reads its series, and which error comes first.
use super::*;

#[test]
fn empty_raw_matrices_and_passthroughs_do_not_replay_a_missing_clock() {
    // Pinned engine.go:2316,2515 skips every range body on an empty roster. At equal endpoints
    // rangeEval returns the first callback result (1578-1593), including timestamp (2728).
    let raw = "predict_linear(m[1ms],time())";
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let provider = FixtureProvider::new(0, page, 0);
            for source in [
                raw.to_owned(),
                format!("-({raw})"),
                format!("label_join({raw},\"x\",\"-\",\"id\")"),
                format!("label_replace({raw},\"x\",\"y\",\"x\",\".*\")"),
                format!("abs({raw})"),
                format!("scalar({raw})"),
                "timestamp(m)".to_owned(),
            ] {
                let scalar = source.starts_with("scalar(");
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let (result, observations) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 0,
                            end_ms: 0,
                            step_ms: i64::MAX,
                        },
                        &control,
                    )
                    .unwrap();
                assert!(result.annotations.is_empty(), "{source}");
                assert_eq!(result.series.len(), usize::from(scalar), "{source}");
                if scalar {
                    assert_eq!(result.series[0].points.len(), 1);
                    assert_eq!(result.series[0].points[0].time_ms, 0);
                    assert_eq!(
                        float_bits(&result.series[0].points[0]),
                        0x7ff8_0000_0000_0001
                    );
                }
                assert_eq!(
                    observations.memory[MemoryKind::Workspace as usize].current,
                    0
                );
                provider.assert_closed();
            }
            drop(provider);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn initial_raw_read_errors_follow_scalar_indexing_and_empty_range_acquisition() {
    // Pinned engine.go:2330-2331 resets before step 0. Lines 2365-2378 skip matrix reads
    // for a zero-width range; the second scalar index at 2359 still fails.
    fn sample(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(2.0),
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for mode in 0..3 {
                for empty_range in [false, true] {
                    for ranged in [false, true] {
                        let engine = Engine::default();
                        let control = Control::default();
                        let mut provider = FixtureProvider::new(usize::from(mode != 0), page, 1);
                        provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
                        provider.series[0].source.sample = sample;
                        provider.series[0].source.fail_page = (mode == 2).then_some(0);
                        let source = if empty_range {
                            b"predict_linear(m[0.0005],time())".as_slice()
                        } else {
                            b"predict_linear(m[1ms],time())"
                        };
                        let query = engine.compile(source, options(delayed), &control).unwrap();
                        let request = if ranged {
                            QueryRequest::Range {
                                start_ms: 0,
                                end_ms: 0,
                                step_ms: i64::MAX,
                            }
                        } else {
                            QueryRequest::Instant { time_ms: 0 }
                        };
                        let report = query.collect_reported(&provider, request, &control);
                        if mode == 2 && !empty_range {
                            let Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(bytes),
                            ))) = &report.result
                            else {
                                panic!("expected the initial read error: {:?}", report.result)
                            };
                            assert_eq!(&**bytes, b"injected page failure");
                        } else if ranged {
                            let Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(
                                bytes,
                            ))) = &report.result
                            else {
                                panic!(
                                    "expected scalar indexing after initialization: {:?}",
                                    report.result
                                )
                            };
                            assert_eq!(
                                &**bytes,
                                b"unexpected error: runtime error: index out of range [1] with length 1"
                            );
                        } else {
                            assert!(report.result.as_ref().unwrap().series.is_empty());
                        }
                        assert!(report.annotations.is_empty());
                        provider.assert_closed();
                        drop((report, query, provider));
                        engine.accounting.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
}

#[test]
fn raw_initialization_is_series_major_even_when_eof_precedes_scalar_errors() {
    // Pinned engine.go:2316,2330-2331,2351-2359 completes the first series before opening the second.
    use std::sync::atomic::Ordering;
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(0, page, 2);
            for (index, series) in provider.series.iter_mut().enumerate() {
                series.source.counters =
                    std::sync::Arc::new(crate::testing::test_storage::CursorCounts::default());
                series.labels = vec![
                    (b"__name__".to_vec(), b"m".to_vec()),
                    (b"id".to_vec(), index.to_string().into_bytes()),
                ];
            }
            let query = engine
                .compile(b"predict_linear(m[1ms],time())", options(delayed), &control)
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 0,
                    end_ms: 0,
                    step_ms: i64::MAX,
                },
                &control,
            );
            let Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(bytes))) =
                &report.result
            else {
                panic!("expected the first series's scalar index error")
            };
            assert_eq!(
                &**bytes,
                b"unexpected error: runtime error: index out of range [1] with length 1"
            );
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1
            );
            assert_eq!(
                provider.series[1]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                0
            );
            provider.assert_closed();
            drop((report, query, provider));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn raw_initialization_closes_before_scalar_replay_and_output_failure_cleanup() {
    use std::sync::atomic::Ordering;
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for mode in 0..4 {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(5, page, 2);
                for (series, name) in provider.series.iter_mut().zip([b"m".as_slice(), b"other"]) {
                    series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
                    series.source.counters = Default::default();
                }
                let query = engine
                    .compile(
                        b"predict_linear(m[3s],scalar(other))",
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let mut sink = RecordingSink {
                    fail_after: (mode == 1).then_some(2),
                    cancel: (mode == 2).then(|| control.cancellation.clone()),
                    panic_after: (mode == 3).then_some(2),
                    ..RecordingSink::default()
                };
                let report = query.execute_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 2000,
                        end_ms: 5000,
                        step_ms: 1000,
                    },
                    &control,
                    &mut sink,
                );
                assert_eq!(report.result.is_ok(), mode == 0);
                assert_eq!(sink.committed, mode == 0);
                assert_eq!(sink.aborted, mode != 0);
                if mode == 2 {
                    assert!(matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                            Interrupted::Cancelled
                        )))
                    ));
                } else if mode == 3 {
                    assert!(matches!(report.result, Err(ExecutionError::Internal)));
                }
                // The window and scalar operand each keep one cursor for their own series.
                assert!(
                    provider
                        .series
                        .iter()
                        .all(|s| s.source.counters.peak.load(Ordering::Relaxed) == 1)
                );
                provider.assert_closed();
                assert_eq!(engine.accounting.snapshot().active_executions, 0);
                drop((report, query, provider, sink));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn range_helper_errors_follow_series_before_step_order() {
    use crate::testing::samples::{Sample, SampleValue};
    fn late(_: usize) -> Sample {
        Sample {
            time_ms: 5000,
            start_time_ms: 0,
            value: SampleValue::Float(7.0),
        }
    }
    fn early(index: usize) -> Sample {
        Sample {
            time_ms: 1000,
            ..late(index)
        }
    }
    for page in [1, 17, 1024] {
        for late_first in [true, false] {
            let mut provider = FixtureProvider::new(1, page, 2);
            provider.series[0].source.sample = if late_first { late } else { early };
            provider.series[1].source.sample = if late_first { early } else { late };
            let engine = Engine::default();
            let control = Control::default();
            let options = EngineOptions {
                parser: ParserOptions {
                    experimental_functions: true,
                    ..ParserOptions::default()
                },
                ..EngineOptions::default()
            };
            for (parameters, factor, name) in [
                ("time(),0.5", "sf", "smoothing"),
                ("0.5,time()", "tf", "trend"),
                ("time(),time()", "sf", "smoothing"),
                (
                    "1.1-time()/10,time()",
                    if late_first { "tf" } else { "sf" },
                    if late_first { "trend" } else { "smoothing" },
                ),
            ] {
                let expression =
                    format!("double_exponential_smoothing(counter_total[500ms],{parameters})");
                let query = engine
                    .compile(expression.as_bytes(), options, &control)
                    .unwrap();
                let error = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap_err();
                let ExecutionError::Evaluation(EvaluationError::Runtime(message)) = &error else {
                    panic!("{error:?}");
                };
                let expected = format!(
                    "invalid {name} factor. Expected: 0 < {factor} < 1, got: {:.6}",
                    if late_first { 5.0 } else { 1.0 }
                );
                assert_eq!(&message[..], expected.as_bytes());
                drop(error);
                drop(query);
                provider.assert_closed();
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn scheduled_projection_follows_sorted_ordinals_to_distinct_source_values() {
    fn scaled<const FACTOR: i32>(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value =
            crate::testing::samples::SampleValue::Float((index + 1) as f64 * f64::from(FACTOR));
        sample
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut provider = FixtureProvider::new(4, page, 2);
            provider.series[0].source.sample = scaled::<-2>;
            provider.series[1].source.sample = scaled::<-3>;
            provider.series.reverse();
            let engine = Engine::default();
            let control = Control::default();
            let query = engine.compile(
                b"(label_join(round(abs(counter_total),0.5),\"row\",\"-\",\"instance\"))[4s:1s]",
                EngineOptions { delayed_name_removal: delayed, ..EngineOptions::default() }, &control,
            ).unwrap();
            let (result, observed) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 4000 }, &control)
                .unwrap();
            assert_eq!(result.series.len(), 2);
            for series in &result.series {
                let instance = series
                    .labels
                    .0
                    .iter()
                    .find(|label| &label.name[..] == b"instance")
                    .unwrap();
                let factor = if &instance.value[..] == b"0" {
                    2.0
                } else {
                    3.0
                };
                let row = series
                    .labels
                    .0
                    .iter()
                    .find(|label| &label.name[..] == b"row")
                    .unwrap();
                assert_eq!(&row.value[..], &instance.value[..]);
                assert_eq!(series.points.len(), 4);
                for (index, point) in series.points.iter().enumerate() {
                    assert_eq!(point.time_ms, (index + 1) as i64 * 1000);
                    assert_eq!(float_bits(point), ((index + 1) as f64 * factor).to_bits());
                }
            }
            assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
            provider.assert_closed();
            drop((result, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn range_metadata_failure_precedes_raw_cursor_open_and_helper_errors() {
    use std::sync::atomic::Ordering;
    for expression in [
        &b"rate(counter_total[1s])"[..],
        &b"sum_over_time(counter_total[1s])"[..],
        &b"double_exponential_smoothing(counter_total[1s],5,5)"[..],
    ] {
        let mut provider = FixtureProvider::new(2, 1, 2);
        provider.series[0].source.fail_page = Some(0);
        let duplicate = provider.series[1].labels[0].clone();
        provider.series[1].labels.push(duplicate);
        let engine = Engine::default();
        let control = Control::default();
        let compiled = engine
            .compile(
                expression,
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
        let error = compiled
            .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
            .unwrap_err();
        assert!(matches!(
            error,
            ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Invalid(
                "label names are not unique and sorted"
            )))
        ));
        assert!(
            provider
                .series
                .iter()
                .all(|series| { series.source.counters.opened.load(Ordering::Relaxed) == 0 })
        );
        provider.assert_closed();
        drop(compiled);
        engine.accounting.snapshot().assert_memory_released();
    }
}
