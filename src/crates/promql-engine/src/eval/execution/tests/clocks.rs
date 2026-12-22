// SPDX-License-Identifier: GPL-3.0-or-later
//! Offsets, @, durations, lookback and steps: at which times a query reads.
use super::*;

#[test]
fn fractional_rate_offset_does_not_cross_the_source_alert_threshold() {
    use crate::histogram::{FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: 500 + index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(10.0 + index as f64 * 5.0),
        }
    }
    fn with_start(index: usize) -> Sample {
        Sample {
            start_time_ms: -498,
            ..sample(index)
        }
    }
    fn native(index: usize) -> Sample {
        let mut point = sample(index);
        let SampleValue::Float(value) = point.value else {
            unreachable!()
        };
        point.value = SampleValue::FloatHistogram(FloatHistogram {
            count: value,
            sum: 2.0 * value,
            positive_spans: Some(
                vec![Span {
                    offset: 0,
                    length: 1,
                }]
                .into(),
            ),
            positive_buckets: Some(vec![value].into()),
            ..FloatHistogram::default()
        });
        point
    }
    fn native_with_start(index: usize) -> Sample {
        Sample {
            start_time_ms: -498,
            ..native(index)
        }
    }
    for page in [1, 17, 1024] {
        for (make_sample, expression) in [
            (
                sample as fn(usize) -> Sample,
                b"rate(counter_total[4s] offset -0.0015) > 4.999".as_slice(),
            ),
            (
                with_start,
                b"rate(counter_total[4s] offset -0.0015) > 4.999".as_slice(),
            ),
            (
                native,
                b"histogram_count(rate(counter_total[4s] offset -0.0015)) > 4.999".as_slice(),
            ),
            (
                native_with_start,
                b"histogram_count(rate(counter_total[4s] offset -0.0015)) > 4.999".as_slice(),
            ),
        ] {
            let mut provider = FixtureProvider::new(3, page, 1);
            provider.series[0].source.sample = make_sample;
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    expression,
                    EngineOptions {
                        start_timestamps: true,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let (output, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 3500 }, &control)
                .unwrap();
            assert!(output.series.is_empty());
            drop(output);
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn fixed_fractional_offsets_preserve_scan_and_original_storage_bounds() {
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: [5999, 6000, 6001, 6500, 8500, 9999, 10000][index],
            start_time_ms: 0,
            value: SampleValue::Float(10.0 + 5.0 * index as f64),
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(7, page, 1);
        provider.series[0].source.sample = sample;
        let engine = Engine::default();
        let control = Control::default();
        for (expression, expected) in [
            (
                b"count_over_time(counter_total[4s] @10 offset 0.0015)".as_slice(),
                4.0_f64,
            ),
            (
                b"last_over_time(counter_total[4s] @10 offset 0.0015)".as_slice(),
                30.0,
            ),
            (b"counter_total @10 offset 0.0015".as_slice(), 30.0),
            (
                b"timestamp(counter_total @10 offset 0.0015)".as_slice(),
                9.999,
            ),
        ] {
            let query = engine
                .compile(expression, EngineOptions::default(), &control)
                .unwrap();
            let (output, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 3500 }, &control)
                .unwrap();
            assert_eq!(output.series.len(), 1);
            assert_eq!(output.series[0].points.len(), 1);
            assert!(
                matches!(output.series[0].points[0].value, OwnedValue::Float(value) if value.to_bits() == expected.to_bits())
            );
            assert_eq!(output.series[0].points[0].time_ms, 3500);
        }
        let query = engine
            .compile(
                b"counter_total[4s] @10 offset 0.0015",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let (output, _) = query
            .collect(&provider, QueryRequest::Instant { time_ms: 3500 }, &control)
            .unwrap();
        assert_eq!(output.series.len(), 1);
        assert_eq!(
            output.series[0]
                .points
                .iter()
                .map(|point| point.time_ms)
                .collect::<Vec<_>>(),
            [6000, 6001, 6500, 8500]
        );
        drop(output);
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn evaluation_clock_conversion_preserves_the_original_preprocessing_context() {
    let provider = FixtureProvider::new(0, 1, 0);
    let engine = Engine::default();
    let control = Control::default();
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..ParserOptions::default()
        },
        ..EngineOptions::default()
    };
    for time_ms in [
        9_007_199_254_740_991_i64,
        9_007_199_254_740_992,
        i64::MAX - 1000,
        i64::MIN + 1000,
    ] {
        let evaluated_time_ms = time_ms.wrapping_mul(1_000_000) / 1_000_000;
        for (expression, value) in [
            (b"time()".as_slice(), evaluated_time_ms as f64 / 1000.0),
            (b"start()".as_slice(), time_ms as f64 / 1000.0),
            (b"end()".as_slice(), time_ms as f64 / 1000.0),
        ] {
            let query = engine.compile(expression, options, &control).unwrap();
            let (output, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms }, &control)
                .unwrap();
            let (actual_time_ms, actual) = output.scalar.unwrap();
            assert_eq!(actual_time_ms, evaluated_time_ms);
            assert_eq!(actual.to_bits(), value.to_bits());
            assert_eq!(output.header.start_ms, evaluated_time_ms);
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn wrapped_duration_dispatch_keeps_raw_and_evaluator_clocks_separate() {
    // Pinned engine.go instant dispatch tests raw endpoints and the converted duration.
    let provider = FixtureProvider::new(0, 1, 0);
    let engine = Engine::default();
    let control = Control::default();
    for step_ms in [1_i64 << 58, i64::MAX] {
        for expression in [b"time()".as_slice(), b"vector(time())".as_slice()] {
            let query = engine
                .compile(expression, EngineOptions::default(), &control)
                .unwrap();
            let (output, _) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 0,
                        end_ms: 0,
                        step_ms,
                    },
                    &control,
                )
                .unwrap();
            let instant = step_ms == 1_i64 << 58;
            let scalar = expression == b"time()";
            assert_eq!(output.header.step_ms, if instant { 0 } else { -1 });
            assert_eq!(
                output.header.value_type,
                if instant {
                    if scalar {
                        ValueType::Scalar
                    } else {
                        ValueType::Vector
                    }
                } else {
                    ValueType::Matrix
                }
            );
            if instant && scalar {
                assert_eq!(output.scalar, Some((0, 0.0)));
                assert!(output.series.is_empty());
            } else {
                assert!(output.scalar.is_none());
                assert_eq!(output.series.len(), 1);
                assert_eq!(output.series[0].points.len(), 1);
                assert_eq!(output.series[0].points[0].time_ms, 0);
                assert_eq!(float_bits(&output.series[0].points[0]), 0);
            }
            drop(output);
            drop(query);
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn root_activation_keeps_empty_bounds_and_division_before_child_errors() {
    // Pinned evaluator.eval returns an empty range before computing numSteps.
    let provider = FixtureProvider::new(0, 1, 0);
    let engine = Engine::default();
    let control = Control::default();
    for expression in [
        b"vector(time())".as_slice(),
        b"label_replace(vector(time()),\"dst\",\"$1\",\"id\",\"(\")".as_slice(),
    ] {
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let failure = query
            .collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 0,
                    end_ms: 1_i64 << 58,
                    step_ms: 1_i64 << 58,
                },
                &control,
            )
            .unwrap_err();
        assert!(matches!(
            &failure,
            ExecutionError::Evaluation(EvaluationError::WrappedRuntime(bytes))
                if &**bytes == b"unexpected error: runtime error: integer divide by zero"
        ));
        drop(failure);
        let (output, _) = query
            .collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 9_223_372_036_854,
                    end_ms: 9_223_372_036_855,
                    step_ms: 1_i64 << 58,
                },
                &control,
            )
            .unwrap();
        assert!(output.header.end_ms < output.header.start_ms);
        assert!(output.series.is_empty());
        assert!(output.scalar.is_none());
        drop(output);
        drop(query);
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
    assert_eq!(provider.counts.series_opened.load(Ordering::Relaxed), 0);
}

#[test]
fn range_parameter_exhaustion_uses_completed_scalar_length() {
    // Pinned engine.go:2239-2245 evaluates the scalar once; 2351-2359 indexes its second tick.
    fn singleton(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(2.0),
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(1, page, 1);
        provider.series[0].source.sample = singleton;
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(
                b"predict_linear(counter_total[1ms],time())",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let failure = query
            .collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 0,
                    end_ms: 0,
                    step_ms: i64::MAX,
                },
                &control,
            )
            .unwrap_err();
        assert!(matches!(
            &failure,
            ExecutionError::Evaluation(EvaluationError::WrappedRuntime(bytes))
                if &**bytes == b"unexpected error: runtime error: index out of range [1] with length 1"
        ));
        drop(failure);
        drop(query);
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn default_subquery_interval_requires_positive_milliseconds() {
    let engine = Engine::default();
    for interval in [0, -1, -(1_i64 << 62), i64::MIN, 1, 60_000] {
        let options = EngineOptions {
            no_step_subquery_interval_ms: interval,
            ..EngineOptions::default()
        };
        let result = engine.compile(b"vector(time())[2ms:]", options, &Control::default());
        if interval > 0 {
            result.unwrap();
        } else {
            assert!(matches!(
                result,
                Err(CompileError::InvalidOption(
                    "default subquery interval must be at least 1 ms"
                ))
            ));
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn direct_timestamp_keeps_the_generic_singleton_shortcut() {
    fn predecessor(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: -2,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(7.0),
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(1, page, 1);
        provider.series[0].source.sample = predecessor;
        for expression in [
            b"timestamp(counter_total)[1ms:]".as_slice(),
            b"timestamp((counter_total))[1ms:]",
        ] {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    expression,
                    EngineOptions {
                        no_step_subquery_interval_ms: 1,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let (output, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 0 }, &control)
                .unwrap();
            assert_eq!(output.series.len(), 1);
            assert_eq!(output.series[0].points.len(), 1);
            assert_eq!(output.series[0].points[0].time_ms, 0);
            assert_eq!(
                float_bits(&output.series[0].points[0]),
                (-0.002_f64).to_bits()
            );
            provider.assert_closed();
            drop((output, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn fixed_direct_clocks_freeze_wrapped_lookups_at_the_scope_start() {
    use crate::testing::samples::{Sample, SampleValue};
    fn sample<const TIME: i64>(_: usize) -> Sample {
        Sample {
            time_ms: TIME,
            start_time_ms: TIME - 1000,
            value: SampleValue::Float(7.0),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for negative in [false, true] {
                let mut provider = FixtureProvider::new(1, page, 1);
                provider.series[0].source.sample = if negative {
                    sample::<-18_446_744_073_709>
                } else {
                    sample::<18_446_744_073_709>
                };
                let mut settings = options(delayed);
                settings.parser.experimental_functions = delayed;
                for function in ["timestamp", "start_timestamp"] {
                    if function == "start_timestamp" && !delayed {
                        continue;
                    }
                    for parenthesized in [false, true] {
                        let argument = format!(
                            "counter_total @{}18446744073.709",
                            if negative { "-" } else { "" }
                        );
                        let source = if parenthesized {
                            format!("{function}(({argument}))")
                        } else {
                            format!("{function}({argument})")
                        };
                        let query = engine
                            .compile(source.as_bytes(), settings, &control)
                            .unwrap();
                        let (result, observations) = query
                            .collect(
                                &provider,
                                QueryRequest::Range {
                                    start_ms: if negative { 0 } else { -1000 },
                                    end_ms: if negative { 1000 } else { 0 },
                                    step_ms: 1000,
                                },
                                &control,
                            )
                            .unwrap();
                        // Source StepInvariant performs the first wrapped lookup only.
                        assert!(result.series.is_empty(), "{source}");
                        assert!(result.string.is_none());
                        assert!(result.annotations.is_empty());
                        for kind in [
                            MemoryKind::Workspace,
                            MemoryKind::ProviderHeld,
                            MemoryKind::BorrowedView,
                        ] {
                            assert_eq!(observations.memory[kind as usize].current, 0);
                        }
                        provider.assert_closed();
                    }
                }
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn a_fixed_clock_whose_lookup_wraps_selects_nothing() {
    // The evaluator's nanosecond clock wraps to 0, where a sample lies and which the anchor keeps in the bounds of the
    // query. The range of the selector does not wrap, so the storage gives no sample for it: the ones at the fixed
    // times are in that range, and the lookup never asks for them.
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(index: usize) -> Sample {
        let time_ms = (index as i64 - 1) * 18_446_744_073_709;
        Sample {
            time_ms,
            start_time_ms: time_ms - 1000,
            value: SampleValue::Float(7.0),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(3, page, 2);
        for (series, name) in provider.series.iter_mut().zip([b"m".as_slice(), b"anchor"]) {
            series.source.sample = sample;
            series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
        }
        for delayed in [false, true] {
            let mut settings = options(delayed);
            settings.parser.experimental_functions = delayed;
            for negative in [false, true] {
                for function in ["timestamp", "start_timestamp"] {
                    if function == "start_timestamp" && !delayed {
                        continue;
                    }
                    for parenthesized in [false, true] {
                        let argument =
                            format!("m @{}18446744073.709", if negative { "-" } else { "" });
                        let clock = if parenthesized {
                            format!("{function}(({argument}))")
                        } else {
                            format!("{function}({argument})")
                        };
                        for source in [
                            format!("{clock} + scalar(anchor @0)*0"),
                            format!("{clock} + on() anchor @0"),
                        ] {
                            let query = engine
                                .compile(source.as_bytes(), settings, &control)
                                .unwrap();
                            let (result, observations) = query
                                .collect(
                                    &provider,
                                    QueryRequest::Range {
                                        start_ms: 0,
                                        end_ms: 1000,
                                        step_ms: 1000,
                                    },
                                    &control,
                                )
                                .unwrap();
                            assert!(result.series.is_empty(), "{source}");
                            assert!(result.string.is_none());
                            assert!(result.annotations.is_empty());
                            for kind in [
                                MemoryKind::Workspace,
                                MemoryKind::ProviderHeld,
                                MemoryKind::BorrowedView,
                            ] {
                                assert_eq!(observations.memory[kind as usize].current, 0);
                            }
                            provider.assert_closed();
                        }
                    }
                }
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn a_fixed_time_at_the_first_millisecond_has_an_empty_range() {
    // The start of the range wraps to the far future. Prometheus's storage has nothing in a reversed range.
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(_: usize) -> Sample {
        Sample {
            time_ms: 0,
            start_time_ms: -1000,
            value: SampleValue::Float(7.0),
        }
    }
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = sample;
    let engine = Engine::default();
    let control = Control::default();
    let options = EngineOptions {
        start_timestamps: true,
        ..EngineOptions::default()
    };
    for expression in [
        b"count_over_time(counter_total[10s] @start())".as_slice(),
        b"timestamp(counter_total @start())",
    ] {
        let query = engine.compile(expression, options, &control).unwrap();
        let (output, _) = query
            .collect(
                &provider,
                QueryRequest::Instant { time_ms: i64::MIN },
                &control,
            )
            .unwrap();
        assert!(
            output.series.is_empty(),
            "{}",
            String::from_utf8_lossy(expression)
        );
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn fixed_timestamp_offsets_preserve_lookup_and_original_storage_scopes() {
    for page in [1, 17, 1024] {
        let provider = FixtureProvider::new(6, page, 1);
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            let options = EngineOptions {
                lookback_ms: 2000,
                ..options(delayed)
            };
            for (source, expected) in [
                ("timestamp(counter_total @ end() offset (step()+1ms))", None),
                (
                    "timestamp(counter_total @ end() offset (-step()-1ms))",
                    Some(4.0f64),
                ),
                ("timestamp(counter_total @ 4 offset 1701ms)", None),
                (
                    "timestamp(counter_total @ start() offset -1701ms)",
                    Some(4.0),
                ),
                (
                    "timestamp(counter_total @ end() offset (step()+1ms)) + scalar(counter_total @ end()) * 0",
                    None,
                ),
                (
                    "timestamp((counter_total @ end() offset (step()+1ms))*1)",
                    Some(4.0),
                ),
                (
                    "timestamp((counter_total @ end() offset (-step()-1ms)))",
                    Some(4.0),
                ),
                ("timestamp(counter_total offset 1701ms)", Some(2.0)),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options, &control)
                    .unwrap();
                let (result, observations) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 4000,
                            end_ms: 4000,
                            step_ms: 1700,
                        },
                        &control,
                    )
                    .unwrap();
                assert!(result.annotations.is_empty(), "{source}");
                assert_eq!(
                    result.series.len(),
                    usize::from(expected.is_some()),
                    "{source}"
                );
                if let Some(value) = expected {
                    let points = &result.series[0].points;
                    assert_eq!(points.len(), 1, "{source}");
                    assert_eq!(points[0].time_ms, 4000, "{source}");
                    assert_eq!(float_bits(&points[0]), value.to_bits(), "{source}");
                }
                assert_eq!(
                    observations.memory[MemoryKind::Workspace as usize].current,
                    0
                );
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn fixed_range_calls_emit_one_logical_overlap_and_every_output_step() {
    fn overlap(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.start_time_ms = [100, 500, 1500, 2500][index];
        sample
    }
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(4, page_size, 1);
        provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
        provider.series[0].source.sample = overlap;
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            for expression in [
                &b"sum(rate(m[4s] @ 4))"[..],
                &b"sum(rate(m[4s] @ end()))"[..],
                &b"rate(m[4s] @ 4)"[..],
                &b"sum(rate(((m[4s] @ 4))))"[..],
                &b"sum(rate(((m[4s] @ end()))))"[..],
                &b"rate(((m[4s] @ 4)))"[..],
            ] {
                let query = engine
                    .compile(expression, options(delayed), &control)
                    .unwrap();
                let (result, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 2000,
                            end_ms: 4000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(
                    result.series[0]
                        .points
                        .iter()
                        .map(float_bits)
                        .collect::<Vec<_>>(),
                    vec![0.75f64.to_bits(); 3]
                );
                assert_eq!(result.annotations.len(), if delayed { 2 } else { 1 });
                if delayed {
                    let warning = result
                        .annotations
                        .iter()
                        .find(|entry| {
                            entry.kind
                                == crate::model::annotations::AnnotationKind::StartTimeOverlap
                        })
                        .unwrap();
                    assert_eq!(warning.occurrences, 1);
                    assert!(
                        !warning
                            .message
                            .windows(11)
                            .any(|bytes| bytes == b"occurrences")
                    );
                    let position = expression
                        .windows(2)
                        .position(|bytes| bytes == b"m[")
                        .unwrap();
                    assert_eq!(
                        warning.span.expect("generated source position").start,
                        position
                    );
                    assert!(
                        warning
                            .message
                            .ends_with(format!("(1:{})", position + 1).as_bytes())
                    );
                }
            }
        }
        provider.assert_closed();
    }
}

#[test]
fn zero_lookback_uses_the_source_default_and_fractional_rate_keeps_threshold_bits() {
    fn fractional(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000 + index as i64 * 100,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(index as f64),
        }
    }
    let mut provider = FixtureProvider::new(1, 1, 1);
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(
            b"counter_total",
            EngineOptions {
                lookback_ms: 0,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    assert_eq!(
        query
            .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .unwrap()
            .0
            .series
            .len(),
        1
    );
    provider.series[0].labels = vec![(b"__name__".to_vec(), b"m_total".to_vec())];
    provider.series[0].source.count = 2;
    provider.series[0].source.sample = fractional;
    for delayed in [false, true] {
        let query = engine
            .compile(
                b"rate(m_total[1118ms]) > 1.0554561717352413",
                options(delayed),
                &control,
            )
            .unwrap();
        let (result, _) = query
            .collect(&provider, QueryRequest::Instant { time_ms: 1118 }, &control)
            .unwrap();
        assert_eq!(result.series.len(), 1);
        assert_eq!(float_bits(&result.series[0].points[0]), 0x3ff0e32602bf6d74);
    }
    provider.assert_closed();
}

#[test]
fn duration_preparation_errors_precede_storage_and_retain_accounted_messages() {
    let engine = Engine::default();
    let provider = FixtureProvider::new(10, 1, 1);
    let control = Control::default();
    for source in [
        &b"count_over_time(counter_total[1s/(1-1)])"[..],
        &b"counter_total[step()*1:step()*1]"[..],
    ] {
        let query = engine
            .compile(source, EngineOptions::default(), &control)
            .unwrap();
        let mut sink = RecordingSink::default();
        let error = query
            .execute(
                &provider,
                QueryRequest::Instant { time_ms: 4000 },
                &control,
                &mut sink,
            )
            .unwrap_err();
        assert!(matches!(
            &error,
            ExecutionError::Evaluation(EvaluationError::Preparation(_))
        ));
        assert!(!sink.begun);
        assert!(sink.aborted);
        assert!(!sink.committed);
        assert_eq!(provider.counts.scopes_opened.load(Ordering::Relaxed), 0);
        assert_eq!(engine.accounting.snapshot().active_executions, 0);
        assert_eq!(
            engine.accounting.snapshot().memory[MemoryKind::Workspace as usize].current,
            0
        );
        drop(query);
        assert!(engine.accounting.snapshot().memory[MemoryKind::Result as usize].current > 0);
        drop(error);
        engine.accounting.snapshot().assert_memory_released();
    }
    provider.assert_closed();
}
