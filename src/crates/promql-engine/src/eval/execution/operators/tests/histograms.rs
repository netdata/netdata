// SPDX-License-Identifier: GPL-3.0-or-later
//! Functions of classic and native histograms.
use super::*;

#[test]
fn histogram_count_over_rate_preserves_bucket_resets_before_projection() {
    use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};

    fn sample<const RESET: bool>(index: usize) -> Sample {
        let (time_ms, buckets, sum) = [
            (500, [30., 40.], 190.),
            (1000, [15., 20.], 95.), // Excluded left endpoint.
            (2000, [1., 2.], 9.),
            (2250, [0.1, 0.2], f64::from_bits(STALE_NAN_BITS)),
            (3000, if RESET { [0.5, 4.5] } else { [1.5, 3.5] }, 14.),
            (4000, [3., 6.], 27.),
        ][index];
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                schema: CUSTOM_BUCKETS_SCHEMA,
                count: buckets.iter().sum(),
                sum,
                positive_spans: Some(
                    vec![Span {
                        offset: 1,
                        length: 2,
                    }]
                    .into(),
                ),
                positive_buckets: Some(buckets.to_vec().into()),
                custom_values: Some(vec![0., 2., 6.].into()),
                ..Default::default()
            }),
        }
    }

    let control = Control::default();
    for (expression, request, ticks) in [
        (
            "abs(histogram_count(rate(counter_total[3s])))",
            QueryRequest::Instant { time_ms: 4000 },
            1,
        ),
        (
            "abs(histogram_count(rate(counter_total[3s] @ 4)))",
            range(6000, 9000, 1000),
            4,
        ),
    ] {
        let query = Engine::default()
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(6, 1, 2);
        provider.series[0].source.sample = sample::<true>;
        provider.series[1].source.sample = sample::<false>;
        let (answer, work) = collect(&query, &provider, request);
        assert_eq!(answer.series.len(), 2);
        for (row, expected) in answer.series.iter().zip([4.0_f64, 3.0]) {
            assert_eq!(row.points.len(), ticks);
            assert!(
                floats(row)
                    .iter()
                    .all(|&(_, bits)| bits == expected.to_bits())
            );
        }
        assert_eq!(work.statistics.samples.samples_read, 66);
        assert_eq!(
            work.statistics.samples.total_queryable_samples,
            66 * ticks as u64
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .peak
                .load(Ordering::Relaxed),
            1
        );
    }
}

#[test]
fn histogram_distribution_maps_compose_and_warn_on_empty_input() {
    use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};

    fn histogram(index: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(FloatHistogram {
                schema: CUSTOM_BUCKETS_SCHEMA,
                count: 4.0,
                sum: 12.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 1,
                        length: 1,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![4.0].into()),
                custom_values: Some(vec![0.0, 4.0].into()),
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    let engine = Engine::default();
    for (expression, expected) in [
        ("abs(histogram_quantile(0.5, counter_total))", 2.0_f64),
        (
            "histogram_fraction(0, 2, last_over_time(counter_total[3s]))",
            0.5,
        ),
        ("histogram_count(-last_over_time(counter_total[3s]))", -4.0),
        ("histogram_sum(last_over_time(counter_total[3s]) * 2)", 24.0),
        (
            "abs(histogram_count(last_over_time(counter_total[3s])))",
            4.0,
        ),
        (
            "abs(histogram_stdvar(last_over_time(counter_total[3s])))",
            1.0,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = histogram;
        let (answer, work) = collect(&query, &provider, range(2000, 4000, 1000));
        assert_eq!(
            floats(&answer.series[0]),
            [2000, 3000, 4000].map(|t| (t, expected.to_bits()))
        );
        assert!(answer.annotations.is_empty());
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        work.assert_memory_released();
    }

    let expression = b"histogram_fraction(0, 2, last_over_time(counter_total[3s]))";
    let ticks = range(2000, 4000, 1000);
    for delayed in [false, true] {
        let options = EngineOptions {
            start_timestamps: true,
            delayed_name_removal: delayed,
            ..EngineOptions::default()
        };
        let query = engine.compile(expression, options, &control).unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        provider.series[0].source.sample = histogram;
        let (answer, work) = collect(&query, &provider, ticks);
        let [row] = &answer.series[..] else {
            panic!("expected the member with histogram samples");
        };
        assert_eq!(
            floats(row),
            [2000, 3000, 4000].map(|t| (t, 0.5_f64.to_bits()))
        );
        assert_eq!(answer.annotations.len(), 1);
        let note = answer.annotations.get(0).expect("missing bucket label");
        assert_eq!(note.kind, AnnotationKind::BadBucketLabel);
        reference::check(&query, None, &answer, &work);
        drop((answer, query));
        engine.accounting.snapshot().assert_memory_released();
    }

    let query = engine
        .compile(
            b"histogram_quantile(2, missing)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(0, 1, 0);
    let (answer, work) = collect(&query, &provider, range(2000, 4000, 1000));
    assert!(answer.series.is_empty());
    assert_eq!(
        answer
            .annotations
            .iter()
            .map(|note| note.kind)
            .collect::<Vec<_>>(),
        [AnnotationKind::InvalidQuantile]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 0);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn dynamic_histogram_quantile_keeps_distinct_empty_roster_warnings() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"histogram_quantile(time(), missing @ 3)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let request = range(2000, 4000, 1000);
    let (actual, observed) = collect(&query, &FixtureProvider::new(0, 1, 0), request);
    assert!(actual.series.is_empty());
    assert_eq!(actual.annotations.len(), 3);
    reference::check(&query, None, &actual, &observed);
    assert_eq!(observed.statistics.samples.total_queryable_samples, 0);
    drop((actual, query, observed));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_histogram_count_and_sum_use_composable_map_nodes() {
    let control = Control::default();
    let engine = Engine::default();
    for (function, aggregate, values) in [
        ("histogram_count", "sum", [2.0_f64, 4.0, 6.0]),
        ("histogram_sum", "sum", [4.0_f64, 8.0, 12.0]),
        ("histogram_count", "avg", [1.0_f64, 2.0, 3.0]),
    ] {
        for fixed in [false, true] {
            let modifier = if fixed { " @ 1" } else { "" };
            let expression =
                format!("{function}({aggregate} by(__name__,job)(counter_total{modifier}))");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(3, 17, 2);
            for series in &mut provider.series {
                series.source.sample = native_counter;
            }
            let request = if fixed {
                range(2000, 4000, 1000)
            } else {
                range(1000, 3000, 1000)
            };
            let (answer, observations) = collect(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{expression}");
            let expected: Vec<_> = if fixed {
                [2000, 3000, 4000]
                    .map(|time| (time, values[0].to_bits()))
                    .to_vec()
            } else {
                [1000, 2000, 3000]
                    .into_iter()
                    .zip(values)
                    .map(|(time, value)| (time, value.to_bits()))
                    .collect()
            };
            assert_eq!(floats(&answer.series[0]), expected, "{expression}");
            assert!(
                answer.series[0]
                    .labels
                    .0
                    .iter()
                    .any(|label| &*label.name == b"job")
            );
            assert!(
                answer.series[0]
                    .labels
                    .0
                    .iter()
                    .all(|label| &*label.name != b"__name__")
            );
            assert_eq!(observations.statistics.samples.total_queryable_samples, 66);
            observations.assert_memory_released();
            provider.assert_closed();
        }
    }

    for fixed in [false, true] {
        let modifier = if fixed { " @ 1" } else { "" };
        let expression = format!("histogram_count(sum(counter_total{modifier}))");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(3, 17, 2);
        let request = if fixed {
            range(2000, 4000, 1000)
        } else {
            range(1000, 3000, 1000)
        };
        let (answer, observations) = collect(&query, &provider, request);
        assert!(answer.series.is_empty(), "{expression}");
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_graph_root_projects_native_labels_and_joins_disjoint_ticks() {
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [true, false] {
        let query = engine
            .compile(
                br#"histogram_fraction(-Inf,+Inf,{job="worker"})"#,
                EngineOptions {
                    delayed_name_removal: delayed,
                    lookback_ms: 500,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 2);
        for (i, series) in provider.series.iter_mut().enumerate() {
            series.labels = vec![
                (b"__name__".to_vec(), [b'a' + i as u8].to_vec()),
                (b"__type__".to_vec(), b"histogram".to_vec()),
                (b"__unit__".to_vec(), b"seconds".to_vec()),
                (b"job".to_vec(), b"worker".to_vec()),
            ];
        }
        provider.series[0].source.sample = zero_histogram;
        provider.series[1].source.sample = |i| zero_histogram(i + 1);
        let (answer, _) = collect(&query, &provider, range(1000, 2000, 1000));
        // All four observations are zero, so the full interval contains the entire population.
        let [row] = &answer.series[..] else {
            panic!("disjoint points with the same final labels form one row");
        };
        assert_eq!(
            floats(row),
            [(1000, 1.0_f64.to_bits()), (2000, 1.0_f64.to_bits())]
        );
        assert_eq!(row.labels.0.len(), 1);
        assert_eq!(&row.labels.0[0].name[..], b"job");
        assert_eq!(&row.labels.0[0].value[..], b"worker");
        drop(answer);
        provider.series[1].source.sample = zero_histogram;
        let mut sink = Transaction::default();
        let report =
            query.execute_reported(&provider, range(1000, 2000, 1000), &control, &mut sink);
        assert!(matches!(
            report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                "vector cannot contain metrics with the same labelset"
            )))
        ));
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_graph_root_plural_collision_yields_to_a_later_required_read() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            br#"histogram_quantiles(counter_total,"start",0.25,0.75)"#,
            EngineOptions {
                parser: ParserOptions {
                    experimental_functions: true,
                    ..Default::default()
                },
                delayed_name_removal: true,
                ..Default::default()
            },
            &control,
        )
        .unwrap();
    for source_fails in [false, true] {
        let mut provider = FixtureProvider::new(3, 1, 2);
        for series in &mut provider.series {
            series.labels[1].0 = b"start".to_vec();
            series.labels.sort_by(|a, b| a.0.cmp(&b.0));
            series.source.sample = zero_histogram;
        }
        if source_fails {
            provider.series[0].source.fail_position = Some(2);
        }
        let mut sink = Transaction::default();
        let report =
            query.execute_reported(&provider, range(1000, 3000, 1000), &control, &mut sink);
        if source_fails {
            assert!(
                matches!(report.result, Err(ExecutionError::Evaluation(
                EvaluationError::Storage(StorageError::Provider(ref e))
            )) if &e[..] == b"injected page failure"),
                "{:?}",
                report.result
            );
        } else {
            // Both native series write the same requested quantile to their only distinct label.
            assert!(
                matches!(
                    report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                        "vector cannot contain metrics with the same labelset"
                    )))
                ),
                "{:?}",
                report.result
            );
        }
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_graph_classic_monotonicity_counts_shared_callbacks() {
    fn bucket<const N: usize>(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float((N * (index + 1)) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let mut provider = FixtureProvider::new(3, 1, 3);
    let buckets: [(&[u8], fn(usize) -> Sample); 3] = [
        (b"1", bucket::<2>),
        (b"2", bucket::<1>),
        (b"+Inf", bucket::<4>),
    ];
    for (series, (bound, sample)) in provider.series.iter_mut().zip(buckets) {
        series.labels[1] = (b"le".to_vec(), bound.to_vec());
        series.labels.sort_by(|a, b| a.0.cmp(&b.0));
        series.source.sample = sample;
    }
    let control = Control::default();
    let engine = Engine::default();
    for (expression, occurrences, position) in [
        ("histogram_quantile(.5, counter_total)", 10, "(1:24)"),
        ("abs(histogram_quantile(.5, counter_total))", 10, "(1:28)"),
        (
            "histogram_quantile(scalar(histogram_quantile(.5, counter_total)) / 2, counter_total)",
            16,
            "(1:50)",
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, _) = collect(&query, &provider, range(1000, 3000, 1000));
        // Corrected buckets are 2n, 2n, 4n. Both calls select the first bound.
        assert_eq!(
            floats(&answer.series[0]),
            [1000, 2000, 3000].map(|t| (t, 1.0_f64.to_bits()))
        );
        assert_eq!(answer.annotations.len(), 1);
        let note = answer.annotations.iter().next().unwrap();
        // The inner shared count grows 1, 4, 10. The outer contributes 1+2+3
        // to the existing warning and keeps its first position.
        assert_eq!(note.occurrences, occurrences);
        assert!(
            std::str::from_utf8(note.message)
                .unwrap()
                .ends_with(position)
        );
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn general_map_classic_and_plural_histogram_calls() {
    fn one(_: usize) -> Sample {
        Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::Float(1.0),
        }
    }
    fn three(_: usize) -> Sample {
        Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::Float(3.0),
        }
    }
    fn four(_: usize) -> Sample {
        Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::Float(4.0),
        }
    }
    fn classic_histogram() -> FixtureProvider {
        let mut provider = FixtureProvider::new(1, 1, 3);
        let samples: [fn(usize) -> Sample; 3] = [one, three, four];
        for (index, (series, bound)) in provider
            .series
            .iter_mut()
            .zip(["1", "2", "+Inf"])
            .enumerate()
        {
            series.labels = series
                .labels
                .iter()
                .map(|(name, value)| {
                    (
                        name.clone(),
                        if name == b"instance" {
                            b"0".to_vec()
                        } else {
                            value.clone()
                        },
                    )
                })
                .collect();
            series
                .labels
                .push((b"le".to_vec(), bound.as_bytes().to_vec()));
            series.labels.sort_by(|a, b| a.0.cmp(&b.0));
            series.source.sample = samples[index];
        }
        provider
    }

    let control = Control::default();
    let engine = Engine::default();
    for (call, expected) in [
        ("histogram_quantile(0.5, {job=\"worker\"})", 1.5_f64),
        ("histogram_fraction(1, 3, {job=\"worker\"})", 0.5_f64),
    ] {
        for fixed in [false, true] {
            let expression = if fixed {
                call.replace("{job=\"worker\"}", "{job=\"worker\"} @ 1")
            } else {
                call.to_owned()
            };
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = classic_histogram();
            let request = if fixed {
                range(2000, 4000, 1000)
            } else {
                range(1000, 3000, 1000)
            };
            let (answer, observations) = collect(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{expression}");
            let times = if fixed {
                [2000, 3000, 4000]
            } else {
                [1000, 2000, 3000]
            };
            assert_eq!(
                floats(&answer.series[0]),
                times.map(|time| (time, expected.to_bits())),
                "{expression}"
            );
            assert!(answer.annotations.is_empty(), "{expression}");
            observations.assert_memory_released();
            provider.assert_closed();
        }
    }

    let query = engine
        .compile(
            br#"histogram_quantiles({job="worker"},"quantile",0.25,0.75)"#,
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
    let provider = classic_histogram();
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(answer.series.len(), 2);
    for (quantile, expected) in [("0.25", 1.0_f64), ("0.75", 2.0_f64)] {
        let series = answer
            .series
            .iter()
            .find(|series| {
                series.labels.0.iter().any(|label| {
                    &*label.name == b"quantile" && &*label.value == quantile.as_bytes()
                })
            })
            .expect("plural quantile label");
        assert_eq!(floats(series), [(1000, expected.to_bits())]);
        assert!(
            series
                .labels
                .0
                .iter()
                .all(|label| &*label.name != b"__name__" && &*label.name != b"le")
        );
    }
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            br#"histogram_quantile(0.5, {job="worker"})"#,
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = classic_histogram();
    for series in &mut provider.series {
        series
            .labels
            .iter_mut()
            .find(|(name, _)| name == b"le")
            .expect("le label")
            .1 = b"invalid".to_vec();
    }
    let (answer, _, output) =
        collect_with_account(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert!(answer.series.is_empty());
    assert!(!answer.annotations.is_empty());
    drop(answer);
    output.snapshot().assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn delayed_cleanup_failure_keeps_the_annotations_of_the_whole_evaluation() {
    // With delayed name removal Go drops reserved labels in cleanupMetricLabels after the
    // whole evaluation (engine.go:1246-1254, 4316-4338). An empty destination label name sorts
    // first and DropReserved panics; Eval's named result keeps every annotation already
    // collected (1222-1244). Here: the monotonicity info of the steps at 0s, 2s and 4s.
    // Expected values: Prometheus v0.315.0 through the conformance oracle.
    fn point(index: usize, value: f64) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    fn full(index: usize) -> Sample {
        point(index, 3.0)
    }
    fn alternating(index: usize) -> Sample {
        point(index, [2.0, 3.0][index % 2])
    }
    let provider = |page| {
        let mut provider = FixtureProvider::new(6, page, 3);
        let samples: [fn(usize) -> Sample; 3] = [full, alternating, full];
        for ((series, bound), sample) in provider
            .series
            .iter_mut()
            .zip(["1", "2", "+Inf"])
            .zip(samples)
        {
            series.labels = vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (b"le".to_vec(), bound.as_bytes().to_vec()),
                (b"role".to_vec(), b"a".to_vec()),
            ];
            series.source.sample = sample;
        }
        provider
    };
    let info = |samples: u32, from: u32, to: u32, column: u32| {
        format!(
            "PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see \
             https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) \
             for metric name \"m\", from buckets 2 to 2, with a max diff of 1, over {samples} \
             samples from 1970-01-01T00:00:0{from}Z to 1970-01-01T00:00:0{to}Z (1:{column})"
        )
    };
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..ParserOptions::default()
        },
        delayed_name_removal: true,
        ..EngineOptions::default()
    };
    let plural = r#"histogram_quantiles(m,"",.25,.75)"#;
    let cases = [
        (
            plural.to_string(),
            range(0, 5000, 1000),
            Some(info(52, 0, 4, 21)),
        ),
        (
            format!("abs({plural})"),
            range(0, 5000, 1000),
            Some(info(52, 0, 4, 25)),
        ),
        (
            format!("sum without(q)({plural})"),
            range(0, 5000, 1000),
            Some(info(52, 0, 4, 36)),
        ),
        (
            plural.to_string(),
            range(0, 0, 1000),
            Some(info(1, 0, 0, 21)),
        ),
        (
            format!("abs({plural})"),
            QueryRequest::Instant { time_ms: 2000 },
            Some(info(1, 2, 2, 25)),
        ),
        (
            plural.to_string(),
            QueryRequest::Instant { time_ms: 1000 },
            None,
        ),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        for (expression, request, expected) in &cases {
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            let members = provider(page);
            let output = EngineAccounting::default().query();
            let mut sink = Collector::new(&output);
            let report = query.execute_request_reported_in(
                &members,
                (*request).into(),
                &control,
                &mut sink,
                &output,
            );
            let Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(message))) =
                &report.result
            else {
                panic!(
                    "{expression}/{page}: runtime failure, got {:?}",
                    report.result
                )
            };
            assert_eq!(
                &message[..],
                b"unexpected error: runtime error: index out of range [0] with length 0",
                "{expression}/{page}"
            );
            let messages: Vec<_> = report
                .annotations
                .iter()
                .map(|annotation| {
                    assert_eq!(
                        annotation.severity,
                        crate::model::annotations::Severity::Info,
                        "{expression}/{page}"
                    );
                    String::from_utf8(annotation.message.to_vec()).unwrap()
                })
                .collect();
            assert_eq!(
                messages,
                Vec::from_iter(expected.clone()),
                "{expression}/{page}"
            );
            members.assert_closed();
            drop(report);
            drop(sink);
            output.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn histogram_maps_over_grouped_windows_use_the_compiled_bucket_projection() {
    fn counter(index: usize) -> Sample {
        let n = (index + 1) as f64;
        Sample {
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                zero_threshold: 1.0,
                count: n,
                zero_count: n,
                sum: n * 0.25,
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = binary_provider(4, 1, &[b"m_total", b"m_total"]);
    for member in &mut provider.series {
        member.source.sample = counter;
    }
    for (expr, values) in [
        // The last two histograms each have sum n/4. The merged rate is symmetric in the zero bucket.
        (
            "histogram_sum(sum(last_over_time(m_total[3s])))",
            [1.5_f64, 2.0],
        ),
        ("histogram_quantile(.5,sum(rate(m_total[3s])))", [0.0, 0.0]),
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, _, account) =
            collect_with_account(&query, &provider, range(3_000, 4_000, 1_000));
        let [row] = &*answer.series else {
            panic!("expected one grouped native result for {expr}")
        };
        assert!(row.labels.0.is_empty());
        assert_eq!(
            floats(row),
            [(3000, values[0].to_bits()), (4000, values[1].to_bits())]
        );
        assert!(answer.annotations.is_empty());
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_window_rate_groups_classic_buckets_at_every_clock() {
    fn bucket<const RATE: usize>(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(((index + 1) * RATE) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(4, 1, 3);
    let bounds: [(&[u8], fn(usize) -> Sample); 3] = [
        (b"1", bucket::<1>),
        (b"2", bucket::<3>),
        (b"+Inf", bucket::<4>),
    ];
    for (series, (bound, sample)) in provider.series.iter_mut().zip(bounds) {
        series.labels[1] = (b"le".to_vec(), bound.to_vec());
        series.labels.sort_by(|a, b| a.0.cmp(&b.0));
        series.source.sample = sample;
    }
    for (modifier, request, times) in [
        ("", QueryRequest::Instant { time_ms: 3000 }, vec![3000]),
        (" @ 3", range(3000, 4000, 1000), vec![3000, 4000]),
        ("", range(3000, 4000, 1000), vec![3000, 4000]),
    ] {
        let rate = format!("rate(counter_total[3s]{modifier})");
        // Cumulative rates at the three bounds have ratio 1:3:4. Rank 2 is halfway from 1 to 2.
        for (expr, value) in [
            (format!("histogram_quantile(.5,{rate})"), 1.5_f64),
            (
                format!("histogram_quantile(.5,sum by (job,le)({rate}))"),
                1.5_f64,
            ),
            (
                format!("histogram_quantile(.5,avg by (job,le)({rate}))"),
                1.5_f64,
            ),
            (format!("histogram_fraction(1,3,{rate})"), 0.5_f64),
        ] {
            let query = engine
                .compile(expr.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let (answer, _) = collect(&query, &provider, request);
            assert!(answer.annotations.is_empty(), "{expr}");
            let [row] = &answer.series[..] else {
                panic!("expected one combined bucket series for {expr}")
            };
            assert_eq!(
                floats(row),
                times
                    .iter()
                    .map(|t| (*t, value.to_bits()))
                    .collect::<Vec<_>>(),
                "{expr}"
            );
            assert_eq!(row.labels.0.len(), 1);
            assert_eq!(&row.labels.0[0].name[..], b"job");
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_group_statistics_decode_each_series_before_aggregation() {
    use crate::histogram::{FloatHistogram, Span};
    fn histogram<const EARLY: bool>(i: usize) -> Sample {
        let count = if EARLY {
            [3.0, 2.0, 2.0, 3.0]
        } else {
            [0.0, 2.0, 3.0, 2.0]
        }[i];
        Sample {
            time_ms: i as i64 * 60_000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                count,
                sum: 1.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 3,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0; 3].into()),
                ..Default::default()
            }),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(4, 1, 2);
    provider.series[0].source.sample = histogram::<true>;
    provider.series[1].source.sample = histogram::<false>;
    // native_histograms.test:1941. The last raw point resets only the late counter.
    for (expr, first, last) in [
        ("histogram_count(sum(counter_total))", 3.0_f64, 5.0_f64),
        ("histogram_count(avg(counter_total))", 1.5, 2.5),
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for (time, value, notes) in [(300_000, last, 1), (30_000, first, 0)] {
            let (answer, work) =
                collect(&query, &provider, QueryRequest::Instant { time_ms: time });
            assert_eq!(
                floats(&answer.series[0]),
                [(time, value.to_bits())],
                "{expr}"
            );
            assert_eq!(
                answer
                    .annotations
                    .iter()
                    .filter(|n| n
                        .raw_message
                        .windows(b"conflicting counter resets".len())
                        .any(|s| s == b"conflicting counter resets"))
                    .count(),
                notes,
                "{expr}"
            );
            assert_eq!(
                work.statistics.samples.total_queryable_samples, 22,
                "two header samples for {expr}"
            );
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn statistics_windows_forget_the_previous_histogram_where_go_seeks() {
    use crate::histogram::{FloatHistogram, NOT_RESET, UNKNOWN_RESET};
    use crate::model::annotations::HistogramOperation;
    // fold_geometry `geometry-reset-hint-*`: P (count 8) precedes the window (4000, 5000]
    // whose first histogram (count 4) has an unknown hint and the second a not-reset hint.
    // Go derives the unknown hint from the previous histogram it read, unless its
    // buffered iterator sought past the sample where the previous step stopped.
    fn point(index: usize, points: &[(i64, f64, Option<u8>)]) -> Sample {
        let (time_ms, count, hint) = points[index];
        Sample {
            time_ms,
            start_time_ms: 0,
            value: match hint {
                None => SampleValue::Float(count),
                Some(reset_hint) => SampleValue::FloatHistogram(FloatHistogram {
                    reset_hint,
                    count,
                    zero_count: count,
                    sum: count,
                    ..Default::default()
                }),
            },
        }
    }
    const WINDOW: [(i64, f64, Option<u8>); 2] =
        [(4100, 4., Some(UNKNOWN_RESET)), (5000, 5., Some(NOT_RESET))];
    fn lookahead(index: usize) -> Sample {
        point(index, &[(2600, 8., Some(NOT_RESET)), WINDOW[0], WINDOW[1]])
    }
    fn endpoint(index: usize) -> Sample {
        point(index, &[(3000, 8., Some(NOT_RESET)), WINDOW[0], WINDOW[1]])
    }
    fn gap(index: usize) -> Sample {
        point(index, &[(3500, 8., Some(NOT_RESET)), WINDOW[0], WINDOW[1]])
    }
    fn seek_to_lower(index: usize) -> Sample {
        point(
            index,
            &[
                (3500, 1., None),
                (4000, 8., Some(NOT_RESET)),
                WINDOW[0],
                WINDOW[1],
            ],
        )
    }
    let aggregation = [AnnotationKind::HistogramCounterResetCollision(
        HistogramOperation::Aggregation,
    )];
    let addition = [AnnotationKind::HistogramCounterResetCollision(
        HistogramOperation::Addition,
    )];
    type Expected<'a> = (&'a [(i64, f64)], &'a [AnnotationKind]);
    // Values and annotations as the oracle answers the fold_geometry cases.
    let geometries: [(&str, fn(usize) -> Sample, usize, Expected, Expected); 4] = [
        (
            "lookahead",
            lookahead,
            3,
            (&[(3000, 8.), (5000, 9.)], &aggregation),
            (&[(3000, 16.)], &addition),
        ),
        (
            "endpoint",
            endpoint,
            3,
            (&[(3000, 8.), (5000, 9.)], &[]),
            (&[(5000, 9.)], &[]),
        ),
        ("gap", gap, 3, (&[(5000, 9.)], &[]), (&[(5000, 9.)], &[])),
        (
            "seek-to-lower",
            seek_to_lower,
            4,
            (&[(5000, 9.)], &aggregation),
            (&[], &addition),
        ),
    ];
    let engine = Engine::default();
    let control = Control::default();
    for (index, expr) in [
        "histogram_count(sum_over_time(counter_total[1s]))",
        "histogram_count(last_over_time(counter_total[1s]) + last_over_time(counter_total[1s] offset 100ms))",
    ]
    .into_iter()
    .enumerate()
    {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for (name, sample, count, sum, pair) in geometries {
            let (points, notes) = [sum, pair][index];
            for page_size in [1, 17, 1024] {
                let mut provider = FixtureProvider::new(count, page_size, 1);
                provider.series[0].source.sample = sample;
                let (answer, _) = collect(&query, &provider, range(1000, 5000, 2000));
                let actual: Vec<_> = answer.series.iter().flat_map(floats).collect();
                let wanted: Vec<_> = points.iter().map(|(t, v)| (*t, v.to_bits())).collect();
                assert_eq!(actual, wanted, "{name} {expr} page {page_size}");
                let kinds: Vec<_> = answer.annotations.iter().map(|n| n.kind).collect();
                assert_eq!(kinds, notes, "{name} {expr} page {page_size}");
            }
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn histogram_binary_operands_keep_their_own_decoding_mode() {
    use crate::histogram::{FloatHistogram, GAUGE, Span};
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = |_| Sample {
        time_ms: 0,
        start_time_ms: 0,
        value: SampleValue::FloatHistogram(FloatHistogram {
            count: 10.0,
            sum: 50.0,
            reset_hint: GAUGE,
            positive_spans: Some(
                vec![Span {
                    offset: 0,
                    length: 4,
                }]
                .into(),
            ),
            positive_buckets: Some(vec![1.0, 2.0, 3.0, 4.0].into()),
            ..Default::default()
        }),
    };
    // native_histograms.test:1975. The enclosing function selects the decoder independently on each AST path.
    for (expr, value, units) in [
        (
            "histogram_count(counter_total unless histogram_quantile(.5,counter_total) < 3)",
            10.0_f64,
            24,
        ),
        (
            "histogram_quantile(.5,counter_total unless histogram_count(counter_total) == 0)",
            3.1748021039363987,
            26,
        ),
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, work) = collect(&query, &provider, QueryRequest::Instant { time_ms: 60_000 });
        assert_eq!(
            floats(&answer.series[0]),
            [(60_000, value.to_bits())],
            "{expr}"
        );
        assert_eq!(
            work.statistics.samples.total_queryable_samples, units,
            "{expr}"
        );
    }
    engine.accounting.snapshot().assert_memory_released();
}
