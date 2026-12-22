// SPDX-License-Identifier: GPL-3.0-or-later
//! Functions and operators that map each sample to one.
use super::*;

#[test]
fn native_maps_preserve_results_and_apply_source_copy_between_operators() {
    use crate::histogram::{FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                schema: -53,
                count: 3.0,
                sum: 5.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 2,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0, 2.0].into()),
                custom_values: Some(vec![1.0].into()),
                ..FloatHistogram::default()
            }),
        }
    }
    // Pinned Go Copy canonicalizes custom zero_count before each arithmetic operator.
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(3, page, 1);
        provider.series[0].source.sample = sample;
        provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            for (source, zero, count, sum) in [
                ("m / 0", f64::NAN, f64::INFINITY, f64::INFINITY),
                ("+(m / 0)", f64::NAN, f64::INFINITY, f64::INFINITY),
                ("(m / 0) * -1", -0.0, f64::NEG_INFINITY, f64::NEG_INFINITY),
                ("-(m / 0)", -0.0, f64::NEG_INFINITY, f64::NEG_INFINITY),
                ("m * 0", 0.0, 0.0, 0.0),
                ("m * -1", -0.0, -3.0, -5.0),
                ("-m", -0.0, -3.0, -5.0),
                ("-(-m)", -0.0, 3.0, 5.0),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                for request in [
                    QueryRequest::Instant { time_ms: 3500 },
                    QueryRequest::Range {
                        start_ms: 1500,
                        end_ms: 3500,
                        step_ms: 1000,
                    },
                ] {
                    let (result, _) = query.collect(&provider, request, &control).unwrap();
                    assert!(result.annotations.is_empty());
                    assert_eq!(result.series.len(), 1);
                    assert!(result.series[0].labels.0.is_empty());
                    for point in result.series[0].points.iter() {
                        let OwnedValue::Histogram(value) = &point.value else {
                            unreachable!()
                        };
                        let value = value.as_ref();
                        if zero.is_nan() {
                            assert!(value.zero_count.is_nan(), "{source}");
                        } else {
                            assert_eq!(value.zero_count.to_bits(), zero.to_bits(), "{source}");
                        }
                        assert_eq!(value.count.to_bits(), count.to_bits(), "{source}");
                        assert_eq!(value.sum.to_bits(), sum.to_bits(), "{source}");
                    }
                }
            }
            for (source, message) in [
                (
                    "m == bool 1",
                    "PromQL info: incompatible sample types encountered for binary operator \"==\": histogram == float (1:1)",
                ),
                (
                    "0 / m",
                    "PromQL info: incompatible sample types encountered for binary operator \"/\": float / histogram (1:1)",
                ),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let (result, _) = query
                    .collect(&provider, QueryRequest::Instant { time_ms: 3500 }, &control)
                    .unwrap();
                assert!(result.series.is_empty());
                assert_eq!(result.annotations.len(), 1);
                assert_eq!(
                    result.annotations.iter().next().unwrap().message,
                    message.as_bytes()
                );
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn native_projections_filter_floats_and_preserve_source_metadata_policy() {
    use crate::histogram::{FloatHistogram, HistogramBounds, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: if index == 1 {
                SampleValue::Float(12.0)
            } else {
                SampleValue::FloatHistogram(FloatHistogram {
                    schema: -53,
                    count: 2.0,
                    sum: if index == 3 {
                        f64::from_bits(0x7ff0_0000_0000_0002)
                    } else {
                        4.0
                    },
                    positive_spans: Some(
                        vec![Span {
                            offset: 1,
                            length: 2,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![1.0, 1.0].into()),
                    custom_values: Some(HistogramBounds::from(vec![0.0, 2.0, 4.0])),
                    ..FloatHistogram::default()
                })
            },
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(4, page, 1);
        provider.series[0].source.sample = sample;
        provider.series[0].labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (b"__type__".to_vec(), b"histogram".to_vec()),
            (b"__unit__".to_vec(), b"seconds".to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
        for delayed in [false, true] {
            for (function, expected) in [
                ("histogram_count", 2.0f64),
                ("histogram_sum", 4.0),
                ("histogram_avg", 2.0),
                ("histogram_stdvar", 1.0),
                ("histogram_stddev", 1.0),
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("{function}(m)").as_bytes(),
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                for time_ms in [1000, 2000, 3500, 4000] {
                    let (result, observations) = query
                        .collect(&provider, QueryRequest::Instant { time_ms }, &control)
                        .unwrap();
                    assert!(result.annotations.is_empty());
                    assert_eq!(
                        result.series.len(),
                        usize::from(time_ms == 1000 || time_ms == 3500)
                    );
                    if let Some(series) = result.series.first() {
                        assert_eq!(float_bits(&series.points[0]), expected.to_bits());
                        assert_eq!(series.labels.0.len(), if delayed { 1 } else { 3 });
                        assert!(
                            series
                                .labels
                                .0
                                .iter()
                                .all(|label| label.name.as_ref() != b"__name__")
                        );
                    }
                    assert_eq!(
                        observations.memory[MemoryKind::Workspace as usize].current,
                        0
                    );
                }
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
            let engine = Engine::default();
            let control = Control::default();
            for (source, expected) in [
                ("timestamp(m)", 3.0f64),
                ("timestamp(m @ 2)", 2.0),
                ("timestamp(m offset 1s)", 2.0),
                ("timestamp(timestamp(m))", 3.5),
                ("timestamp(histogram_sum(m))", 3.5),
                ("timestamp(last_over_time((m[3s])))", 3.5),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let (result, _) = query
                    .collect(&provider, QueryRequest::Instant { time_ms: 3500 }, &control)
                    .unwrap();
                assert_eq!(result.series.len(), 1);
                assert_eq!(
                    float_bits(&result.series[0].points[0]),
                    expected.to_bits(),
                    "{source}"
                );
                assert_eq!(result.series[0].labels.0.len(), 1);
            }
            engine.accounting.snapshot().assert_memory_released();
        }
        provider.assert_closed();
    }
}

#[test]
fn numeric_map_parameters_keep_history_independent_working_memory() {
    fn sample(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::Float(-13.7);
        sample
    }
    for page in [1, 17, 1024] {
        let mut peaks = Vec::new();
        for count in [2048, 100_000] {
            let mut provider = FixtureProvider::new(count, page, 1);
            provider.series[0].source.sample = sample;
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    b"round(abs(counter_total),scalar(vector(0.5)))",
                    EngineOptions {
                        lookback_ms: 200_000_000,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let (result, observations) = query
                .collect(
                    &provider,
                    QueryRequest::Instant {
                        time_ms: count as i64 * 1000,
                    },
                    &control,
                )
                .unwrap();
            assert!(result.annotations.is_empty());
            assert_eq!(result.series.len(), 1);
            assert_eq!(float_bits(&result.series[0].points[0]), 13.5f64.to_bits());
            assert!(
                result.series[0]
                    .labels
                    .0
                    .iter()
                    .all(|label| !metadata(&label.name))
            );
            let cursor = &provider.series[0].source.counters;
            assert_eq!(cursor.peak.load(std::sync::atomic::Ordering::Relaxed), 1);
            assert!(observations.samples_fetched >= count as u64);
            peaks.push(observations.memory[MemoryKind::Workspace as usize].peak);
            provider.assert_closed();
            drop(result);
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(peaks[0], peaks[1]);
    }
}
