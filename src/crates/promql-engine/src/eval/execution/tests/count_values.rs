// SPDX-License-Identifier: GPL-3.0-or-later
//! count_values().
use super::*;

#[test]
fn count_values_preserves_distinct_text_and_changing_output_identities() {
    use crate::testing::samples::{Sample, SampleValue};
    fn first(index: usize) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float([0.0, 1.0, -0.0][index]),
        }
    }
    fn second(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float([1.0, 1.0, f64::from_bits(0xfff8_0000_0000_0042)][index]),
            ..first(index)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(3, page, 2);
        provider.series[0].source.sample = first;
        provider.series[1].source.sample = second;
        for delayed in [false, true] {
            let query = engine
                .compile(
                    b"count_values((\"v\"), counter_total)",
                    options(delayed),
                    &control,
                )
                .unwrap();
            let (result, observations) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 0,
                        end_ms: 2000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            let actual: std::collections::BTreeMap<_, _> = result
                .series
                .iter()
                .map(|series| {
                    let labels: Vec<_> = series
                        .labels
                        .0
                        .iter()
                        .map(|label| (label.name.to_vec(), label.value.to_vec()))
                        .collect();
                    let points: Vec<_> = series
                        .points
                        .iter()
                        .map(|point| (point.time_ms, float_bits(point)))
                        .collect();
                    (labels, points)
                })
                .collect();
            let expected: std::collections::BTreeMap<_, _> = [
                (b"-0".as_slice(), vec![(2000, 1.0_f64.to_bits())]),
                (b"0", vec![(0, 1.0_f64.to_bits())]),
                (
                    b"1",
                    vec![(0, 1.0_f64.to_bits()), (1000, 2.0_f64.to_bits())],
                ),
                (b"NaN", vec![(2000, 1.0_f64.to_bits())]),
            ]
            .into_iter()
            .map(|(value, points)| (vec![(b"v".to_vec(), value.to_vec())], points))
            .collect();
            assert_eq!(actual, expected);
            assert_eq!(result.series.len(), expected.len());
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
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn count_values_invalid_name_precedes_child_expansion_and_retains_quoted_bytes() {
    let engine = Engine::default();
    let control = Control::default();
    let provider = FixtureProvider::new(1, 1, 1);
    for (source, expected) in [
        (
            b"count_values(\"\",counter_total)".as_slice(),
            b"invalid label name \"\"".as_slice(),
        ),
        (
            b"count_values(\"a\\xc5z\",counter_total)",
            b"invalid label name \"a\\xc5z\"",
        ),
    ] {
        let selected = provider.counts.selections_opened.load(Ordering::SeqCst);
        let query = engine
            .compile(source, EngineOptions::default(), &control)
            .unwrap();
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 0 }, &control);
        let Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) = &report.result
        else {
            panic!("expected byte-preserving name error: {:?}", report.result);
        };
        assert_eq!(&**message, expected);
        // Source selections open upfront; name validation precedes their expansion.
        assert_eq!(
            provider.counts.selections_opened.load(Ordering::SeqCst),
            selected + 1
        );
        assert_eq!(provider.counts.series_opened.load(Ordering::SeqCst), 0);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::SeqCst),
            0
        );
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn count_values_preserves_raw_custom_histogram_fields_until_string_evaluation() {
    use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn zero(_: usize) -> Sample {
        Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                schema: CUSTOM_BUCKETS_SCHEMA,
                count: 1.0,
                sum: 1.0,
                zero_count: 1.0,
                ..FloatHistogram::default()
            }),
        }
    }
    fn nan(_: usize) -> Sample {
        let mut result = zero(0);
        let SampleValue::FloatHistogram(histogram) = &mut result.value else {
            unreachable!()
        };
        histogram.zero_count = f64::from_bits(0xfff8_0000_0000_0042);
        result
    }
    fn negative(_: usize) -> Sample {
        let mut result = zero(0);
        let SampleValue::FloatHistogram(histogram) = &mut result.value else {
            unreachable!()
        };
        histogram.zero_count = 0.0;
        histogram.negative_spans = Some(
            vec![Span {
                offset: 1,
                length: 1,
            }]
            .into(),
        );
        histogram.negative_buckets = Some(vec![0.0].into());
        result
    }
    let engine = Engine::default();
    let control = Control::default();
    for page in [1, 17, 1024] {
        for settings in [options(false), options(true)] {
            for (sample, expected) in [
                (
                    zero as fn(usize) -> Sample,
                    b"histograms with custom buckets have no zero bucket".as_slice(),
                ),
                (nan, b"histograms with custom buckets have no zero bucket"),
                (
                    negative,
                    b"index 1 out of bounds for custom bounds of length 0",
                ),
            ] {
                let mut provider = FixtureProvider::new(1, page, 1);
                provider.series[0].source.sample = sample;
                let query = engine
                    .compile(b"count_values(\"v\",counter_total)", settings, &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 0 },
                    &control,
                );
                let Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) =
                    &report.result
                else {
                    panic!("expected source custom-field error: {:?}", report.result);
                };
                assert_eq!(&**message, expected);
                provider.assert_closed();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn count_values_plural_results_precede_lookup_work_bound() {
    use crate::testing::samples::{Sample, SampleValue};
    use std::collections::BTreeMap;
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(if index == 1 { 8.0 } else { 7.0 }),
        }
    }
    let mut growth = Vec::new();
    let mut complete = 0;
    for count in [0, 1, 2, 16, 64, 128, 256] {
        for delayed in [false, true] {
            for range in [false, true] {
                for (family, expression) in [
                    ("plural", "count_values by(id)(\"value\",m)"),
                    ("repeat", "count_values(\"value\",m)"),
                    (
                        "nested",
                        "count_values by(id)(\"outer\",count_values by(id)(\"value\",m))",
                    ),
                ] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut provider = FixtureProvider::new(3, 17, count);
                    for (index, series) in provider.series.iter_mut().enumerate() {
                        series.labels = vec![
                            (b"__name__".to_vec(), b"m".to_vec()),
                            (b"id".to_vec(), index.to_string().into_bytes()),
                        ];
                        series.source.sample = sample;
                    }
                    let query = engine
                        .compile(
                            expression.as_bytes(),
                            EngineOptions {
                                lookback_ms: 1,
                                delayed_name_removal: delayed,
                                ..EngineOptions::default()
                            },
                            &control,
                        )
                        .unwrap();
                    let request = if range {
                        QueryRequest::Range {
                            start_ms: 0,
                            end_ms: 2000,
                            step_ms: 1000,
                        }
                    } else {
                        QueryRequest::Instant { time_ms: 1000 }
                    };
                    let (result, observed) = query.collect(&provider, request, &control).unwrap();
                    let mut expected = BTreeMap::<Vec<(Vec<u8>, Vec<u8>)>, Vec<(i64, u64)>>::new();
                    for time in if range {
                        vec![0, 1000, 2000]
                    } else {
                        vec![1000]
                    } {
                        for index in 0..if family == "repeat" {
                            usize::from(count != 0)
                        } else {
                            count
                        } {
                            let value = if family == "nested" {
                                b"1".to_vec()
                            } else if time == 1000 {
                                b"8".to_vec()
                            } else {
                                b"7".to_vec()
                            };
                            let labels = if family == "repeat" {
                                vec![(b"value".to_vec(), value)]
                            } else {
                                vec![
                                    (b"id".to_vec(), index.to_string().into_bytes()),
                                    (
                                        if family == "nested" {
                                            b"outer".to_vec()
                                        } else {
                                            b"value".to_vec()
                                        },
                                        value,
                                    ),
                                ]
                            };
                            expected.entry(labels).or_default().push((
                                time,
                                (if family == "repeat" {
                                    count as f64
                                } else {
                                    1.0
                                })
                                .to_bits(),
                            ));
                        }
                    }
                    let mut actual: Vec<_> = result
                        .series
                        .iter()
                        .map(|row| {
                            let labels: Vec<_> = row
                                .labels
                                .0
                                .iter()
                                .map(|label| (label.name.to_vec(), label.value.to_vec()))
                                .collect();
                            let points: Vec<_> = row
                                .points
                                .iter()
                                .map(|point| {
                                    let OwnedValue::Float(value) = point.value else {
                                        panic!("float count")
                                    };
                                    (point.time_ms, value.to_bits())
                                })
                                .collect();
                            (labels, points)
                        })
                        .collect();
                    // Go emits instant count_values groups by iterating a map.
                    // Range matrices are sorted by labels by the query result owner.
                    if !range {
                        actual.sort_by(|left, right| left.0.cmp(&right.0));
                    }
                    assert_eq!(
                        actual,
                        expected.into_iter().collect::<Vec<_>>(),
                        "count={count} delayed={delayed} range={range} family={family}"
                    );
                    assert!(result.annotations.is_empty());
                    let points: usize = result.series.iter().map(|row| row.points.len()).sum();
                    assert_eq!(observed.output_samples, points as u64);
                    assert_eq!(
                        observed.statistics.samples.total_queryable_samples,
                        (count * if range { 3 } else { 1 }) as u64
                    );
                    assert!(!observed.counter_overflowed);
                    provider.assert_closed();
                    if count != 0 {
                        // Each source member has one live selector cursor at the tick.
                        assert_eq!(
                            provider.series[0]
                                .source
                                .counters
                                .peak
                                .load(Ordering::SeqCst),
                            provider.series.len()
                        );
                    }
                    if count == 256 && !range && family != "repeat" {
                        growth.push((family, observed.work));
                    }
                    drop((result, query));
                    engine.accounting.snapshot().assert_memory_released();
                    complete += 1;
                }
            }
        }
    }
    assert_eq!(complete, 84);
    for (family, work) in growth {
        assert!(
            work <= if family == "plural" { 300_000 } else { 700_000 },
            "plural count_values lookup must avoid repeated metadata walks: family={family}, work={work}"
        );
    }
}

#[test]
fn nested_count_values_reads_each_child_once_per_activation() {
    let engine = Engine::default();
    let control = Control::default();
    for metrics in [32, 64] {
        for depth in [1, 2, 4, 8] {
            let provider = FixtureProvider::new(1, 1, metrics);
            let mut source = "counter_total".to_owned();
            for level in 0..depth {
                source = format!("count_values(\"v{level}\",{source})");
            }
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let (result, observations) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(result.series[0].labels.0.len(), 1);
            assert_eq!(
                &*result.series[0].labels.0[0].name,
                format!("v{}", depth - 1).as_bytes()
            );
            let expected_label = match depth {
                1 => "1".to_owned(),
                2 => metrics.to_string(),
                _ => "1".to_owned(),
            };
            assert_eq!(
                &*result.series[0].labels.0[0].value,
                expected_label.as_bytes()
            );
            assert_eq!(result.series[0].points.len(), 1);
            let OwnedValue::Float(value) = result.series[0].points[0].value else {
                unreachable!()
            };
            assert_eq!(value, if depth == 1 { metrics as f64 } else { 1.0 });
            let counts = &provider.series[0].source.counters;
            assert!(
                counts.opened.load(Ordering::SeqCst) <= metrics * (depth + 3),
                "depth={depth}"
            );
            // All nested aggregations share the one leaf over metrics members.
            assert_eq!(counts.peak.load(Ordering::SeqCst), metrics);
            assert!(
                observations.samples_fetched <= (metrics * (depth + 3)) as u64,
                "depth={depth}"
            );
            assert!(result.annotations.is_empty());
            provider.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}
