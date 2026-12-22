// SPDX-License-Identifier: GPL-3.0-or-later
//! Series whose labels are, become or look equal.
use super::*;

fn mixed_alias_provider(page: usize) -> FixtureProvider {
    use crate::histogram::FloatHistogram;
    use crate::testing::samples::{Sample, SampleValue};
    fn float(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(if index == 0 {
                1.0
            } else {
                f64::from_bits(0x7ff0_0000_0000_0002)
            }),
        }
    }
    fn histogram(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: 8.0,
                sum: 7.0,
                ..FloatHistogram::default()
            }),
        }
    }
    let mut provider = FixtureProvider::new(3, page, 2);
    for (index, name) in [b"a", b"b"].into_iter().enumerate() {
        provider.series[index].labels = vec![
            (b"__name__".to_vec(), name.to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
    }
    provider.series[0].source.sample = float;
    provider.series[1].source.sample = histogram;
    provider
}

#[test]
fn mixed_aliases_keep_typed_matrix_lists_and_distinct_vector_consumption() {
    for page in [1, 17, 1024] {
        let provider = mixed_alias_provider(page);
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            let mut settings = options(delayed);
            settings.lookback_ms = 500;
            for expression in ["-({job=\"x\"})", "+(-({job=\"x\"}))", "-(-({job=\"x\"}))"] {
                let query = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let (instant, _) = query
                    .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                    .unwrap();
                assert_eq!(instant.series.len(), 1, "{expression}/{delayed}");
                assert_eq!(instant.series[0].points.len(), 1);
                assert!(matches!(
                    instant.series[0].points[0].value,
                    OwnedValue::Histogram(_)
                ));
                let (range, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(range.series.len(), 1);
                assert_eq!(range.series[0].points.len(), 4);
                assert_eq!(
                    range.series[0]
                        .points
                        .iter()
                        .filter(|p| matches!(p.value, OwnedValue::Float(_)))
                        .count(),
                    1
                );
            }
            for (expression, eager_count, delayed_count) in [
                ("histogram_count(-({job=\"x\"}))", 0, 3),
                ("(-({job=\"x\"})) * 2", 1, 4),
                ("scalar(-({job=\"x\"}))", 3, 3),
            ] {
                let query = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let (range, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(
                    range.series.iter().map(|s| s.points.len()).sum::<usize>(),
                    if delayed { delayed_count } else { eager_count },
                    "{expression}/{delayed}"
                );
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn highest_invariant_boundary_checks_a_mixed_row_after_enclosing_consumers() {
    for page in [1, 17, 1024] {
        let provider = mixed_alias_provider(page);
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            for source in [
                "-({job=\"x\"} @ 1)",
                "+(-({job=\"x\"} @ 1))",
                "-(-({job=\"x\"} @ 1))",
                "-({job=\"x\"} @ start())",
                "(-({job=\"x\"} @ 1))*time()",
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                for request in [
                    QueryRequest::Instant { time_ms: 1000 },
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 1000,
                        step_ms: 1000,
                    },
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                ] {
                    let result = query.collect(&provider, request, &control);
                    if delayed {
                        assert!(result.is_ok(), "{source}/{request:?}");
                    } else {
                        assert!(
                            matches!(
                                result,
                                Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                                    "unexpected number of samples"
                                )))
                            ),
                            "{source}/{request:?}"
                        );
                    }
                }
            }
            for (source, empty) in [
                ("histogram_count(-({job=\"x\"} @ 1))", !delayed),
                ("(-({job=\"x\"} @ 1))*2", false),
                ("scalar(-({job=\"x\"} @ 1))", false),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let (result, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(result.series.is_empty(), empty, "{source}/{delayed}");
            }
            let query = engine
                .compile(b"timestamp(-({job=\"x\"} @ 1))", options(delayed), &control)
                .unwrap();
            let error = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap_err();
            if delayed {
                assert!(is_duplicate(&error));
            } else {
                assert!(matches!(
                    error,
                    ExecutionError::Evaluation(EvaluationError::Invalid(
                        "unexpected number of samples"
                    ))
                ));
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn vector_consumers_keep_histograms_before_the_first_collision_and_block_later_heads() {
    use crate::testing::samples::{Sample, SampleValue};
    fn float(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 - 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(if index == 1 {
                1.0
            } else {
                f64::from_bits(0x7ff0_0000_0000_0002)
            }),
        }
    }
    fn histogram(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 - 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 8.0,
                sum: 7.0,
                ..crate::histogram::FloatHistogram::default()
            }),
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = mixed_alias_provider(page);
        provider.series[0].source.sample = float;
        provider.series[1].source.sample = histogram;
        let engine = Engine::default();
        let control = Control::default();
        let mut settings = options(false);
        settings.lookback_ms = 500;
        for (source, times, values) in [
            ("histogram_count(-({job=\"x\"}))", &[-1000][..], &[-8.0][..]),
            (
                "timestamp(-({job=\"x\"}))",
                &[-1000, 0][..],
                &[-1.0, 0.0][..],
            ),
        ] {
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            let (result, _) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: -1000,
                        end_ms: 1000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(
                result.series[0]
                    .points
                    .iter()
                    .map(|point| point.time_ms)
                    .collect::<Vec<_>>(),
                times
            );
            for (point, expected) in result.series[0].points.iter().zip(values) {
                let OwnedValue::Float(value) = point.value else {
                    unreachable!()
                };
                assert_eq!(value, *expected);
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn pointwise_calls_check_output_duplicates_in_both_query_modes() {
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[1].labels = provider.series[0].labels.clone();
    provider.series[0].labels[0].1 = b"a".to_vec();
    provider.series[1].labels[0].1 = b"b".to_vec();
    for delayed in [false, true] {
        let query = engine
            .compile(b"timestamp({job=\"worker\"})", options(delayed), &control)
            .unwrap();
        assert!(matches!(
            query.collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control),
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                "vector cannot contain metrics with the same labelset"
            )))
        ));
        assert!(matches!(
            query.collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 2000,
                    step_ms: 1000
                },
                &control
            ),
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                "vector cannot contain metrics with the same labelset"
            )))
        ));
    }
    provider.assert_closed();
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn range_hash_collisions_wait_for_later_provider_errors_and_observe_controls() {
    const FIRST: &[u8] = b"Aaaaa\x00\x00\x00\x00\x00\x00\x00\x00";
    const SECOND: &[u8] = b"Bbbbb\x1d\x3c\xa5\x95\x96\x2f\x43\xdd";
    for page in [1, 17, 1024] {
        for prefix in [0, 2] {
            for mixed in [false, true] {
                for fail_later in [false, true] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let account = engine.accounting.query();
                    assert_ne!(FIRST, SECOND);
                    for value in [FIRST, SECOND] {
                        let mut labels =
                            crate::model::result::OwnedLabels::new(&account, MemoryKind::Workspace);
                        labels.push(b"a", value, &account, MemoryKind::Workspace);
                        assert_eq!(
                            crate::model::label_hash::full(&labels, &control, &account).unwrap(),
                            0x9c71_0b2e_3747_e3bd
                        );
                    }
                    drop(account);
                    let mut provider =
                        FixtureProvider::new(2, page, prefix + 2 + usize::from(fail_later));
                    for (index, series) in provider.series.iter_mut().enumerate() {
                        let value = if index == prefix {
                            FIRST.to_vec()
                        } else if index == prefix + 1 {
                            if prefix == 0 { SECOND } else { FIRST }.to_vec()
                        } else {
                            format!("unique{index}").into_bytes()
                        };
                        series.labels = vec![
                            (b"__name__".to_vec(), b"m".to_vec()),
                            (b"a".to_vec(), value),
                        ];
                    }
                    if mixed {
                        provider.series[prefix + 1].source.sample = native_range_sample;
                    }
                    if fail_later {
                        provider.series[prefix + 2].source.fail_position = Some(0);
                    }
                    let query = engine
                        .compile(b"avg_over_time(m[5m])", EngineOptions::default(), &control)
                        .unwrap();
                    let request = QueryRequest::Instant { time_ms: 2000 };
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    if fail_later {
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(bytes)
                            ))) if &**bytes == b"injected page failure"
                        ));
                    } else if prefix == 0 {
                        // Distinct complete labels remain separate on a true 64-bit hash alias.
                        assert!(report.result.is_ok());
                        assert_eq!(report.observations.output_samples, 2);
                    } else {
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                                "vector cannot contain metrics with the same labelset"
                            )))
                        ));
                    }
                    if fail_later || prefix != 0 {
                        assert!(sink.begun && sink.aborted && !sink.committed);
                        assert_eq!(sink.chunks, 0);
                        assert_eq!(report.observations.output_samples, 0);
                        report.assert_retained_callback_error_memory();
                    } else {
                        assert!(sink.begun && sink.committed && !sink.aborted);
                    }
                    assert!(report.annotations.is_empty());
                    for series in &provider.series[..prefix + 2] {
                        assert!(
                            series
                                .source
                                .counters
                                .samples_returned
                                .load(Ordering::Relaxed)
                                > 0
                        );
                    }
                    provider.assert_closed();
                    drop(report);
                    if prefix == 2 && !mixed && !fail_later {
                        // Cancel at the first page of the last member, after its peers were read.
                        provider.series[prefix + 1].source.cancel_position = Some(0);
                        let cancelled = Control::default();
                        let mut sink = RecordingSink::default();
                        let report =
                            query.execute_reported(&provider, request, &cancelled, &mut sink);
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Interrupted(Interrupted::Cancelled)
                            )))
                        ));
                        assert!(sink.begun && sink.aborted && !sink.committed);
                        assert_eq!(sink.chunks, 0);
                        report.assert_retained_callback_error_memory();
                        provider.assert_closed();
                    }
                    drop(query);
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn unequal_labels_with_the_same_full_hash_keep_separate_timelines() {
    // Go mergeSeriesWithSameLabelset keys only on Hash. The embedding preserves distinct labels on a true 64-bit alias.
    let [first_value, second_value] =
        crate::testing::test_storage::FULL_LABEL_HASH_COLLISION_VALUES;
    fn first(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: [1000, 2000][index],
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(if index == 0 {
                -0.0
            } else {
                f64::from_bits(crate::model::value::STALE_NAN_BITS)
            }),
        }
    }
    fn second(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: [1000, 3000][index],
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(f64::from_bits(if index == 0 {
                crate::model::value::STALE_NAN_BITS
            } else {
                0x7ff8_0000_0000_0073
            })),
        }
    }
    let engine = Engine::default();
    let account = engine.accounting.query();
    let control = Control::default();
    for value in [first_value, second_value] {
        let mut labels = crate::model::result::OwnedLabels::new(&account, MemoryKind::Workspace);
        labels.push(b"a", value, &account, MemoryKind::Workspace);
        assert_eq!(
            crate::model::label_hash::full(&labels, &control, &account).unwrap(),
            0x9c71_0b2e_3747_e3bd
        );
    }
    for page in [1, 17, 1024] {
        for overlap in [false, true] {
            let mut provider = FixtureProvider::new(2, page, 2);
            for (index, value) in [first_value, second_value].into_iter().enumerate() {
                provider.series[index].labels = vec![
                    (b"a".to_vec(), value.to_vec()),
                    (
                        b"id".to_vec(),
                        [b"first".as_slice(), b"second"][index].to_vec(),
                    ),
                ];
            }
            if !overlap {
                provider.series[0].source.sample = first;
                provider.series[1].source.sample = second;
            }
            let query = engine
                .compile(
                    b"label_replace({id=~\".+\"},\"id\",\"\",\"id\",\".*\")",
                    EngineOptions {
                        lookback_ms: 1500,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let result = query.collect(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 4000,
                    step_ms: 1000,
                },
                &control,
            );
            let (result, observed) = result.unwrap();
            assert_eq!(result.series.len(), 2);
            for (series, label) in result.series.iter().zip([first_value, second_value]) {
                assert_eq!(series.labels.0.len(), 1);
                assert_eq!(&*series.labels.0[0].name, b"a");
                assert_eq!(&*series.labels.0[0].value, label);
                let actual: Vec<_> = series
                    .points
                    .iter()
                    .map(|point| (point.time_ms, float_bits(point)))
                    .collect();
                // A point at 2s remains in the 1.5s lookback at 3s. A stale marker ends the carry.
                let expected = if overlap {
                    vec![
                        (1000, 1.0f64.to_bits()),
                        (2000, 2.0f64.to_bits()),
                        (3000, 2.0f64.to_bits()),
                    ]
                } else if label == first_value {
                    vec![(1000, (-0.0f64).to_bits())]
                } else {
                    vec![(3000, 0x7ff8_0000_0000_0073), (4000, 0x7ff8_0000_0000_0073)]
                };
                assert_eq!(actual, expected);
            }
            assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
            provider.assert_closed();
        }
    }
}

#[test]
fn histogram_hash_aliases_preserve_call_and_publication_boundaries() {
    fn native(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::FloatHistogram(
                crate::histogram::FloatHistogram {
                    zero_threshold: 1.0,
                    zero_count: 2.0,
                    count: 2.0,
                    ..Default::default()
                },
            ),
        }
    }
    fn first(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native(index);
        if index == 1 {
            sample.value = crate::testing::samples::SampleValue::Float(f64::from_bits(
                crate::model::value::STALE_NAN_BITS,
            ));
        }
        sample
    }
    fn second(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native(index);
        sample.time_ms = [1000, 3000][index];
        if index == 0 {
            sample.value = crate::testing::samples::SampleValue::Float(f64::from_bits(
                crate::model::value::STALE_NAN_BITS,
            ));
        }
        sample
    }
    let values = crate::testing::test_storage::FULL_LABEL_HASH_COLLISION_VALUES;
    let engine = Engine::default();
    let control = Control::default();
    for expression in [
        b"histogram_quantile(1,{__name__=~\"n.+\"})".as_slice(),
        b"histogram_fraction(-1,1,{__name__=~\"n.+\"})",
    ] {
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                for overlap in [false, true] {
                    let mut input = FixtureProvider::new(2, page, 2);
                    for (ordinal, row) in input.series.iter_mut().enumerate() {
                        row.labels = vec![
                            (b"__name__".to_vec(), [b"n0", b"n1"][ordinal].to_vec()),
                            (b"a".to_vec(), values[ordinal].to_vec()),
                        ];
                        row.source.sample = if overlap {
                            native
                        } else if ordinal == 0 {
                            first
                        } else {
                            second
                        };
                    }
                    let compiled = engine
                        .compile(
                            expression,
                            EngineOptions {
                                lookback_ms: 1500,
                                delayed_name_removal: delayed,
                                ..EngineOptions::default()
                            },
                            &control,
                        )
                        .unwrap();
                    let request = QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 4000,
                        step_ms: 1000,
                    };
                    let result = compiled.collect(&input, request, &control);
                    // Upstream rangeEval compares the immediate per-tick hashes. Delayed
                    // removal still has distinct metric names while the call is running.
                    if overlap && !delayed {
                        assert!(is_duplicate(&result.unwrap_err()));
                        input.assert_closed();
                        continue;
                    }
                    let (result, observed) = result.unwrap();
                    assert_eq!(result.series.len(), 2);
                    for (row, label) in result.series.iter().zip(values) {
                        assert_eq!(row.labels.0.len(), 1);
                        assert_eq!(&*row.labels.0[0].name, b"a");
                        assert_eq!(&*row.labels.0[0].value, label);
                        // The histograms occupy only the zero bucket. Both maps yield 1.
                        let times: &[i64] = if overlap {
                            &[1000, 2000, 3000]
                        } else if label == values[0] {
                            &[1000]
                        } else {
                            &[3000, 4000]
                        };
                        let actual: Vec<_> = row
                            .points
                            .iter()
                            .map(|point| (point.time_ms, float_bits(point)))
                            .collect();
                        let expected: Vec<_> =
                            times.iter().map(|&t| (t, 1.0f64.to_bits())).collect();
                        assert_eq!(actual, expected);
                    }
                    assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
                    input.assert_closed();
                }
            }
        }
    }
}

#[test]
fn a_label_with_an_empty_value_is_no_label() {
    let label = |name: &[u8], value: &[u8]| (name.to_vec(), value.to_vec());
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[0].labels = vec![
        label(b"__name__", b"m"),
        label(b"id", b"1"),
        label(b"job", b""),
    ];
    provider.series[1].labels = vec![label(b"__name__", b"m"), label(b"id", b"2")];
    provider.series[1].source.sample = second_value;
    let engine = Engine::default();
    let control = Control::default();
    let collect = |provider: &FixtureProvider, expression: &[u8], delayed| {
        let query = engine
            .compile(expression, options(delayed), &control)
            .unwrap();
        query
            .collect(provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .map(|(result, _)| {
                let rows = result.series.iter().map(|row| {
                    let labels = row.labels.0.iter();
                    let labels = labels.map(|label| (label.name.to_vec(), label.value.to_vec()));
                    (labels.collect::<Vec<_>>(), float_bits(&row.points[0]))
                });
                rows.collect::<Vec<_>>()
            })
    };
    let both = vec![
        (provider.series[0].labels[..2].to_vec(), 1.0f64.to_bits()),
        (provider.series[1].labels.clone(), 2.0f64.to_bits()),
    ];
    let one_group = vec![(vec![], 3.0f64.to_bits())];
    for delayed in [false, true] {
        for (expression, expected) in [
            (&b"m"[..], &both),
            (b"m{job=\"\"}", &both),
            (b"m{job!=\"\"}", &vec![]),
            (b"sum by(job)(m)", &one_group),
            (b"sum without(id)(m)", &one_group),
        ] {
            assert_eq!(&collect(&provider, expression, delayed).unwrap(), expected);
        }
    }
    // The provider's labels are validated as it delivered them: an empty value hides no broken rule.
    for (name, message) in [
        (&b""[..], "empty label name"),
        (b"id", "label names are not unique and sorted"),
    ] {
        let mut broken = FixtureProvider::new(1, 1, 1);
        broken.series[0].labels = vec![label(b"__name__", b"m"), label(b"id", b"1")];
        let position = if name.is_empty() { 0 } else { 2 };
        broken.series[0].labels.insert(position, label(name, b""));
        assert!(matches!(
            collect(&broken, b"m", false),
            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Invalid(actual))))
                if actual == message
        ));
        broken.assert_closed();
    }
    provider.assert_closed();
}

#[test]
fn child_duplicate_errors_cannot_be_hidden_by_a_fold_or_filter() {
    let mut provider = FixtureProvider::new(1, 1, 2);
    for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
        series.labels = vec![
            (b"__name__".to_vec(), name.to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
    }
    provider.series[1].source.sample = second_value;
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        for (expression, output) in [
            (&b"sum({__name__=~\"a|b\",job=\"x\"}+0)"[..], Some(3.0)),
            (&b"sum(({__name__=~\"a|b\",job=\"x\"}+0)>100)"[..], None),
        ] {
            let query = engine
                .compile(expression, options(delayed), &control)
                .unwrap();
            let result =
                query.collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
            if !delayed {
                assert!(is_duplicate(&result.unwrap_err()));
            } else {
                let (result, _) = result.unwrap();
                assert_eq!(result.series.len(), usize::from(output.is_some()));
                if let Some(value) = output {
                    assert_eq!(float_bits(&result.series[0].points[0]), f64::to_bits(value));
                }
            }
        }
    }
    provider.assert_closed();
}

fn early_rate(index: usize) -> crate::testing::samples::Sample {
    crate::testing::samples::Sample {
        time_ms: if index == 0 { 100 } else { 900 },
        start_time_ms: 0,
        value: crate::testing::samples::SampleValue::Float(index as f64),
    }
}

fn late_rate(index: usize) -> crate::testing::samples::Sample {
    let mut sample = early_rate(index);
    sample.time_ms += 1000;
    sample
}

#[test]
fn mapped_range_order_is_deterministic_but_instant_and_fixed_order_are_preserved() {
    fn positive_zero(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.value = crate::testing::samples::SampleValue::Float(0.0);
        sample
    }
    fn negative_zero(index: usize) -> crate::testing::samples::Sample {
        let mut sample = positive_zero(index);
        sample.value = crate::testing::samples::SampleValue::Float(-0.0);
        sample
    }
    fn native_positive(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native_range_sample(index);
        let crate::testing::samples::SampleValue::FloatHistogram(histogram) = &mut sample.value
        else {
            unreachable!()
        };
        histogram.sum = 0.0;
        sample
    }
    fn native_negative(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native_positive(index);
        let crate::testing::samples::SampleValue::FloatHistogram(histogram) = &mut sample.value
        else {
            unreachable!()
        };
        histogram.sum = -0.0;
        sample
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for native in [false, true] {
                let mut provider = FixtureProvider::new(1, page, 2);
                provider.series[0].labels[1].1 = b"b".to_vec();
                provider.series[1].labels[1].1 = b"a".to_vec();
                provider.series[0].source.sample = if native {
                    native_positive
                } else {
                    positive_zero
                };
                provider.series[1].source.sample = if native {
                    native_negative
                } else {
                    negative_zero
                };
                let engine = Engine::default();
                let control = Control::default();
                let mapped = if native {
                    "histogram_sum(counter_total)"
                } else {
                    "counter_total * 1"
                };
                let fixed = if native {
                    "histogram_sum(counter_total @ 1)"
                } else {
                    "counter_total @ 1 * 1"
                };
                for (expression, request, expected) in [
                    (
                        format!("1 / min({mapped}) > bool 0"),
                        QueryRequest::Instant { time_ms: 1000 },
                        1.0f64,
                    ),
                    (
                        format!("1 / min({mapped}) > bool 0"),
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        // The two-entry range map takes Go rotation zero (DESIGN 9).
                        // b's +0 is inserted first and min keeps the first equal value.
                        1.0,
                    ),
                    (
                        format!("1 / min({fixed}) > bool 0"),
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        1.0,
                    ),
                ] {
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let (result, _) = query.collect(&provider, request, &control).unwrap();
                    assert_eq!(result.series.len(), 1, "{expression}");
                    assert!(
                        result.series[0]
                            .points
                            .iter()
                            .all(|point| float_bits(point) == expected.to_bits()),
                        "{expression}"
                    );
                    provider.assert_closed();
                    drop(query);
                    drop(result);
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn mapped_ranges_merge_disjoint_projected_aliases_at_the_source_boundary() {
    fn early(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native_range_sample(index);
        let crate::testing::samples::SampleValue::FloatHistogram(histogram) = &mut sample.value
        else {
            unreachable!()
        };
        histogram.sum = if index == 0 {
            4.0
        } else {
            f64::from_bits(crate::model::value::STALE_NAN_BITS)
        };
        sample
    }
    fn late(_: usize) -> crate::testing::samples::Sample {
        let mut sample = early(0);
        sample.time_ms = 3000;
        sample
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for distinct_units in [false, true] {
                let mut provider = FixtureProvider::new(2, page, 2);
                for (index, series) in provider.series.iter_mut().enumerate() {
                    series.labels = vec![
                        (
                            b"__name__".to_vec(),
                            if index == 0 { b"a" } else { b"b" }.to_vec(),
                        ),
                        (b"__type__".to_vec(), b"histogram".to_vec()),
                        (
                            b"__unit__".to_vec(),
                            if index == 1 && distinct_units {
                                &b"bytes"[..]
                            } else {
                                b"seconds"
                            }
                            .to_vec(),
                        ),
                        (b"job".to_vec(), b"x".to_vec()),
                    ];
                }
                provider.series[0].source.sample = early;
                provider.series[1].source.sample = late;
                provider.series[1].source.count = 1;
                let engine = Engine::default();
                let control = Control::default();
                // Pinned Go rangeEval and unary cleanup merge aliases only at their owners.
                for (expression, negative) in [
                    (&b"histogram_sum({job=\"x\"})"[..], false),
                    (&b"-(histogram_sum({job=\"x\"}))"[..], true),
                ] {
                    let query = engine
                        .compile(expression, options(delayed), &control)
                        .unwrap();
                    let (result, _) = query
                        .collect(
                            &provider,
                            QueryRequest::Range {
                                start_ms: 1500,
                                end_ms: 3500,
                                step_ms: 1000,
                            },
                            &control,
                        )
                        .unwrap();
                    let separate = distinct_units && !negative && !delayed;
                    assert_eq!(result.series.len(), if separate { 2 } else { 1 });
                    let mut times = result
                        .series
                        .iter()
                        .flat_map(|row| row.points.iter().map(|point| point.time_ms))
                        .collect::<Vec<_>>();
                    times.sort_unstable();
                    assert_eq!(times, [1500, 3500]);
                    let expected = if negative { -4.0f64 } else { 4.0 };
                    assert!(result.series.iter().all(|row| {
                        row.points
                            .iter()
                            .all(|point| float_bits(point) == expected.to_bits())
                    }));
                    provider.assert_closed();
                    drop(query);
                    drop(result);
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn range_function_duplicate_detection_includes_disjoint_timelines() {
    let mut provider = FixtureProvider::new(2, 1, 2);
    for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
        series.labels = vec![
            (b"__name__".to_vec(), name.to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
    }
    provider.series[0].source.sample = early_rate;
    provider.series[1].source.sample = late_rate;
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        let query = engine
            .compile(
                b"sum(rate({__name__=~\"a|b\"}[1s]))",
                options(delayed),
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
        if !delayed {
            assert!(is_duplicate(&report.result.unwrap_err()));
            assert!(report.annotations.is_empty());
        } else {
            let result = report.result.unwrap();
            assert_eq!(report.annotations.len(), 2);
            for (entry, name) in report.annotations.iter().zip([b"a", b"b"]) {
                assert_eq!(
                    entry.kind,
                    crate::model::annotations::AnnotationKind::PossibleNonCounter
                );
                assert!(entry.message.ends_with(if name == b"a" {
                    &b"\"a\" (1:10)"[..]
                } else {
                    &b"\"b\" (1:10)"[..]
                }));
            }
            assert_eq!(result.series.len(), 1);
            assert_eq!(
                result.series[0]
                    .points
                    .iter()
                    .map(float_bits)
                    .collect::<Vec<_>>(),
                vec![1.125f64.to_bits(); 2]
            );
        }
    }
    provider.assert_closed();
}

#[test]
fn source_group_hash_delimiters_can_merge_distinct_byte_labelsets() {
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[0].labels = vec![
        (b"__name__".to_vec(), b"m".to_vec()),
        (b"a".to_vec(), b"b\xffc\xffd".to_vec()),
        (b"id".to_vec(), b"one".to_vec()),
    ];
    provider.series[1].labels = vec![
        (b"__name__".to_vec(), b"m".to_vec()),
        (b"a".to_vec(), b"b".to_vec()),
        (b"c".to_vec(), b"d".to_vec()),
        (b"id".to_vec(), b"two".to_vec()),
    ];
    provider.series[1].source.sample = second_value;
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        // Both selected keys encode as a FF b FF c FF d FF. The first
        // member supplies the published labels and the two floats add to 3.
        for expression in [
            "sum by(a,c)(m)",
            "sum without(id)(m)",
            "sum by(a,c)(abs(m))",
            "sum without(id)(abs(m))",
        ] {
            let query = engine
                .compile(expression.as_bytes(), options(delayed), &control)
                .unwrap();
            let (result, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(float_bits(&result.series[0].points[0]), 3.0f64.to_bits());
            assert_eq!(result.series[0].labels.0.len(), 1);
            assert_eq!(&*result.series[0].labels.0[0].value, b"b\xffc\xffd");
        }
    }
    provider.assert_closed();
}

#[test]
fn a_group_first_productive_later_still_precedes_a_first_step_group() {
    fn late(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(0.0),
        }
    }
    fn negative(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(-0.0),
        }
    }
    fn positive(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(0.0),
        }
    }
    fn last(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(1.0),
        }
    }
    // The other 62 groups have no sample at the first step. Few groups are put in order in another
    // way than many.
    let mut provider = FixtureProvider::new(1, 1, 65);
    for (index, series) in provider.series.iter_mut().enumerate() {
        series.labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (b"group".to_vec(), format!("other{index}").into_bytes()),
        ];
        series.source.sample = last;
    }
    for (series, (group, id, sample)) in provider.series.iter_mut().zip([
        (
            b"a",
            b"A",
            late as fn(usize) -> crate::testing::samples::Sample,
        ),
        (b"b", b"B", negative),
        (b"a", b"C", positive),
    ]) {
        series.labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (b"group".to_vec(), group.to_vec()),
            (b"id".to_vec(), id.to_vec()),
        ];
        series.source.sample = sample;
    }
    let engine = Engine::default();
    let control = Control::default();
    for (delayed, inner) in [false, true].into_iter().flat_map(|delayed| {
        [
            "min by(group)(m)",
            "min by(group)(m{id!=\"\"})",
            "quantile by(group)(0.5, m)",
            "quantile by(group)(0.5, m{id!=\"\"})",
        ]
        .map(|q| (delayed, q))
    }) {
        let query = engine
            .compile(
                format!("min({inner})").as_bytes(),
                options(delayed),
                &control,
            )
            .unwrap();
        let (result, _) = query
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
        assert_eq!(result.series.len(), 1);
        assert_eq!(
            result.series[0]
                .points
                .iter()
                .map(float_bits)
                .collect::<Vec<_>>(),
            vec![0, 0],
            "{inner}"
        );
    }
    provider.assert_closed();
}

#[test]
fn delayed_cleanup_merges_disjoint_output_chunks_into_one_series() {
    let mut provider = FixtureProvider::new(2, 1, 2);
    for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
        series.labels = vec![
            (b"__name__".to_vec(), name.to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
    }
    provider.series[0].source.sample = early_rate;
    provider.series[1].source.sample = late_rate;
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(b"rate({__name__=~\"a|b\"}[1s])", options(true), &control)
        .unwrap();
    let (result, _) = query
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
    assert_eq!(result.series.len(), 1);
    assert_eq!(
        result.series[0]
            .points
            .iter()
            .map(|point| (point.time_ms, float_bits(point)))
            .collect::<Vec<_>>(),
        vec![(1000, 1.125f64.to_bits()), (2000, 1.125f64.to_bits())]
    );
    provider.assert_closed();
}
