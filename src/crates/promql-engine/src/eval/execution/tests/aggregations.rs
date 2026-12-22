// SPDX-License-Identifier: GPL-3.0-or-later
//! Aggregations over floats and histograms.
use super::*;

#[test]
fn complete_grouped_rate_threshold_pages_and_owned_release() {
    for page_size in [1, 17, 1024] {
        let provider = FixtureProvider::new(10_000, page_size, 2);
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(
                b"sum by(job)(rate(counter_total[10000s])) >= bool 2",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let (result, observations) = query
            .collect(
                &provider,
                QueryRequest::Instant {
                    time_ms: 10_000_000,
                },
                &control,
            )
            .unwrap();
        provider.assert_closed();
        // Both members supply the one rate operand at this tick.
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .peak
                .load(Ordering::Relaxed),
            2
        );
        assert_eq!(
            observations.samples_fetched,
            provider.series[0]
                .source
                .counters
                .samples_returned
                .load(Ordering::Relaxed) as u64
        );
        assert_eq!(
            observations.memory[MemoryKind::Workspace as usize].current,
            0
        );
        assert_eq!(
            observations.memory[MemoryKind::ProviderHeld as usize].current,
            0
        );
        assert_eq!(result.series.len(), 1);
        assert_eq!(result.series[0].labels.0.len(), 1);
        assert_eq!(&*result.series[0].labels.0[0].name, b"job");
        assert_eq!(&*result.series[0].labels.0[0].value, b"worker");
        assert!(matches!(
            result.series[0].points[0].value,
            OwnedValue::Float(0.0)
        ));
        drop(query);
        drop(provider);
        assert_eq!(
            engine.accounting.snapshot().memory[MemoryKind::Compiled as usize].current,
            0
        );
        assert!(engine.accounting.snapshot().memory[MemoryKind::Result as usize].current > 0);
        assert_eq!(&*result.series[0].labels.0[0].value, b"worker");
        drop(result);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn nested_aggregations_evaluate_without_recursion() {
    // Enough levels for recursion to overflow a test thread's default 2 MiB stack.
    const DEPTH: usize = 50_000;
    let mut source = b"sum(".repeat(DEPTH);
    source.extend_from_slice(b"counter_total");
    source.extend(std::iter::repeat_n(b')', DEPTH));
    let engine = Engine::default();
    let provider = FixtureProvider::new(1, 1, 1);
    let control = Control::default();
    let query = engine
        .compile(&source, EngineOptions::default(), &control)
        .unwrap();
    let (result, _) = query
        .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
        .unwrap();
    assert!(matches!(
        result.series[0].points[0].value,
        OwnedValue::Float(1.0)
    ));
    provider.assert_closed();
}

#[test]
fn aggregation_diagnostics_use_the_preprocessed_binary_child_span() {
    use crate::histogram::{FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    fn point<const DERIVED: bool>(index: usize) -> Sample {
        Sample {
            time_ms: 900 + index as i64 * 1000,
            start_time_ms: 0,
            value: if (index == 0) == DERIVED {
                SampleValue::FloatHistogram(FloatHistogram {
                    count: 3.0,
                    sum: 3.0,
                    positive_spans: Some(
                        vec![Span {
                            offset: 0,
                            length: 1,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![3.0].into()),
                    ..FloatHistogram::default()
                })
            } else {
                SampleValue::Float(if DERIVED { 1.0 } else { 5.0 })
            },
        }
    }
    let mut provider = FixtureProvider::new(2, 1, 2);
    provider.filter_selectors = true;
    for (index, series) in provider.series.iter_mut().enumerate() {
        series.labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (
                b"id".to_vec(),
                if index == 0 { &b"derived"[..] } else { b"raw" }.to_vec(),
            ),
        ];
    }
    provider.series[0].source.sample = point::<true>;
    provider.series[1].source.sample = point::<false>;
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        for (operator, position) in [
            ("sum", 19),
            ("avg", 19),
            ("min", 19),
            ("max", 19),
            ("stdvar", 22),
            ("stddev", 22),
        ] {
            if !delayed && matches!(operator, "sum" | "avg") {
                continue;
            }
            let source =
                format!("{operator} by(__name__)((m{{id=\"derived\"}}*1 or m{{id=\"raw\"}}))");
            let query = engine
                .compile(source.as_bytes(), options(delayed), &control)
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Instant { time_ms: 2000 },
                &control,
            );
            assert!(report.result.is_ok());
            assert_eq!(report.annotations.len(), 1, "{source}");
            for annotation in report.annotations.iter() {
                assert!(
                    annotation
                        .message
                        .ends_with(format!("(1:{position})").as_bytes()),
                    "{source}: {:?}",
                    annotation.message
                );
            }
            provider.assert_closed();
        }
    }
}

#[test]
fn native_vector_aggregations_preserve_owned_payloads_and_ignored_input_infos() {
    use crate::model::annotations::{AnnotationKind, Severity};
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut provider = FixtureProvider::new(3, page, 3);
            for series in &mut provider.series {
                series.labels[0].1 = b"m".to_vec();
                series.source.sample = native_range_sample;
            }
            let engine = Engine::default();
            let control = Control::default();
            for (source, count, sum, floats, ignored) in [
                ("sum(m)", 24.0, 6.0, None, false),
                ("avg(m)", 8.0, 2.0, None, false),
                ("count(m)", 0.0, 0.0, Some(3.0), false),
                ("group(m)", 0.0, 0.0, Some(1.0), false),
                ("min(m)", 0.0, 0.0, None, true),
                ("max(m)", 0.0, 0.0, None, true),
                ("stdvar(m)", 0.0, 0.0, None, true),
                ("stddev(m)", 0.0, 0.0, None, true),
            ] {
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let (result, observations) = query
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
                assert_eq!(result.series.len(), usize::from(!ignored), "{source}");
                assert_eq!(result.annotations.len(), usize::from(ignored), "{source}");
                if ignored {
                    let annotation = result.annotations.iter().next().unwrap();
                    assert!(matches!(
                        annotation.kind,
                        AnnotationKind::HistogramIgnoredInAggregation(_)
                    ));
                    assert_eq!(annotation.severity, Severity::Info);
                    assert_eq!(
                        annotation.span.expect("generated source position").start,
                        source.find('(').unwrap() + 1
                    );
                } else {
                    let series = &result.series[0];
                    assert!(series.labels.0.is_empty());
                    assert_eq!(series.points.len(), 3);
                    for (index, point) in series.points.iter().enumerate() {
                        match &point.value {
                            OwnedValue::Float(value) => assert_eq!(Some(*value), floats),
                            OwnedValue::Histogram(value) => {
                                let histogram = value.as_ref();
                                assert_eq!(histogram.count, count);
                                assert_eq!(histogram.sum, sum / 2.0 * (index + 1) as f64);
                                assert_eq!(
                                    histogram.positive_buckets.unwrap(),
                                    if source == "sum(m)" {
                                        &[3.0, 6.0, 9.0][..]
                                    } else {
                                        &[1.0, 2.0, 3.0][..]
                                    }
                                );
                            }
                        }
                    }
                }
                assert_eq!(
                    observations.memory[MemoryKind::ProviderHeld as usize].current,
                    0
                );
                provider.assert_closed();
                drop(query);
                drop(result);
                engine.accounting.snapshot().assert_memory_released();
            }
            // The collected native payload remains valid after the provider is gone.
            let query = engine
                .compile(b"sum(m)", options(delayed), &control)
                .unwrap();
            let (result, _) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
                .unwrap();
            provider.assert_closed();
            drop(provider);
            drop(query);
            let OwnedValue::Histogram(histogram) = &result.series[0].points[0].value else {
                unreachable!()
            };
            assert_eq!(histogram.as_ref().count, 24.0);
            assert_eq!(histogram.as_ref().sum, 6.0);
            drop(result);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn a_group_with_only_ignored_samples_at_one_step_has_a_result_at_the_next() {
    use crate::histogram::FloatHistogram;
    use crate::testing::samples::{Sample, SampleValue};
    fn at(time_ms: i64, value: SampleValue) -> Sample {
        Sample {
            time_ms,
            start_time_ms: 0,
            value,
        }
    }
    let mut provider = FixtureProvider::new(1, 1, 3);
    // At the first step the histogram reaches group `a` after a float has reached group `b`.
    let samples: [(&[u8], fn(usize) -> Sample); 3] = [
        (b"a", |_| at(1000, SampleValue::Float(5.0))),
        (b"b", |_| at(0, SampleValue::Float(1.0))),
        (b"a", |_| {
            at(0, SampleValue::FloatHistogram(FloatHistogram::default()))
        }),
    ];
    for (index, (series, (group, sample))) in provider.series.iter_mut().zip(samples).enumerate() {
        series.labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (b"group".to_vec(), group.to_vec()),
            (b"id".to_vec(), index.to_string().into_bytes()),
        ];
        series.source.sample = sample;
    }
    let engine = Engine::default();
    let control = Control::default();
    for expression in ["min by (group) (m)", "max by (group) (m)"] {
        let query = engine
            .compile(expression.as_bytes(), options(false), &control)
            .unwrap();
        let request = QueryRequest::Range {
            start_ms: 0,
            end_ms: 1000,
            step_ms: 1000,
        };
        let (result, _) = query.collect(&provider, request, &control).unwrap();
        let points: Vec<Vec<_>> = result
            .series
            .iter()
            .map(|series| {
                let points = series.points.iter();
                points.map(|p| (p.time_ms, float_bits(p))).collect()
            })
            .collect();
        let (one, five) = (1.0_f64.to_bits(), 5.0_f64.to_bits());
        assert_eq!(
            points,
            [vec![(1000, five)], vec![(0, one), (1000, one)]],
            "{expression}"
        );
    }
    provider.assert_closed();
}
