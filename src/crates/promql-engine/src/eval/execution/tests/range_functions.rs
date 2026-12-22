// SPDX-License-Identifier: GPL-3.0-or-later
//! Functions over a range of samples.
use super::*;

#[test]
fn averaged_nan_payload_preserves_composed_histogram_comparison() {
    use crate::histogram::FloatHistogram;
    use crate::testing::samples::{Sample, SampleValue};
    fn nan<const BITS: u64>(_: usize) -> Sample {
        Sample {
            time_ms: 900,
            start_time_ms: 0,
            value: SampleValue::Float(f64::from_bits(BITS)),
        }
    }
    fn histogram(_: usize) -> Sample {
        Sample {
            time_ms: 900,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint: 3,
                zero_threshold: 1.0,
                zero_count: 1.0,
                count: 1.0,
                sum: 1.0,
                ..FloatHistogram::default()
            }),
        }
    }
    // Pinned Go's complete responses: NaN storage bits affect histogram equality.
    let cases = [
        (b"avg(m)".as_slice(), 0x7ff8_0000_0000_0001),
        (
            b"(h * scalar(avg(m))) == bool (h * scalar(m{id=\"0\"}))",
            1.0f64.to_bits(),
        ),
        (
            b"(h * scalar(avg(m))) != bool (h * scalar(m{id=\"0\"}))",
            0.0f64.to_bits(),
        ),
    ];
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let mut provider = FixtureProvider::new(1, page, 3);
            for (index, series) in provider.series[..2].iter_mut().enumerate() {
                series.labels = vec![
                    (b"__name__".to_vec(), b"m".to_vec()),
                    (b"id".to_vec(), index.to_string().into_bytes()),
                ];
            }
            provider.series[0].source.sample = nan::<0x7ff8_0000_0000_0001>;
            provider.series[1].source.sample = nan::<0x7ff8_0000_0000_0002>;
            provider.series[2].labels = vec![(b"__name__".to_vec(), b"h".to_vec())];
            provider.series[2].source.sample = histogram;
            for request in [
                QueryRequest::Instant { time_ms: 2000 },
                QueryRequest::Range {
                    start_ms: 2000,
                    end_ms: 2000,
                    step_ms: 1000,
                },
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 2000,
                    step_ms: 1000,
                },
            ] {
                for (source, expected) in cases {
                    let query = engine.compile(source, options(delayed), &control).unwrap();
                    let (result, observations) =
                        query.collect(&provider, request, &control).unwrap();
                    assert_eq!(result.series.len(), 1, "{source:?}");
                    let series = &result.series[0];
                    assert!(series.labels.0.is_empty());
                    assert_eq!(
                        series.points.len(),
                        if matches!(request, QueryRequest::Range { start_ms: 1000, .. }) {
                            2
                        } else {
                            1
                        }
                    );
                    for point in &*series.points {
                        assert_eq!(float_bits(point), expected, "{source:?}");
                    }
                    assert!(result.annotations.is_empty());
                    assert_eq!(
                        observations.memory[MemoryKind::Workspace as usize].current,
                        0
                    );
                    provider.assert_closed();
                    drop((result, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn ordinary_range_reducers_keep_typed_membership_extrema_metadata_and_negative_time_sentinels() {
    fn negative(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.time_ms = -4000 + index as i64 * 1000;
        sample.value =
            crate::testing::samples::SampleValue::Float(if index == 0 { -0.0 } else { 0.0 });
        sample
    }
    let cases = [
        ("count_over_time", 8.0f64, 2.0f64),
        ("present_over_time", 1.0, 1.0),
        ("first_over_time", 5.0, -0.0),
        ("last_over_time", 0.0, 0.0),
        ("min_over_time", -0.0, -0.0),
        ("max_over_time", 5.0, -0.0),
        ("ts_of_first_over_time", 1.0, -4.0),
        ("ts_of_last_over_time", 9.0, 0.0),
        ("ts_of_min_over_time", 9.0, -3.0),
        ("ts_of_max_over_time", 4.0, -3.0),
        ("changes", 5.0, 0.0),
        ("resets", 3.0, 0.0),
    ];
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(9, page_size, 1);
        provider.series[0].labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (b"__type__".to_vec(), b"gauge".to_vec()),
            (b"__unit__".to_vec(), b"seconds".to_vec()),
            (b"job".to_vec(), b"x".to_vec()),
        ];
        let engine = Engine::default();
        let control = Control::default();
        for is_negative in [false, true] {
            provider.series[0].source.sample = if is_negative {
                negative
            } else {
                mixed_range_sample
            };
            provider.series[0].source.count = if is_negative { 2 } else { 9 };
            for delayed in [false, true] {
                let mut options = options(delayed);
                options.parser.experimental_functions = delayed;
                for (name, mixed_value, negative_value) in cases {
                    let source = format!("{name}(m[{}s])", if is_negative { 5 } else { 10 });
                    let query = engine.compile(source.as_bytes(), options, &control);
                    if name.starts_with("ts_") && !delayed {
                        assert!(query.is_err());
                        continue;
                    }
                    let query = query.unwrap();
                    let (result, observations) = query
                        .collect(
                            &provider,
                            QueryRequest::Instant {
                                time_ms: if is_negative { -1000 } else { 9000 },
                            },
                            &control,
                        )
                        .unwrap();
                    assert_eq!(result.series.len(), 1, "{source}");
                    assert_eq!(
                        float_bits(&result.series[0].points[0]),
                        if is_negative {
                            negative_value
                        } else {
                            mixed_value
                        }
                        .to_bits(),
                        "{source}"
                    );
                    let preserves_name = matches!(name, "first_over_time" | "last_over_time");
                    assert_eq!(
                        result.series[0].labels.0.len(),
                        if preserves_name { 4 } else { 1 }
                    );
                    let ignored = !is_negative
                        && matches!(
                            name,
                            "min_over_time"
                                | "max_over_time"
                                | "ts_of_min_over_time"
                                | "ts_of_max_over_time"
                        );
                    assert_eq!(result.annotations.len(), usize::from(ignored));
                    if ignored {
                        let info = result.annotations.iter().next().unwrap();
                        assert_eq!(
                            info.kind,
                            crate::model::annotations::AnnotationKind::HistogramIgnoredInMixedRange
                        );
                        assert_eq!(
                            info.span.expect("generated source position").start,
                            name.len() + 1
                        );
                        assert_eq!(info.message, format!("PromQL info: ignored histograms in a range containing both floats and histograms for metric name \"m\" (1:{})", name.len()+2).as_bytes());
                    }
                    assert_eq!(
                        observations.memory[MemoryKind::ProviderHeld as usize].current,
                        0
                    );
                }
            }
        }
        provider.series[0].source.sample = mixed_range_sample;
        provider.series[0].source.count = 9;
        for (name, count, sum_bits) in [
            ("first_over_time", 2.0f64, 0x3f1a36e2eb1c432du64),
            ("last_over_time", 1.0, 0x3ee4f8b588e368f1),
        ] {
            let query = engine
                .compile(
                    format!("{name}(m[2s])").as_bytes(),
                    EngineOptions::default(),
                    &control,
                )
                .unwrap();
            let (result, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 3000 }, &control)
                .unwrap();
            let crate::model::value::SampleValueRef::FloatHistogram(value) =
                result.series[0].points[0].value.as_ref()
            else {
                panic!("expected histogram");
            };
            assert_eq!(value.count.to_bits(), count.to_bits());
            assert_eq!(value.zero_count.to_bits(), count.to_bits());
            assert_eq!(value.sum.to_bits(), sum_bits);
            assert_eq!(value.zero_threshold.to_bits(), 0x3f50624dd2f1a9fc);
            assert_eq!(value.schema, 0);
            assert_eq!(value.reset_hint, 0);
            assert!(value.positive_spans.is_none() && value.negative_spans.is_none());
            assert!(
                value.positive_buckets.is_none()
                    && value.negative_buckets.is_none()
                    && value.custom_values.is_none()
            );
            assert_eq!(result.series[0].labels.0.len(), 4);
            assert!(result.annotations.is_empty());
        }
        let query = engine
            .compile(b"rate(m[10s])", EngineOptions::default(), &control)
            .unwrap();
        let (result, _) = query
            .collect(&provider, QueryRequest::Instant { time_ms: 9000 }, &control)
            .unwrap();
        assert!(result.series.is_empty());
        assert_eq!(result.annotations.len(), 1);
        let warning = result.annotations.iter().next().unwrap();
        assert_eq!(
            warning.kind,
            crate::model::annotations::AnnotationKind::MixedFloatsHistograms
        );
        assert_eq!(warning.message, b"PromQL warning: encountered a mix of histograms and floats for metric name \"m\" (1:6)");
        provider.assert_closed();
    }
}

#[test]
fn mad_range_dispatch_preserves_scalar_consumers_and_fixed_timestamps() {
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let mut provider = FixtureProvider::new(5, page_size, 1);
            provider.series[0].labels[0].1 = b"m".to_vec();
            let control = Control::default();
            let mut settings = options(delayed);
            settings.parser.experimental_functions = true;
            for (source, expected) in [
                ("mad_over_time(m[10s])", [1.0f64, 1.0]),
                ("mad_over_time(m[10s]) >= bool 1", [1.0, 1.0]),
                ("timestamp(mad_over_time(m[10s] @ 5))", [5.0, 6.0]),
            ] {
                let query = engine
                    .compile(source.as_bytes(), settings, &control)
                    .unwrap();
                let (result, _) = query
                    .collect(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 5000,
                            end_ms: 6000,
                            step_ms: 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(result.series.len(), 1, "{source}/{delayed}");
                let points = &result.series[0].points;
                assert_eq!(points.len(), 2);
                for ((point, time), expected) in points.iter().zip([5000, 6000]).zip(expected) {
                    assert_eq!(point.time_ms, time);
                    assert_eq!(float_bits(point), expected.to_bits(), "{source}/{delayed}");
                }
                assert!(result.annotations.is_empty());
            }
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn numerical_range_folds_preserve_overflow_compensation_and_mixed_diagnostics() {
    fn ordinary(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.value = crate::testing::samples::SampleValue::Float((index + 1) as f64);
        sample
    }
    fn precision(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.value =
            crate::testing::samples::SampleValue::Float([1e100, 1.0, 1.0, -1e100][index]);
        sample
    }
    fn overflow(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.value = crate::testing::samples::SampleValue::Float([1e308, 1e308, -1e308][index]);
        sample
    }
    fn mixed(index: usize) -> crate::testing::samples::Sample {
        let mut sample = if index == 1 {
            mixed_range_sample(1)
        } else {
            ordinary(index)
        };
        sample.time_ms = (index + 1) as i64 * 1000;
        if index != 1 {
            sample.value =
                crate::testing::samples::SampleValue::Float(if index == 0 { 2.0 } else { 4.0 });
        }
        sample
    }
    type NumericCase = (
        fn(usize) -> crate::testing::samples::Sample,
        usize,
        [u64; 4],
    );
    let cases: [NumericCase; 4] = [
        (
            ordinary,
            3,
            [
                6.0f64.to_bits(),
                2.0f64.to_bits(),
                0x3fe5_5555_5555_5555,
                0x3fea_20bd_700c_2c3e,
            ],
        ),
        (
            precision,
            4,
            [
                2.0f64.to_bits(),
                0.5f64.to_bits(),
                0x6964_e718_d7d7_625b,
                0x54a9_dce3_e3d9_4c84,
            ],
        ),
        (
            overflow,
            3,
            [
                f64::INFINITY.to_bits(),
                0x7fc7_bbef_5d3a_60d5,
                f64::NEG_INFINITY.to_bits(),
                f64::NAN.to_bits(),
            ],
        ),
        (mixed, 3, [0, 0, 1.0f64.to_bits(), 1.0f64.to_bits()]),
    ];
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            for (case, (sample, count, expected)) in cases.iter().enumerate() {
                let mut provider = FixtureProvider::new(*count, page_size, 1);
                provider.series[0].labels[0].1 = b"m".to_vec();
                provider.series[0].source.sample = *sample;
                let engine = Engine::default();
                let control = Control::default();
                for (index, name) in [
                    "sum_over_time",
                    "avg_over_time",
                    "stdvar_over_time",
                    "stddev_over_time",
                ]
                .iter()
                .enumerate()
                {
                    let query = engine
                        .compile(
                            format!("{name}(m[5s])").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let (result, _) = query
                        .collect(
                            &provider,
                            QueryRequest::Instant {
                                time_ms: *count as i64 * 1000,
                            },
                            &control,
                        )
                        .unwrap();
                    if case == 3 && index < 2 {
                        assert!(result.series.is_empty());
                        let notes: Vec<_> = result.annotations.iter().collect();
                        assert_eq!(notes.len(), 1);
                        assert_eq!(
                            notes[0].kind,
                            crate::model::annotations::AnnotationKind::MixedFloatsHistograms
                        );
                        assert_eq!(
                            notes[0].span.expect("generated source position").start,
                            name.len() + 1
                        );
                    } else {
                        assert_eq!(result.series.len(), 1);
                        let actual = f64::from_bits(float_bits(&result.series[0].points[0]));
                        if f64::from_bits(expected[index]).is_nan() {
                            assert!(actual.is_nan());
                        } else {
                            assert_eq!(actual.to_bits(), expected[index], "{name} case {case}");
                        }
                        assert_eq!(result.annotations.len(), usize::from(case == 3));
                        if case == 3 {
                            assert_eq!(result.annotations.iter().next().unwrap().kind, crate::model::annotations::AnnotationKind::HistogramIgnoredInMixedRange);
                        }
                    }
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
fn derived_changes_and_resets_report_reached_ties_after_child_acquisition() {
    fn native(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram::default(),
        );
        sample
    }
    for page_size in [1, 17, 1024] {
        for function in ["changes", "resets"] {
            for failure in [false, true] {
                let engine = Engine::default();
                let mut provider = FixtureProvider::new(4, page_size, 2);
                for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
                    series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
                }
                provider.series[1].source.sample = native;
                if failure {
                    provider.series[1].source.fail_page = Some(0);
                }
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("{function}((-{{__name__=~\"a|b\"}})[4s:1s])").as_bytes(),
                        EngineOptions::default(),
                        &control,
                    )
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 4000 },
                    &control,
                );
                if failure {
                    let Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Provider(bytes),
                    ))) = &report.result
                    else {
                        panic!("child acquisition precedes derived helper");
                    };
                    assert_eq!(&**bytes, b"injected page failure");
                } else {
                    let Err(ExecutionError::Evaluation(EvaluationError::Invalid(message))) =
                        &report.result
                    else {
                        panic!("reached source nonadvancing merge");
                    };
                    assert_eq!(
                        *message,
                        if function == "changes" {
                            "changes() cannot advance past equal float and histogram timestamps"
                        } else {
                            "resets() cannot advance past equal float and histogram timestamps"
                        }
                    );
                }
                assert_eq!(report.observations.output_samples, 0);
                provider.assert_closed();
                report.assert_retained_callback_error_memory();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn count_range_history_length_does_not_grow_retained_raw_memory() {
    for page_size in [1, 17, 1024] {
        let mut peaks = vec![];
        for count in [1024, 100_000] {
            let engine = Engine::default();
            let provider = FixtureProvider::new(count, page_size, 1);
            let control = Control::default();
            let query = engine
                .compile(
                    format!("count_over_time(counter_total[{count}s])").as_bytes(),
                    EngineOptions::default(),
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
            assert_eq!(
                float_bits(&result.series[0].points[0]),
                (count as f64).to_bits()
            );
            // Replay the primed point only: the provider returns what the reader fetches.
            assert_eq!(observations.samples_fetched, count as u64 + 1);
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .samples_returned
                    .load(Ordering::Relaxed),
                count + 1
            );
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .peak
                    .load(Ordering::Relaxed),
                1
            );
            peaks.push(observations.memory[MemoryKind::Workspace as usize].peak);
            provider.assert_closed();
            drop(query);
            drop(result);
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(peaks[0], peaks[1]);
    }
}

#[test]
fn rate_diagnostics_merge_logical_positions_and_windows_without_replay_counts() {
    use crate::model::annotations::AnnotationKind;
    fn overlap(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.start_time_ms = [100, 500, 1500, 2500][index];
        sample
    }
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(2, page_size, 1);
        provider.series[0].labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
        provider.series[0].source.sample = diagnostic_sample;
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            let query = engine
                .compile(
                    b"sum(rate(m[2s])) + scalar(sum(rate(m[2s])))",
                    options(delayed),
                    &control,
                )
                .unwrap();
            let (result, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
                .unwrap();
            assert_eq!(float_bits(&result.series[0].points[0]), 1.0f64.to_bits());
            assert_eq!(result.annotations.len(), 1);
            let info = result.annotations.iter().next().unwrap();
            assert_eq!(info.kind, AnnotationKind::PossibleNonCounter);
            assert_eq!(info.span.expect("generated source position").start, 35);
            assert!(info.message.ends_with(b"\"m\" (1:36)"));
        }
        provider.series[0].source.sample = overlap;
        provider.series[0].source.count = 4;
        for delayed in [false, true] {
            for expression in [&b"sum(rate(m[4s]))"[..], &b"delta(m[4s])"[..]] {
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
                let is_rate = expression[0] == b's';
                assert_eq!(
                    result.series[0]
                        .points
                        .iter()
                        .map(float_bits)
                        .collect::<Vec<_>>(),
                    if is_rate {
                        vec![0.25f64.to_bits(), 0.5f64.to_bits(), 0.75f64.to_bits()]
                    } else {
                        vec![1.5f64.to_bits(), 2.5f64.to_bits(), 4.0f64.to_bits()]
                    }
                );
                if is_rate {
                    assert_eq!(result.annotations.len(), if delayed { 2 } else { 1 });
                    if delayed {
                        let warning = result
                            .annotations
                            .iter()
                            .find(|entry| entry.kind == AnnotationKind::StartTimeOverlap)
                            .unwrap();
                        assert_eq!(warning.occurrences, 3);
                        assert!(warning.message.ends_with(b"\"m\" (3 occurrences) (1:10)"));
                    }
                } else {
                    assert!(result.annotations.is_empty());
                }
            }
        }
        provider.assert_closed();
    }
}
