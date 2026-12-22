// SPDX-License-Identifier: GPL-3.0-or-later
//! info().
use super::*;

#[test]
fn info_replay_keeps_history_independent_raw_workspace_and_one_cursor() {
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut peaks = Vec::new();
            for count in [2048, 100_000] {
                let mut provider = FixtureProvider::new(count, page_size, 2);
                provider.series[1].labels = vec![
                    (b"__name__".to_vec(), b"target_info".to_vec()),
                    (b"data".to_vec(), b"enriched".to_vec()),
                    (b"instance".to_vec(), b"0".to_vec()),
                    (b"job".to_vec(), b"worker".to_vec()),
                ];
                let engine = Engine::default();
                let control = Control::default();
                let mut settings = options(delayed);
                settings.parser.experimental_functions = true;
                settings.lookback_ms = 1_000_000_000;
                let query = engine
                    .compile(
                        b"info(sum_over_time(counter_total[1000000s]))",
                        settings,
                        &control,
                    )
                    .unwrap();
                let (result, observed) = query
                    .collect(
                        &provider,
                        QueryRequest::Instant {
                            time_ms: count as i64 * 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(result.series.len(), 1);
                assert_eq!(
                    float_bits(&result.series[0].points[0]),
                    ((count as u64 * (count as u64 + 1) / 2) as f64).to_bits()
                );
                assert!(
                    result.series[0]
                        .labels
                        .0
                        .iter()
                        .any(|label| label.name == b"data" && label.value == b"enriched")
                );
                // The sum consumes its N points and reborrows the primed first
                // one. The info lookup advances its N points once.
                assert_eq!(observed.samples_fetched, 2 * count as u64 + 1);
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    1
                );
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
                provider.assert_closed();
                drop((result, query));
                engine.accounting.snapshot().assert_memory_released();
            }
            assert_eq!(
                peaks[0], peaks[1],
                "INFO page {page_size} delayed {delayed}"
            );
        }
    }
}

#[test]
fn info_checks_native_samples_without_a_simultaneous_base_but_skips_empty_step_join_duplicates() {
    use crate::testing::samples::{Sample, SampleValue};
    use crate::{histogram::FloatHistogram, model::value::STALE_NAN_BITS};
    fn base(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 77,
            value: SampleValue::Float(if index == 0 {
                f64::from_bits(STALE_NAN_BITS)
            } else {
                42.0
            }),
        }
    }
    fn native_then_float(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: if index == 0 {
                SampleValue::FloatHistogram(FloatHistogram::default())
            } else {
                SampleValue::Float(1.0)
            },
        }
    }
    for native in [false, true] {
        let mut provider = FixtureProvider::new(2, 1, 3);
        provider.series[0].source.sample = base;
        for (index, series) in provider.series.iter_mut().enumerate().skip(1) {
            series.labels = vec![
                (b"__name__".to_vec(), b"target_info".to_vec()),
                (b"data".to_vec(), index.to_string().into_bytes()),
                (b"instance".to_vec(), b"0".to_vec()),
                (b"job".to_vec(), b"worker".to_vec()),
            ];
        }
        provider.series[1].source.count = 1;
        if native {
            provider.series[2].source.sample = native_then_float;
        }
        let engine = Engine::default();
        let control = Control::default();
        let mut settings = EngineOptions::default();
        settings.parser.experimental_functions = true;
        let query = engine
            .compile(b"info(counter_total)", settings, &control)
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
        if native {
            assert!(
                matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Runtime(bytes))) if bytes.starts_with(b"this should be an info metric, with float samples:"))
            );
        } else {
            let output = report.result.as_ref().unwrap();
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                5,
                "the implicit info selector participates before base/winner filtering",
            );
            assert_eq!(output.series.len(), 1);
            assert_eq!(output.series[0].points.len(), 1);
            assert_eq!(output.series[0].points[0].time_ms, 2000);
            assert_eq!(float_bits(&output.series[0].points[0]), 42.0_f64.to_bits());
            assert!(
                output.series[0]
                    .labels
                    .0
                    .iter()
                    .any(|label| label.name == b"data" && label.value == b"2")
            );
        }
        provider.assert_closed();
        drop((report, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn a_histogram_function_meets_no_row_of_a_step_whose_info_join_failed() {
    use crate::histogram::FloatHistogram;
    use crate::testing::samples::{Sample, SampleValue};
    fn native(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram::default()),
        }
    }
    // Without its name, `target_info` has the labels that the other series gets from it.
    let mut provider = FixtureProvider::new(3, 1, 2);
    provider.series[0].source.sample = native;
    provider.series[1].labels = vec![
        (b"__name__".to_vec(), b"target_info".to_vec()),
        (b"data".to_vec(), b"enriched".to_vec()),
        (b"instance".to_vec(), b"0".to_vec()),
        (b"job".to_vec(), b"worker".to_vec()),
    ];
    let engine = Engine::default();
    let control = Control::default();
    let mut settings = options(false);
    settings.parser.experimental_functions = true;
    let query = engine
        .compile(
            br#"histogram_quantile(0.5, info(sum_over_time({__name__=~"counter_total|target_info"}[1s])))"#,
            settings,
            &control,
        )
        .unwrap();
    let result = query.collect(
        &provider,
        QueryRequest::Range {
            start_ms: 1000,
            end_ms: 3000,
            step_ms: 1000,
        },
        &control,
    );
    assert!(
        matches!(
            &result,
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(message)))
                if *message == crate::histogram::call::DUPLICATE_LABELSET
        ),
        "{:?}",
        result.err()
    );
    provider.assert_closed();
}

#[test]
fn info_reference_cancellation_discards_partial_request_flags() {
    let engine = Engine::default();
    let query = engine
        .compile(
            b"abs(info(m @ 1 or n @ 2))",
            EngineOptions {
                parser: ParserOptions {
                    experimental_functions: true,
                    ..ParserOptions::default()
                },
                ..EngineOptions::default()
            },
            &Control::default(),
        )
        .unwrap();
    let control = Control::default();
    let account = query.execution_accounting();
    let flags = crate::plan::preprocess::evaluation_flags(
        &query.expression,
        MemoryKind::Workspace,
        &control,
        &account,
        None,
        |_| {
            control.cancellation.cancel();
            Ok(false)
        },
    );
    assert!(matches!(flags, Err(Interrupted::Cancelled)));
    assert!(account.snapshot().memory[MemoryKind::Workspace as usize].peak > 0);
    account.snapshot().assert_memory_released();
    drop((account, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn info_duration_errors_precede_request_flags_and_provider_open() {
    let engine = Engine::default();
    let provider = FixtureProvider::new(10, 1, 1);
    let control = Control::default();
    for source in [
        b"info(m offset (1s/(1-1)))".as_slice(),
        b"info(m, {foo=\"bar\"} offset (1s/(1-1)))",
    ] {
        let query = engine
            .compile(
                source,
                EngineOptions {
                    parser: ParserOptions {
                        experimental_functions: true,
                        duration_expressions: true,
                        ..ParserOptions::default()
                    },
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let mut sink = RecordingSink::default();
        let error = query
            .execute(
                &provider,
                QueryRequest::Instant { time_ms: 1000 },
                &control,
                &mut sink,
            )
            .unwrap_err();
        assert!(matches!(
            error,
            ExecutionError::Evaluation(EvaluationError::Preparation(_))
        ));
        assert!(!sink.begun && sink.aborted && !sink.committed);
        assert_eq!(provider.counts.scopes_opened.load(Ordering::Relaxed), 0);
        assert_eq!(
            engine.accounting.snapshot().memory[MemoryKind::Workspace as usize].current,
            0
        );
        drop((error, query));
        engine.accounting.snapshot().assert_memory_released();
    }
    provider.assert_closed();
}
