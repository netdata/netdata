// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;
use crate::{result::OwnedValue, test_storage::FixtureProvider};

/// Check the range header against the request and rows, bits, notes and counts against Go.
fn check_reference(
    query: &CompiledQuery,
    provider: &FixtureProvider,
    request: QueryRequest,
    control: &Control,
    delayed: bool,
    mode: usize,
) -> QueryObservations {
    use serde_json::Value;
    use std::sync::OnceLock;
    static REFERENCE: OnceLock<Value> = OnceLock::new();
    let reference = REFERENCE.get_or_init(|| {
        serde_json::from_str(include_str!("computed_group_reference.json")).unwrap()
    });
    let expression = std::str::from_utf8(query.source()).unwrap();
    let case = reference["cases"]
        .as_array()
        .unwrap()
        .iter()
        .find(|case| {
            case["query"] == expression && case["delayed"] == delayed && case["mode"] == mode
        })
        .expect("pinned computed-group case");
    let report = query.collect_reported(provider, request, control);
    assert_eq!(
        report
            .observations
            .statistics
            .samples
            .total_queryable_samples,
        case["logical"].as_u64().unwrap(),
        "{expression}"
    );
    if let Some(reads) = case["samples_read"].as_u64() {
        assert_eq!(
            report.observations.statistics.samples.samples_read, reads,
            "{expression}"
        );
    }
    let notes = match report.result {
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(message))) => {
            assert_eq!(case["error"], message);
            report.annotations
        }
        Ok(answer) => {
            assert!(case["error"].is_null());
            let QueryRequest::Range {
                start_ms,
                end_ms,
                step_ms,
            } = request
            else {
                panic!("expected a range query");
            };
            // A range result is a matrix on the requested clock even if the first
            // productive step is later, or a filter removes every point.
            let header = answer.header;
            assert_eq!(header.value_type, ValueType::Matrix, "{expression}");
            assert_eq!(
                (header.start_ms, header.end_ms, header.step_ms),
                (start_ms, end_ms, step_ms),
                "{expression}"
            );
            assert!(answer.scalar.is_none() && answer.string.is_none());
            let expected = case["rows"].as_array().unwrap();
            assert_eq!(answer.series.len(), expected.len(), "{expression}");
            for (row, want) in answer.series.iter().zip(expected) {
                let labels = want[0].as_array().unwrap();
                assert_eq!(row.labels.0.len(), labels.len());
                for (got, label) in row.labels.0.iter().zip(labels) {
                    assert_eq!(&*got.name, label[0].as_str().unwrap().as_bytes());
                    assert_eq!(&*got.value, label[1].as_str().unwrap().as_bytes());
                }
                let points = reference["columns"][want[1].as_u64().unwrap() as usize]
                    .as_array()
                    .unwrap();
                assert_eq!(row.points.len(), points.len());
                for (point, want) in row.points.iter().zip(points) {
                    assert_eq!(point.time_ms, want[0].as_i64().unwrap());
                    let OwnedValue::Float(value) = point.value else {
                        panic!("expected float")
                    };
                    assert_eq!(
                        value.to_bits(),
                        u64::from_str_radix(want[1].as_str().unwrap(), 16).unwrap(),
                        "{expression}"
                    );
                }
            }
            answer.annotations
        }
        Err(error) => panic!("{expression}: {error:?}"),
    };
    let messages: Vec<_> = notes
        .iter()
        .map(|note| std::str::from_utf8(note.message).unwrap())
        .collect();
    assert_eq!(serde_json::json!(messages), case["notes"], "{expression}");
    report.observations
}

#[test]
fn mapped_subqueries_complete_each_cold_clock_before_reuse() {
    for page in [1, 17, 1024] {
        for inner in [1, 2, 4] {
            for body in [
                "100-sum by(instance)(counter_total)",
                "sum by(instance)(counter_total)/100",
                "sum by(instance)(counter_total)>10",
                "10<sum by(instance)(counter_total)",
                "sum by(instance)(counter_total)>bool 10",
                "-sum by(instance)(counter_total)",
                "abs(sum by(instance)(counter_total))",
                "-abs(sum by(instance)(counter_total))",
                "clamp(sum by(instance)(counter_total),4,20)",
                "100-sum by(instance)(rate(counter_total[3s]))",
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(25, page, 16);
                for (index, series) in provider.series.iter_mut().enumerate() {
                    series.labels[1].1 = (index / 2).to_string().into_bytes();
                    series.labels[2].1 = (index % 2).to_string().into_bytes();
                }
                let expression = format!("max_over_time((({body}))[4s:{inner}s])");
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let request = QueryRequest::Range {
                    start_ms: 4000,
                    end_ms: 20000,
                    step_ms: 2000,
                };
                let observed = check_reference(&query, &provider, request, &control, false, 0);
                // Sixteen sources at 1 Hz, scanned once through 20s. With rate[3s]
                // every 4s the first window starts strictly after 1s. The four
                // later gaps (5, 9, 13, 17) are traversed but never participate.
                let (fetched, read) = if inner == 4 && body.contains("rate(") {
                    (19, 5 * 3)
                } else {
                    (20, 20)
                };
                assert_eq!(
                    (
                        observed.samples_fetched,
                        observed.statistics.samples.samples_read
                    ),
                    (16 * fetched, 16 * read),
                    "{expression} page {page}"
                );
                // All series in this fixture share the same cursor counters.
                let cursors = &provider.series[0].source.counters;
                assert_eq!(
                    cursors.opened.load(std::sync::atomic::Ordering::Relaxed),
                    16
                );
                drop(query);
                provider.assert_closed();
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn fixed_scalar_subquery_windows_preserve_results_and_reuse_completed_values() {
    fn sparse(index: usize) -> crate::value::Sample {
        let value = match index {
            9 => f64::from_bits(crate::value::STALE_NAN_BITS),
            16 => f64::from_bits(0x7ff8_0000_0000_0002),
            18 => -0.0,
            22 => f64::INFINITY,
            _ => index as f64,
        };
        crate::value::Sample {
            value: crate::value::SampleValue::Float(value),
            ..crate::test_storage::counter(index)
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for body in [
                "100-sum by(instance)(counter_total)",
                "sum by(instance)(counter_total)-100",
                "1/sum by(instance)(counter_total)",
                "sum by(instance)(counter_total)%3",
                "sum by(instance)(counter_total)^0.5",
                "sum by(instance)(counter_total)>20",
                "20<sum by(instance)(counter_total)",
                "20<bool sum by(instance)(counter_total)",
            ] {
                for reducer in ["avg_over_time", "quantile_over_time"] {
                    let expression = if reducer == "quantile_over_time" {
                        format!("quantile_over_time(0.9,(({body}))[4s:1s])")
                    } else {
                        format!("{reducer}((({body}))[4s:1s])")
                    };
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut provider = FixtureProvider::new(29, page, 8);
                    for (index, series) in provider.series.iter_mut().enumerate() {
                        series.labels[1].1 = (index / 2).to_string().into_bytes();
                        series.labels[2].1 = (index % 2).to_string().into_bytes();
                        series.source.sample = sparse;
                    }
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
                    let request = QueryRequest::Range {
                        start_ms: 4000,
                        end_ms: 28000,
                        step_ms: 1000,
                    };
                    check_reference(&query, &provider, request, &control, delayed, 0);
                    drop(query);
                    provider.assert_closed();
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn fixed_scalar_windows_preserve_name_projection_and_native_fallback() {
    fn mixed(index: usize) -> crate::value::Sample {
        let mut sample = crate::test_storage::counter(index);
        if index.is_multiple_of(3) {
            sample.value =
                crate::value::SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                    count: index as f64 + 1.0,
                    sum: index as f64,
                    ..Default::default()
                });
        }
        sample
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for mode in 0..3 {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(10, page, 4);
                for (index, series) in provider.series.iter_mut().enumerate() {
                    series.labels[1].1 = (index / 2).to_string().into_bytes();
                    series.labels[2].1 = (index % 2).to_string().into_bytes();
                    if mode == 1 && index % 2 == 1 {
                        series.labels[0].1 = b"counter_other".to_vec();
                    }
                    if mode == 2 {
                        series.source.sample = mixed;
                    }
                }
                let query = engine
                    .compile(
                        br#"avg_over_time((100-sum by(__name__,instance)({__name__=~"counter_.*"}))[3s:1s])"#,
                        EngineOptions {
                            delayed_name_removal: delayed,
                            ..Default::default()
                        },
                        &control,
                    )
                    .unwrap();
                let request = QueryRequest::Range {
                    start_ms: 3000,
                    end_ms: 9000,
                    step_ms: 1000,
                };
                check_reference(&query, &provider, request, &control, delayed, mode);
                drop(query);
                provider.assert_closed();
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn grouped_subqueries_finish_each_cold_producer_before_reuse() {
    for sources in [32, 128, 512] {
        let engine = Engine::default();
        let control = Control::default();
        let mut provider = FixtureProvider::new(21, 1024, sources);
        for (index, series) in provider.series.iter_mut().enumerate() {
            series.labels[1].1 = (index / 2).to_string().into_bytes();
            series.labels[2].1 = (index % 2).to_string().into_bytes();
        }
        let query = engine
            .compile(
                b"avg_over_time((sum by(instance)(counter_total))[4s:1s])",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let (result, _) = query
            .collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 4000,
                    end_ms: 19000,
                    step_ms: 1000,
                },
                &control,
            )
            .unwrap();
        assert_eq!(result.series.len(), sources / 2);
        assert!(result.series.iter().all(|series| series.points.len() == 16));
        for series in &result.series {
            for point in &series.points {
                let OwnedValue::Float(value) = point.value else {
                    panic!("Float result")
                };
                assert_eq!(
                    value.to_bits(),
                    (2.0 * (point.time_ms / 1000) as f64 - 3.0).to_bits()
                );
            }
        }
        drop((result, query));
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn drained_aggregate_source_failure_prevents_publication() {
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let control = Control::default();
        let mut provider = FixtureProvider::new(21, page, 4);
        let query = engine
            .compile(
                b"avg_over_time((sum by(instance)(counter_total))[4s:1s])",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        provider.series[0].source.fail_position = Some(0);
        let report = query.collect_reported(
            &provider,
            QueryRequest::Range {
                start_ms: 4000,
                end_ms: 19000,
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
        assert_eq!(report.observations.output_samples, 0);
        drop((report, query));
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn mapped_aggregate_source_failure_prevents_publication() {
    for page in [1, 17, 1024] {
        for body in [
            "100-sum by(instance)(counter_total)",
            "abs(sum by(instance)(counter_total))",
            "-abs(sum by(instance)(counter_total))",
        ] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(21, page, 4);
            let expression = format!("max_over_time((({body}))[4s:1s])");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            provider.series[0].source.fail_position = Some(0);
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 4000,
                    end_ms: 19000,
                    step_ms: 2000,
                },
                &control,
            );
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Provider(_)
                )))
            ));
            assert_eq!(report.observations.output_samples, 0);
            drop((report, query));
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

pub(super) fn same_float_results(actual: &CollectedResult, expected: &CollectedResult) {
    assert_eq!(
        format!("{:?}", actual.header),
        format!("{:?}", expected.header)
    );
    assert_eq!(actual.series.len(), expected.series.len());
    for (actual, expected) in actual.series.iter().zip(expected.series.iter()) {
        assert_eq!(actual.labels.0.len(), expected.labels.0.len());
        for (actual, expected) in actual.labels.0.iter().zip(expected.labels.0.iter()) {
            assert_eq!(&*actual.name, &*expected.name);
            assert_eq!(&*actual.value, &*expected.value);
        }
        assert_eq!(actual.points.len(), expected.points.len());
        for (actual, expected) in actual.points.iter().zip(expected.points.iter()) {
            assert_eq!(actual.time_ms, expected.time_ms);
            let (OwnedValue::Float(actual), OwnedValue::Float(expected)) =
                (&actual.value, &expected.value)
            else {
                panic!("float result")
            };
            assert_eq!(actual.to_bits(), expected.to_bits());
        }
    }
    assert_eq!(
        format!("{:?}", actual.annotations.iter().collect::<Vec<_>>()),
        format!("{:?}", expected.annotations.iter().collect::<Vec<_>>())
    );
}

#[test]
fn computed_selector_points_preserve_mixed_values_source_clocks_and_logical_statistics() {
    fn sample(index: usize) -> crate::value::Sample {
        use crate::{
            histogram::FloatHistogram,
            value::{STALE_NAN_BITS, Sample, SampleValue},
        };
        Sample {
            time_ms: index as i64 * 1000 + 137,
            start_time_ms: index as i64 * 1000 - 71,
            value: match index % 11 {
                0 => SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
                1 => SampleValue::FloatHistogram(FloatHistogram {
                    count: 2.0,
                    sum: 3.0,
                    ..FloatHistogram::default()
                }),
                2 => SampleValue::Float(f64::from_bits(0x7ff8_0000_0000_0001)),
                3 => SampleValue::Float(-0.0),
                _ => SampleValue::Float(index as f64),
            },
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for expression in [
                "max by(instance)(timestamp((counter_total)))",
                "time()-max by(instance)(timestamp((counter_total)))",
                "time()-max by(instance)(start_timestamp(counter_total offset 500ms))",
                "max_over_time((max by(instance)(timestamp(counter_total)))[4s:1s])",
                "sum by(instance)(counter_total)>bool 0",
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(64, page, 8);
                for (index, series) in provider.series.iter_mut().enumerate() {
                    series.source.sample = sample;
                    series.labels[1].1 = (index / 2).to_string().into_bytes();
                    series.labels[2].1 = (index % 2).to_string().into_bytes();
                }
                let mut options = EngineOptions {
                    delayed_name_removal: delayed,
                    start_timestamps: true,
                    lookback_ms: 1200,
                    ..EngineOptions::default()
                };
                options.parser.experimental_functions = true;
                let query = engine
                    .compile(expression.as_bytes(), options, &control)
                    .unwrap();
                let request = QueryRequest::Range {
                    start_ms: 4000,
                    end_ms: 62000,
                    step_ms: 1000,
                };
                check_reference(&query, &provider, request, &control, delayed, 0);
                drop(query);
                provider.assert_closed();
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn completed_windows_materialize_exact_nan_and_zero_bits_for_temporal_sort() {
    fn point(index: usize) -> crate::value::Sample {
        let bits = [
            0x7ff8_0000_0000_0001,
            0x8000_0000_0000_0000,
            0,
            0x3ff0_0000_0000_0000,
            0x7ff8_0000_0000_0002,
        ][index % 5];
        crate::value::Sample {
            value: crate::value::SampleValue::Float(f64::from_bits(bits)),
            ..crate::test_storage::counter(index)
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(22, page, 2);
            for series in &mut provider.series {
                series.source.sample = point;
            }
            let query = engine
                .compile(
                    b"quantile_over_time(.5,(min by(instance)(counter_total))[16s:1s])",
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..Default::default()
                    },
                    &control,
                )
                .unwrap();
            let request = QueryRequest::Range {
                start_ms: 16000,
                end_ms: 20000,
                step_ms: 1000,
            };
            let (actual, _) = query.collect(&provider, request, &control).unwrap();
            assert_eq!(actual.series.len(), 2);
            for series in &actual.series {
                assert_eq!(series.points.len(), 5);
                for (index, point) in series.points.iter().enumerate() {
                    assert_eq!(point.time_ms, 16000 + index as i64 * 1000);
                    let OwnedValue::Float(value) = point.value else {
                        panic!("expected float")
                    };
                    // Go's ordinal selection preserves the sign of the middle zero.
                    assert_eq!(
                        value.to_bits(),
                        if index == 1 { (-0.0f64).to_bits() } else { 0 }
                    );
                }
            }
            drop((actual, query));
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn computed_groups_reuse_final_cells_and_preserve_complete_fallback_results() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for expression in [
                "sum by(instance)(counter_total)/100",
                "time()-max by(instance)(timestamp(counter_total))",
                "sum by(instance)(counter_total)/on() group_left sum(counter_total)",
                "quantile_over_time(.95,(((sum by(instance)(counter_total))))[4s:1s])",
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(34, page, 32);
                for (index, series) in provider.series.iter_mut().enumerate() {
                    series.labels[1].1 = (index / 2).to_string().into_bytes();
                    series.labels[2].1 = (index % 2).to_string().into_bytes();
                }
                let query = engine
                    .compile(
                        expression.as_bytes(),
                        EngineOptions {
                            delayed_name_removal: delayed,
                            start_timestamps: delayed,
                            ..EngineOptions::default()
                        },
                        &control,
                    )
                    .unwrap();
                let request = QueryRequest::Range {
                    start_ms: 4000,
                    end_ms: 32000,
                    step_ms: 1000,
                };
                check_reference(&query, &provider, request, &control, delayed, 0);
                drop(query);
                provider.assert_closed();
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn dry_progress_preserves_sparse_stale_windows_and_annotations() {
    fn sparse(index: usize) -> crate::value::Sample {
        let value = if matches!(index % 12, 0 | 1 | 2 | 7 | 8) {
            f64::from_bits(crate::value::STALE_NAN_BITS)
        } else {
            index as f64
        };
        crate::value::Sample {
            value: crate::value::SampleValue::Float(value),
            ..crate::test_storage::counter(index)
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for expression in [
                "avg_over_time((sum by(instance)(counter_total))[2s:1s])",
                "quantile_over_time(2,(sum by(instance)(counter_total))[4s:1s])",
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(37, page, 4);
                for series in &mut provider.series {
                    series.source.sample = sparse;
                }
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
                let request = QueryRequest::Range {
                    start_ms: 4000,
                    end_ms: 36000,
                    step_ms: 1000,
                };
                check_reference(&query, &provider, request, &control, delayed, 0);
                drop(query);
                provider.assert_closed();
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn root_timestamp_group_reuses_preparation_and_previous_final_selector_cells() {
    for delayed in [false, true] {
        let engine = Engine::default();
        let control = Control::default();
        let mut provider = FixtureProvider::new(33, 17, 32);
        for (index, series) in provider.series.iter_mut().enumerate() {
            series.labels[1].1 = (index / 2).to_string().into_bytes();
            series.labels[2].1 = (index % 2).to_string().into_bytes();
        }
        let query = engine
            .compile(
                b"max by(instance)(timestamp(counter_total))",
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let request = QueryRequest::Range {
            start_ms: 4000,
            end_ms: 32000,
            step_ms: 1000,
        };
        let (actual, _) = query.collect(&provider, request, &control).unwrap();
        assert_eq!(actual.series.len(), 16);
        for series in &actual.series {
            assert_eq!(series.points.len(), 29);
            for (index, point) in series.points.iter().enumerate() {
                let t = 4 + index as i64;
                assert_eq!(point.time_ms, 1000 * t);
                let OwnedValue::Float(value) = point.value else {
                    panic!("expected timestamp")
                };
                assert_eq!(value.to_bits(), (t as f64).to_bits());
            }
        }
        drop((actual, query));
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}
