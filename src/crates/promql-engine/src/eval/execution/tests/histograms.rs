// SPDX-License-Identifier: GPL-3.0-or-later
//! Native histograms in range functions, and functions of histograms.
use super::*;

#[test]
fn native_range_folds_keep_integer_stale_compensated_and_overflow_outcomes() {
    use crate::testing::samples::{IntegerHistogram, Sample, SampleValue};
    use crate::{histogram::Span, model::value::STALE_NAN_BITS};
    fn integer(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        sample.value = SampleValue::IntegerHistogram(IntegerHistogram {
            schema: 0,
            zero_threshold: 0.001,
            zero_count: 2,
            count: 8,
            sum: (index + 1) as f64,
            positive_spans: Some(vec![Span {
                offset: 0,
                length: 3,
            }]),
            positive_buckets: Some(vec![1, 1, 1]),
            ..IntegerHistogram::default()
        });
        sample
    }
    fn stale(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        if index == 1 {
            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                unreachable!()
            };
            histogram.sum = f64::from_bits(STALE_NAN_BITS);
        }
        sample
    }
    fn precision(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.sum = [1e100, 1.0, 1.0, -1e100][index];
        sample
    }
    fn overflow(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.sum = [1e308, 1e308, -1e308][index];
        sample
    }
    type NativeCase = (fn(usize) -> Sample, usize, usize, [u64; 2]);
    // Compensated and overflow sum fields are also independently captured from pinned Go.
    let cases: [NativeCase; 5] = [
        (
            native_range_sample,
            3,
            3,
            [6.0f64.to_bits(), 2.0f64.to_bits()],
        ),
        (integer, 3, 3, [6.0f64.to_bits(), 2.0f64.to_bits()]),
        (stale, 3, 2, [4.0f64.to_bits(), 2.0f64.to_bits()]),
        (precision, 4, 4, [2.0f64.to_bits(), 0.5f64.to_bits()]),
        (
            overflow,
            3,
            3,
            [f64::INFINITY.to_bits(), 0x7fc7_bbef_5d3a_60d5],
        ),
    ];
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            for (sample, count, valid, expected) in cases {
                let mut provider = FixtureProvider::new(count, page_size, 1);
                provider.series[0].labels[0].1 = b"m".to_vec();
                provider.series[0].source.sample = sample;
                let engine = Engine::default();
                let control = Control::default();
                for (function, name) in ["sum_over_time", "avg_over_time"].iter().enumerate() {
                    for fixed in [false, true] {
                        let query = engine
                            .compile(
                                format!(
                                    "{name}((m[10s]{}))",
                                    if fixed {
                                        format!(" @ {count}")
                                    } else {
                                        String::new()
                                    }
                                )
                                .as_bytes(),
                                options(delayed),
                                &control,
                            )
                            .unwrap();
                        let request = if fixed {
                            QueryRequest::Range {
                                start_ms: 1000,
                                end_ms: 3000,
                                step_ms: 1000,
                            }
                        } else {
                            QueryRequest::Instant {
                                time_ms: count as i64 * 1000,
                            }
                        };
                        let before_samples = provider.series[0]
                            .source
                            .counters
                            .samples_returned
                            .load(Ordering::Relaxed)
                            as u64;
                        let (result, observations) =
                            query.collect(&provider, request, &control).unwrap();
                        assert_eq!(result.series.len(), 1);
                        assert!(result.annotations.is_empty());
                        assert_eq!(result.series[0].points.len(), if fixed { 3 } else { 1 });
                        // Every stored position, including stale, is delivered once. The
                        // initial priming handoff reborrows the first one.
                        assert_eq!(observations.samples_fetched, (count + 1) as u64);
                        assert_eq!(
                            provider.series[0]
                                .source
                                .counters
                                .samples_returned
                                .load(Ordering::Relaxed) as u64
                                - before_samples,
                            (count + 1) as u64
                        );
                        let factor = if function == 0 { valid as f64 } else { 1.0 };
                        for point in result.series[0].points.iter() {
                            let OwnedValue::Histogram(histogram) = &point.value else {
                                panic!("expected native result")
                            };
                            let value = histogram.as_ref();
                            assert_eq!(
                                value.sum.to_bits(),
                                expected[function],
                                "{name} fixed {fixed}"
                            );
                            assert_eq!(value.count, factor * 8.0);
                            assert_eq!(value.zero_count, factor * 2.0);
                            assert_eq!(value.reset_hint, 0);
                            assert_eq!(value.schema, 0);
                            assert_eq!(
                                value.positive_spans,
                                Some(
                                    &[Span {
                                        offset: 0,
                                        length: 3
                                    }][..]
                                )
                            );
                            assert_eq!(
                                value.positive_buckets,
                                Some(&[factor, factor * 2.0, factor * 3.0][..])
                            );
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
}

#[test]
fn native_range_history_length_does_not_grow_retained_raw_memory() {
    for page_size in [1, 17, 1024] {
        for name in ["sum_over_time", "avg_over_time"] {
            let mut peaks = vec![];
            // Both histories cross a full page while an accumulator is already retained.
            for count in [2048, 100_000] {
                let engine = Engine::default();
                let mut provider = FixtureProvider::new(count, page_size, 1);
                provider.series[0].source.sample = native_range_sample;
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("{name}(counter_total[{count}s])").as_bytes(),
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
                let OwnedValue::Histogram(histogram) = &result.series[0].points[0].value else {
                    panic!("expected native result")
                };
                let value = histogram.as_ref();
                let n = count as f64;
                assert_eq!(
                    value.sum,
                    if name == "sum_over_time" {
                        n * (n + 1.0) / 2.0
                    } else {
                        (n + 1.0) / 2.0
                    }
                );
                let factor = if name == "sum_over_time" { n } else { 1.0 };
                assert_eq!(value.count, factor * 8.0);
                assert_eq!(
                    value.positive_buckets,
                    Some(&[factor, factor * 2.0, factor * 3.0][..])
                );
                // The accumulator consumes every position during acquisition.
                // Only the primed point is reborrowed.
                assert_eq!(observations.samples_fetched, (count + 1) as u64);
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
            assert_eq!(peaks[0], peaks[1], "{name} page {page_size}");
        }
    }
}

#[test]
fn histogram_statistics_decoding_detects_resets_only_on_safe_paths() {
    use crate::model::annotations::{AnnotationKind, HistogramOperation};
    use crate::testing::samples::SampleValue;

    fn sample(index: usize) -> crate::testing::samples::Sample {
        let mut sample = native_range_sample(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.reset_hint = [2, 0][index];
        if index == 1 {
            histogram.count = 4.0;
            histogram.sum = 3.0;
            histogram.zero_count = 1.0;
            histogram.positive_buckets = Some(vec![1.0, 1.0, 1.0].into());
        }
        sample
    }
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut provider = FixtureProvider::new(2, page_size, 1);
            provider.series[0].labels[0].1 = b"m".to_vec();
            provider.series[0].source.sample = sample;
            let engine = Engine::default();
            let control = Control::default();
            for name in ["sum_over_time", "avg_over_time"] {
                for (outer, expected) in [
                    ("", false),
                    ("histogram_count", true),
                    ("histogram_sum", true),
                    ("histogram_avg", true),
                    ("histogram_stdvar", false),
                    ("histogram_stddev", false),
                ] {
                    let inner = format!("{name}(m[10s])");
                    let expression = if outer.is_empty() {
                        inner
                    } else {
                        format!("{outer}({inner})")
                    };
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let (result, _) = query
                        .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
                        .unwrap();
                    let notes: Vec<_> = result.annotations.iter().collect();
                    assert_eq!(notes.len(), usize::from(expected), "{expression}");
                    if expected {
                        assert_eq!(
                            notes[0].kind,
                            AnnotationKind::HistogramCounterResetCollision(
                                HistogramOperation::Aggregation
                            )
                        );
                        assert_eq!(
                            notes[0].span.expect("generated source position").start,
                            outer.len() + name.len() + 2
                        );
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
fn a_sample_before_the_window_gives_no_reset_warning_when_another_selector_reaches_it() {
    use crate::histogram::{FloatHistogram, NOT_RESET};
    use crate::testing::samples::{Sample, SampleValue};
    fn sample(index: usize) -> Sample {
        let count = [8.0, 16.0, 4.0][index];
        Sample {
            time_ms: [1000, 1500, 2000][index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint: if index == 0 { NOT_RESET } else { 0 },
                count,
                sum: count,
                zero_count: count,
                ..FloatHistogram::default()
            }),
        }
    }
    fn anchor(_: usize) -> Sample {
        Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: SampleValue::Float(1.0),
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(3, page, 2);
        provider.series[0].labels[0].1 = b"m".to_vec();
        provider.series[0].source.sample = sample;
        provider.series[1].labels[0].1 = b"anchor".to_vec();
        provider.series[1].source.sample = anchor;
        provider.series[1].source.count = 1;
        let engine = Engine::default();
        let control = Control::default();
        for delayed in [false, true] {
            let mut settings = options(delayed);
            settings.lookback_ms = 500;
            for (function, count) in [("sum_over_time", 20.0), ("avg_over_time", 10.0)] {
                for sibling in [false, true] {
                    let mut expression = format!("histogram_count({function}(m[1s]))");
                    if sibling {
                        expression.push_str(" + scalar(anchor @ 0)");
                    }
                    let query = engine
                        .compile(expression.as_bytes(), settings, &control)
                        .unwrap();
                    let (result, _) = query
                        .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
                        .unwrap();
                    assert_eq!(result.series.len(), 1, "{expression}");
                    assert_eq!(
                        float_bits(&result.series[0].points[0]),
                        (count + f64::from(sibling)).to_bits()
                    );
                    // The sibling puts the histogram at 1000 ms inside the query's bounds, not inside m's range.
                    assert!(result.annotations.is_empty(), "{expression}");
                }
            }
        }
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn histogram_statistics_preprocessing_respects_every_bucket_dependency() {
    let engine = Engine::default();
    let control = Control::default();
    for (expression, expected) in [
        ("histogram_count((sum_over_time(m[10s])))", true),
        (
            "histogram_stdvar(histogram_count(sum_over_time(m[10s])))",
            false,
        ),
        (
            "histogram_count(histogram_stdvar(sum_over_time(m[10s])))",
            false,
        ),
        ("histogram_count(sum_over_time(m[10s:1s]))", false),
        ("histogram_count(m </ 1)", false),
        ("histogram_count(m >/ 1)", false),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options(true), &control)
            .unwrap();
        let selectors: Vec<_> = query
            .expression
            .arena
            .nodes
            .iter()
            .filter_map(|node| {
                if let Expr::Selector(selector) = &node.expression {
                    Some(selector.skip_histogram_buckets)
                } else {
                    None
                }
            })
            .collect();
        assert_eq!(selectors, [expected], "{expression}");
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn native_index_failures_preserve_source_diagnostics_across_query_recovery() {
    use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn point(index: usize) -> Sample {
        Sample {
            time_ms: [500, 1500][index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: 1.0,
                sum: 1.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 1,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0].into()),
                ..FloatHistogram::default()
            }),
        }
    }
    fn lowering(index: usize) -> Sample {
        let mut sample = point(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        if index == 0 {
            histogram.schema = 1;
            histogram.positive_spans.as_mut().unwrap()[0].length = 2;
        }
        sample
    }
    fn raising(index: usize) -> Sample {
        let mut sample = lowering(1 - index);
        sample.time_ms = [500, 1500][index];
        sample
    }
    fn custom(index: usize) -> Sample {
        let mut sample = point(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.schema = CUSTOM_BUCKETS_SCHEMA;
        histogram.custom_values = Some(vec![1.0 + index as f64].into());
        if index == 0 {
            histogram.positive_spans.as_mut().unwrap()[0].offset = -1;
        }
        sample
    }
    fn wide_custom(index: usize) -> Sample {
        let mut sample = custom(index);
        if index == 0 {
            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                unreachable!()
            };
            histogram.positive_spans = Some(
                vec![
                    Span {
                        offset: i32::MIN,
                        length: 0,
                    },
                    Span {
                        offset: i32::MIN,
                        length: 1,
                    },
                ]
                .into(),
            );
        }
        sample
    }
    fn empty_receiver(index: usize) -> Sample {
        let mut sample = point(index);
        if index == 0 {
            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                unreachable!()
            };
            histogram.positive_buckets = Some(Vec::new().into());
        }
        sample
    }
    fn custom_left(_: usize) -> Sample {
        let mut sample = custom(0);
        sample.time_ms = 2000;
        sample
    }
    fn custom_right(_: usize) -> Sample {
        let mut sample = custom(1);
        sample.time_ms = 2000;
        sample
    }
    fn wide_left(_: usize) -> Sample {
        let mut sample = wide_custom(0);
        sample.time_ms = 2000;
        sample
    }
    fn empty_left(_: usize) -> Sample {
        let mut sample = empty_receiver(0);
        sample.time_ms = 2000;
        sample
    }
    fn ordinary_right(_: usize) -> Sample {
        let mut sample = point(1);
        sample.time_ms = 2000;
        sample
    }
    let mut failures = Vec::new();
    for page in [1, 17, 1024] {
        for (samples, expected) in [
            (
                lowering as fn(usize) -> Sample,
                "unexpected error: runtime error: index out of range [1] with length 1",
            ),
            (
                raising,
                "unexpected error: runtime error: index out of range [1] with length 1",
            ),
            (
                custom,
                "unexpected error: runtime error: index out of range [-1]",
            ),
            (
                wide_custom,
                "unexpected error: runtime error: index out of range [-4294967296]",
            ),
            (
                empty_receiver,
                "unexpected error: runtime error: index out of range [0] with length 0",
            ),
        ] {
            for function in ["sum_over_time", "avg_over_time"] {
                for request in [
                    QueryRequest::Instant { time_ms: 2000 },
                    QueryRequest::Range {
                        start_ms: 2000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                ] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut provider = FixtureProvider::new(2, page, 1);
                    provider.series[0].source.sample = samples;
                    let expression = format!("{function}(counter_total[2s])");
                    let query = engine
                        .compile(expression.as_bytes(), options(true), &control)
                        .unwrap();
                    let report = query.collect_reported(&provider, request, &control);
                    if !matches!(&report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(bytes)))
                        if &**bytes == expected.as_bytes())
                    {
                        failures.push(format!(
                            "{expression}, page{page}, {request:?}: {:?}",
                            report.result
                        ));
                    }
                    assert!(report.annotations.is_empty());
                    provider.assert_closed();
                    drop((report, query, provider));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
        for (left, right, expected) in [
            (
                custom_left as fn(usize) -> Sample,
                custom_right as fn(usize) -> Sample,
                "unexpected error: runtime error: index out of range [-1]",
            ),
            (
                wide_left,
                custom_right,
                "unexpected error: runtime error: index out of range [-4294967296]",
            ),
            (
                empty_left,
                ordinary_right,
                "unexpected error: runtime error: index out of range [0] with length 0",
            ),
        ] {
            for operator in ["+", "-"] {
                let engine = Engine::default();
                let control = Control::default();
                let mut provider = FixtureProvider::new(1, page, 2);
                for ((series, name), sample) in provider
                    .series
                    .iter_mut()
                    .zip([b"h", b"g"])
                    .zip([left, right])
                {
                    series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
                    series.source.sample = sample;
                }
                let expression = format!("h {operator} g");
                let query = engine
                    .compile(expression.as_bytes(), options(true), &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 2000 },
                    &control,
                );
                if !matches!(&report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(bytes)))
                    if &**bytes == expected.as_bytes())
                {
                    failures.push(format!("{expression}, page{page}: {:?}", report.result));
                }
                assert!(report.annotations.is_empty());
                provider.assert_closed();
                drop((report, query, provider));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
    assert!(
        failures.is_empty(),
        "source diagnostic differences: {failures:#?}"
    );
}

#[test]
fn native_range_diagnostics_keep_original_hints_and_source_precedence() {
    use crate::testing::samples::{Sample, SampleValue};
    use crate::{
        model::annotations::{AnnotationKind, HistogramOperation},
        model::value::STALE_NAN_BITS,
    };
    fn original_hints(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.reset_hint = [1, 0, 2][index];
        sample
    }
    fn custom_collision(index: usize) -> Sample {
        let mut sample = native_range_sample(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.schema = -53;
        histogram.zero_threshold = 0.0;
        histogram.zero_count = 0.0;
        histogram.count = 6.0;
        histogram.sum = [7.0, 11.0][index];
        histogram.reset_hint = [1, 2][index];
        histogram.custom_values = Some(
            if index == 0 {
                vec![1.0, 2.0]
            } else {
                vec![2.0, 3.0]
            }
            .into(),
        );
        sample
    }
    fn schema_after_notes(index: usize) -> Sample {
        if index < 2 {
            custom_collision(index)
        } else {
            native_range_sample(index)
        }
    }
    fn float_after_schema(index: usize) -> Sample {
        if index < 3 {
            schema_after_notes(index)
        } else {
            diagnostic_sample(index)
        }
    }
    fn stale_float_after_notes(index: usize) -> Sample {
        if index < 2 {
            custom_collision(index)
        } else {
            let mut sample = diagnostic_sample(index);
            sample.value = SampleValue::Float(f64::from_bits(STALE_NAN_BITS));
            sample
        }
    }
    let collision = AnnotationKind::HistogramCounterResetCollision(HistogramOperation::Aggregation);
    let reconcile = AnnotationKind::MismatchedCustomBuckets(HistogramOperation::Aggregation);
    type DiagnosticCase = (fn(usize) -> Sample, usize, bool, Vec<AnnotationKind>);
    let cases: [DiagnosticCase; 5] = [
        (original_hints, 3, true, vec![collision]),
        (custom_collision, 2, true, vec![collision, reconcile]),
        (
            schema_after_notes,
            3,
            false,
            vec![AnnotationKind::MixedExponentialCustomHistograms],
        ),
        (
            float_after_schema,
            4,
            false,
            vec![AnnotationKind::MixedFloatsHistograms],
        ),
        (stale_float_after_notes, 3, true, vec![collision, reconcile]),
    ];
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            for (case, (sample, count, productive, expected)) in cases.iter().enumerate() {
                let mut provider = FixtureProvider::new(*count, page_size, 1);
                provider.series[0].labels[0].1 = b"m".to_vec();
                provider.series[0].source.sample = *sample;
                let engine = Engine::default();
                let control = Control::default();
                for name in ["sum_over_time", "avg_over_time"] {
                    let query = engine
                        .compile(
                            format!("{name}((m[10s] @ {count}))").as_bytes(),
                            options(delayed),
                            &control,
                        )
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
                    assert_eq!(result.series.len(), usize::from(*productive));
                    let notes: Vec<_> = result.annotations.iter().collect();
                    assert_eq!(
                        notes.iter().map(|entry| entry.kind).collect::<Vec<_>>(),
                        *expected
                    );
                    for note in notes {
                        assert_eq!(
                            note.span.expect("generated source position").start,
                            name.len() + 2
                        );
                        assert_eq!(note.occurrences, 1);
                        assert!(
                            note.message
                                .ends_with(format!("(1:{})", name.len() + 3).as_bytes())
                        );
                    }
                    if *productive {
                        assert_eq!(result.series[0].points.len(), 3);
                        if case != 0 {
                            let factor = if name == "sum_over_time" { 1.0 } else { 0.5 };
                            for point in result.series[0].points.iter() {
                                let OwnedValue::Histogram(histogram) = &point.value else {
                                    panic!("expected native result")
                                };
                                let value = histogram.as_ref();
                                assert_eq!(value.reset_hint, 0);
                                assert_eq!(value.count, factor * 12.0);
                                assert_eq!(value.sum, factor * 18.0);
                                assert_eq!(value.custom_values, Some(&[2.0][..]));
                                assert_eq!(
                                    value.positive_buckets,
                                    Some(&[factor * 4.0, factor * 8.0][..])
                                );
                            }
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
fn numerical_range_history_length_does_not_grow_retained_raw_memory() {
    for page_size in [1, 17, 1024] {
        for name in [
            "sum_over_time",
            "avg_over_time",
            "stdvar_over_time",
            "stddev_over_time",
        ] {
            let mut peaks = vec![];
            for count in [1024, 100_000] {
                let engine = Engine::default();
                let provider = FixtureProvider::new(count, page_size, 1);
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("{name}(counter_total[{count}s])").as_bytes(),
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
                let n = count as f64;
                let variance = (n * n - 1.0) / 12.0;
                let expected = match name {
                    "sum_over_time" => n * (n + 1.0) / 2.0,
                    "avg_over_time" => (n + 1.0) / 2.0,
                    "stdvar_over_time" => variance,
                    _ => crate::support::numerical::sqrt(variance),
                };
                assert_eq!(float_bits(&result.series[0].points[0]), expected.to_bits());
                // The initial reset consumes the first point. Only that point
                // needs replay, and the provider returns what the reader fetches.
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
            assert_eq!(peaks[0], peaks[1], "{name}");
        }
    }
}

#[test]
fn histogram_call_replay_keeps_history_independent_raw_workspace() {
    for page_size in [1, 17, 1024] {
        for delayed in [false, true] {
            for (source, expected) in [
                (
                    "histogram_quantile(0.5,sum_over_time(counter_total[1000000s]))",
                    &[0.5_f64][..],
                ),
                (
                    "histogram_fraction(0.25,0.75,sum_over_time(counter_total[1000000s]))",
                    &[0.5_f64][..],
                ),
                (
                    "histogram_quantiles(sum_over_time(counter_total[1000000s]),\"q\",0.25,0.75)",
                    &[0.25_f64, 0.75][..],
                ),
            ] {
                let mut peaks = Vec::new();
                for count in [2048, 100_000] {
                    let mut provider = FixtureProvider::new(count, page_size, 2);
                    for (index, series) in provider.series.iter_mut().enumerate() {
                        series.labels[1].1 = b"same".to_vec();
                        series.labels.push((
                            b"le".to_vec(),
                            if index == 0 {
                                b"1".to_vec()
                            } else {
                                b"+Inf".to_vec()
                            },
                        ));
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut settings = options(delayed);
                    settings.parser.experimental_functions = true;
                    let query = engine
                        .compile(source.as_bytes(), settings, &control)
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
                    assert_eq!(result.series.len(), expected.len());
                    for (series, value) in result.series.iter().zip(expected) {
                        assert_eq!(float_bits(&series.points[0]), value.to_bits());
                    }
                    assert!(result.annotations.is_empty());
                    assert!(observed.samples_fetched > 2 * count as u64);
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
                    drop(result);
                    drop(query);
                    engine.accounting.snapshot().assert_memory_released();
                }
                assert_eq!(
                    peaks[0], peaks[1],
                    "{source} page {page_size} delayed {delayed}"
                );
            }
        }
    }
}

#[test]
fn histogram_preprocessing_stops_before_enqueuing_cancelled_variadic_arguments() {
    let engine = Engine::default();
    let control = Control::default();
    let mut source = "(".repeat(8191);
    source.push_str("label_join(counter_total,\"destination\",\",\"");
    for _ in 0..10_000 {
        source.push_str(",\"id\"");
    }
    source.push(')');
    source.push_str(&")".repeat(8191));
    let mut query = engine
        .compile(source.as_bytes(), EngineOptions::default(), &control)
        .unwrap();
    let account = engine.accounting.query();
    let result = crate::testing::test_storage::interrupt_during(&account, &control, || {
        crate::histogram::stats::configure(&mut query.expression, &control, &account)
    });
    assert_eq!(result, Err(Interrupted::Cancelled));
    let observed = account.snapshot();
    assert_eq!(observed.work, 8192);
    assert!(
        observed.memory[MemoryKind::Workspace as usize].peak
            < (100 * size_of::<(NodeId, bool, bool)>()) as u64,
        "pending cancellation must precede the variable argument task allocation: {observed:?}"
    );
    drop(query);
    account.snapshot().assert_memory_released();
    drop(account);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_call_argument_failure_aborts_and_releases_owners() {
    for source in [
        "histogram_quantile(0.5,sum_over_time(counter_total[1000000s]))",
        "histogram_fraction(0.25,0.75,sum_over_time(counter_total[1000000s]))",
        "histogram_quantiles(sum_over_time(counter_total[1000000s]),\"q\",0.25,0.75)",
    ] {
        let mut provider = FixtureProvider::new(100, 17, 2);
        for (index, series) in provider.series.iter_mut().enumerate() {
            series.labels[1].1 = b"same".to_vec();
            series.labels.push((
                b"le".to_vec(),
                if index == 0 {
                    b"1".to_vec()
                } else {
                    b"+Inf".to_vec()
                },
            ));
        }
        provider.series[1].source.fail_page = Some(1);
        let engine = Engine::default();
        let control = Control::default();
        let mut settings = EngineOptions::default();
        settings.parser.experimental_functions = true;
        let query = engine
            .compile(source.as_bytes(), settings, &control)
            .unwrap();
        let mut sink = RecordingSink::default();
        let error = query
            .execute(
                &provider,
                QueryRequest::Instant { time_ms: 100_000 },
                &control,
                &mut sink,
            )
            .unwrap_err();
        assert!(matches!(
            error,
            ExecutionError::Evaluation(EvaluationError::Storage(_))
        ));
        assert!(sink.begun && sink.aborted && !sink.committed);
        provider.assert_closed();
        drop(error);
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn histogram_call_cancellation_during_count_replay_releases_every_owner() {
    use crate::storage::Interrupted;
    for source in [
        "histogram_quantile(0.5,counter_total)",
        "histogram_fraction(0.25,0.75,counter_total)",
        "histogram_quantiles(counter_total,\"q\",0.25,0.75)",
    ] {
        let mut provider = FixtureProvider::new(1, 1, 2);
        for (index, series) in provider.series.iter_mut().enumerate() {
            series.labels[1].1 = b"same".to_vec();
            series.labels.push((
                b"le".to_vec(),
                if index == 0 {
                    b"1".to_vec()
                } else {
                    b"+Inf".to_vec()
                },
            ));
        }
        let engine = Engine::default();
        let control = Control::default();
        let mut settings = EngineOptions::default();
        settings.parser.experimental_functions = true;
        let query = engine
            .compile(source.as_bytes(), settings, &control)
            .unwrap();
        let mut sink = RecordingSink::default();
        let account = engine.accounting.query();
        let complete = query.execute_reported_in(
            &provider,
            QueryRequest::Instant { time_ms: 1000 },
            &control,
            &mut sink,
            &account,
        );
        let total = complete.observations.work;
        complete.result.unwrap();
        drop(account);
        // A cancellation at every work unit of the query: after the member reads, the landings fall
        // in the count requests.
        let mut begun = 0;
        for remaining in 1..total {
            let control = Control::default();
            let account = engine.accounting.query();
            let mut sink = RecordingSink::default();
            let (outcome, _) =
                crate::testing::test_storage::interrupt_after_units(&control, remaining, || {
                    query.execute_reported_in(
                        &provider,
                        QueryRequest::Instant { time_ms: 1000 },
                        &control,
                        &mut sink,
                        &account,
                    )
                });
            assert!(
                matches!(
                    outcome.result,
                    Err(ExecutionError::Evaluation(
                        EvaluationError::Interrupted(Interrupted::Cancelled)
                            | EvaluationError::Storage(StorageError::Interrupted(
                                Interrupted::Cancelled
                            ))
                    ))
                ),
                "{source}: landing {remaining} of {total}"
            );
            assert!(
                sink.aborted && !sink.committed,
                "{source}: landing {remaining}"
            );
            begun += usize::from(sink.begun);
            provider.assert_closed();
            drop(outcome);
            account.snapshot().assert_memory_released();
        }
        assert!(begun > 0, "{source}");
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn plural_quantiles_keep_duplicate_occurrences_until_the_source_cleanup_phase() {
    let call = "histogram_quantiles(counter_total,\"q\",0.25,0.75,0.25,0.75)";
    for delayed in [false, true] {
        for parent in ["", "sum by(q)", "topk(1,"] {
            let source = match parent {
                "" => call.to_owned(),
                "sum by(q)" => format!("{parent}({call})"),
                _ => format!("{parent}{call})"),
            };
            let mut provider = FixtureProvider::new(2, 1, 2);
            for (index, series) in provider.series.iter_mut().enumerate() {
                series.labels[1].1 = b"same".to_vec();
                series.labels.push((
                    b"le".to_vec(),
                    if index == 0 {
                        b"1".to_vec()
                    } else {
                        b"+Inf".to_vec()
                    },
                ));
            }
            let engine = Engine::default();
            let account = engine.accounting.clone();
            let control = Control::default();
            let mut settings = options(delayed);
            settings.parser.experimental_functions = true;
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            drop(engine);
            let outcome =
                query.collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control);
            if !delayed || parent.is_empty() {
                assert!(
                    is_duplicate(&outcome.unwrap_err()),
                    "{source} delayed {delayed}"
                );
            } else {
                let (result, _) = outcome.unwrap();
                let expected: &[f64] = if parent == "sum by(q)" {
                    &[0.5, 1.5]
                } else {
                    &[0.75]
                };
                assert_eq!(result.series.len(), expected.len(), "{source}");
                for (series, value) in result.series.iter().zip(expected) {
                    assert_eq!(float_bits(&series.points[0]), value.to_bits(), "{source}");
                }
                drop(result);
            }
            provider.assert_closed();
            drop(query);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn empty_plural_destination_errors_only_when_reserved_removal_visits_it() {
    let call = "histogram_quantiles(counter_total,\"\",0.25,0.75)";
    for delayed in [false, true] {
        for (source, removes_names, expected) in [
            (call.to_owned(), delayed, vec![0.25_f64, 0.75]),
            (format!("sum({call})"), false, vec![1.0]),
            (format!("sum(-({call}))"), !delayed, vec![-1.0]),
            (format!("sum(abs({call}))"), !delayed, vec![1.0]),
        ] {
            let mut provider = FixtureProvider::new(2, 1, 2);
            for (index, series) in provider.series.iter_mut().enumerate() {
                series.labels[1].1 = b"same".to_vec();
                series.labels.push((
                    b"le".to_vec(),
                    if index == 0 {
                        b"1".to_vec()
                    } else {
                        b"+Inf".to_vec()
                    },
                ));
            }
            let engine = Engine::default();
            let control = Control::default();
            let mut settings = options(delayed);
            settings.parser.experimental_functions = true;
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            let outcome =
                query.collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control);
            if removes_names {
                let error = outcome.unwrap_err();
                let ExecutionError::Evaluation(EvaluationError::WrappedRuntime(message)) = &error
                else {
                    panic!("unexpected empty-name failure: {error:?}");
                };
                assert_eq!(
                    &**message,
                    b"unexpected error: runtime error: index out of range [0] with length 0"
                );
                drop(error);
            } else {
                let (result, _) = outcome.unwrap();
                assert_eq!(result.series.len(), expected.len(), "{source}");
                for (series, value) in result.series.iter().zip(expected) {
                    assert_eq!(float_bits(&series.points[0]), value.to_bits(), "{source}");
                }
                if source == call {
                    assert!(
                        result
                            .series
                            .iter()
                            .all(|series| series.labels.0[0].name.is_empty())
                    );
                }
                drop(result);
            }
            provider.assert_closed();
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}
