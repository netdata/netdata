// SPDX-License-Identifier: GPL-3.0-or-later
//! Functions and operators that map each sample to one, over selectors and windows.
use super::*;

#[test]
fn expanded_operand_roster_survives_expansion_of_another_selector() {
    let engine = Engine::default();
    let control = Control::default();
    let compiled = engine
        .compile(
            b"counter_total + missing",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let Expr::Binary { left, right, .. } =
        compiled.expression.arena[compiled.expression.root].expression
    else {
        unreachable!()
    };
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.filter_selectors = true;
    let account = compiled.execution_accounting();
    {
        let header = compiled
            .header(QueryRequest::Instant { time_ms: 1000 })
            .unwrap();
        let prepared = Prepared::new(
            &compiled.expression,
            &compiled.preprocessing,
            header,
            compiled.options.no_step_subquery_interval_ms,
            &control,
            &account,
        )
        .unwrap();
        let options = compiled.evaluation_options(prepared.evaluator_header(), 1000, &prepared);
        let bounds =
            crate::plan::bounds::find(&compiled.expression, options, &prepared, &control, &account)
                .unwrap();
        let query = provider.open(bounds, &control).unwrap();
        let catalog = Catalog::new(
            &query,
            &compiled.expression,
            &prepared,
            options,
            compiled.options.no_step_subquery_interval_ms,
            &control,
            &account,
        )
        .unwrap();
        let expand = |node| {
            catalog
                .expand(node, &control, &account)
                .unwrap_or_else(|failure| panic!("{:?}", failure.error));
        };
        expand(left);
        let held = catalog.roster_view(left);
        expand(right);
        let empty = catalog.roster_view(right);
        let calls = account.snapshot().provider_calls;
        expand(right);
        // The exhausted iterator still supplies its terminal status and diagnostics.
        assert_eq!(account.snapshot().provider_calls, calls + 2);
        expand(left);
        assert_eq!(account.snapshot().provider_calls, calls + 2);
        assert!(empty.is_empty());
        assert_eq!(held.len(), 2);
        assert!(std::ptr::eq(
            held.as_ptr(),
            catalog.roster_view(left).as_ptr()
        ));
    }
    provider.assert_closed();
    drop((compiled, account));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn interleaved_label_calls_observe_each_window_and_selector_map_projection() {
    let control = Control::default();
    for delayed in [false, true] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..Default::default()
        };
        for value in ["counter_total", "last_over_time(counter_total[1s])"] {
            let capture =
                format!("label_replace({value}, \"source\", \"$1\", \"__name__\", \"(.+)\")");
            let around =
                format!("label_replace(abs({value}), \"source\", \"$1\", \"__name__\", \"(.+)\")");
            for (expression, has_source) in [(format!("abs({capture})"), true), (around, delayed)] {
                let query = Engine::default()
                    .compile(expression.as_bytes(), options, &control)
                    .unwrap();
                let provider = FixtureProvider::new(3, 1, 1);
                let (answer, _) = collect(&query, &provider, range(1000, 3000, 1000));
                let [row] = &answer.series[..] else {
                    panic!("expected one series")
                };
                assert_eq!(
                    floats(row),
                    [
                        (1000, 1f64.to_bits()),
                        (2000, 2f64.to_bits()),
                        (3000, 3f64.to_bits())
                    ]
                );
                let label = row.labels.0.iter().find(|l| &l.name[..] == b"source");
                assert_eq!(
                    label.map(|l| &l.value[..]),
                    has_source.then_some(&b"counter_total"[..]),
                    "{expression}"
                );
                assert!(row.labels.0.iter().all(|l| &l.name[..] != b"__name__"));
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    1
                );
            }
        }
    }
}

#[test]
fn label_maps_around_a_fixed_window_timestamp_keep_the_request_clock() {
    let control = Control::default();
    let expression = br#"label_join(timestamp(label_replace(last_over_time(counter_total[2s] @ 3),"source","$1","__name__","(.+)")),"row","/","source","instance")"#;
    for delayed in [false, true] {
        let query = Engine::default()
            .compile(
                expression,
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let provider = FixtureProvider::new(4, 1, 1);
        let (answer, cost) = collect(&query, &provider, range(1500, 3500, 1000));
        let [row] = &answer.series[..] else {
            panic!("expected one row");
        };
        assert_eq!(
            floats(row),
            [1500, 2500, 3500].map(|t| (t, (t as f64 / 1000.).to_bits()))
        );
        assert!(
            row.labels
                .0
                .iter()
                .any(|label| &*label.name == b"row" && &*label.value == b"counter_total/0")
        );
        assert!(row.labels.0.iter().all(|label| &*label.name != b"__name__"));
        assert!(answer.annotations.is_empty());
        let samples = cost.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (6, 2)
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        drop(answer);
        cost.assert_memory_released();
    }
}

#[test]
fn moving_source_timestamps_publish_the_complete_rewritten_row_on_every_callback() {
    #[derive(Default)]
    struct Sink {
        points: Vec<(usize, i64, u64)>,
    }

    impl OutputSink for Sink {
        fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
            Ok(())
        }
        fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
            if let OutputChunk::Series {
                series_id,
                labels,
                points,
            } = chunk
            {
                let id = series_id.to_string();
                let source = format!("worker/{id}");
                let expected = [
                    (&b"instance"[..], id.as_bytes()),
                    (&b"job"[..], &b"worker"[..]),
                    (&b"source"[..], source.as_bytes()),
                ];
                assert!(labels.iter().map(|l| (l.name, l.value)).eq(expected));
                for point in points {
                    let SampleValueRef::Float(value) = point.value else {
                        panic!("expected timestamp")
                    };
                    self.points
                        .push((series_id, point.time_ms, value.to_bits()));
                }
            }
            Ok(())
        }
        fn commit(&mut self, _: &QueryObservations) -> Result<(), AccountedVec<u8>> {
            Ok(())
        }
        fn abort(&mut self) {
            self.points.clear();
        }
    }

    let engine = Engine::default();
    let control = Control::default();
    let expression = br#"abs(label_replace(label_join(timestamp(counter_total),"source","/","job","instance"),"__name__","clock","job","worker"))"#;
    for delayed in [false, true] {
        let query = engine
            .compile(
                expression,
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let provider = FixtureProvider::new(4, 1, 2);
        let mut sink = Sink::default();
        let report =
            query.execute_reported(&provider, range(1500, 3500, 1000), &control, &mut sink);
        report.result.unwrap();
        let expected = [1500, 2500, 3500]
            .into_iter()
            .flat_map(|time| [0, 1].map(|id| (id, time, ((time / 1000) as f64).to_bits())));
        assert!(sink.points.into_iter().eq(expected));
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            6
        );
        provider.assert_closed();
        report.observations.assert_memory_released();
    }
}

#[test]
fn nested_histogram_notes_use_the_metric_name_at_each_label_call() {
    use crate::histogram::{FloatHistogram, Span};

    fn nan_histogram(index: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: 5.0,
                zero_count: 1.0,
                sum: f64::NAN,
                positive_spans: Some(
                    vec![Span {
                        offset: 1,
                        length: 1,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![2.0].into()),
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let expression = br#"histogram_quantile(.5,label_replace(histogram_quantile(.5,label_replace(counter_total,"__name__","inside","job","worker")),"__name__","outside","job","worker"))"#;
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [false, true] {
        let query = engine
            .compile(
                expression,
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = nan_histogram;
        let (answer, _) = collect(&query, &provider, range(2000, 4000, 1000));
        assert!(answer.series.is_empty());
        assert_eq!(answer.annotations.len(), 2);
        for (kind, metric, position) in [
            (
                AnnotationKind::NativeHistogramQuantileNaNSkew,
                "\"inside\"",
                "(1:59)",
            ),
            (AnnotationKind::BadBucketLabel, "\"outside\"", "(1:23)"),
        ] {
            let note = answer
                .annotations
                .iter()
                .find(|note| note.kind == kind)
                .unwrap();
            let message = std::str::from_utf8(note.message).unwrap();
            assert_eq!(message.contains(metric), delayed, "{message}");
            assert!(message.ends_with(position), "{message}");
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn unary_window_maps_preserve_zero_bits_and_negate_native_histograms() {
    fn sample(index: usize) -> Sample {
        let value = if index == 0 {
            SampleValue::Float(0.0)
        } else {
            SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 2.,
                zero_count: 2.,
                sum: 9.,
                ..Default::default()
            })
        };
        Sample {
            value,
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    for delayed in [false, true] {
        let query = Engine::default()
            .compile(
                b"-(+last_over_time(counter_total[1s]))",
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(2, 1, 1);
        provider.series[0].source.sample = sample;
        let (answer, _) = collect(&query, &provider, range(1000, 2000, 1000));
        let [row] = &answer.series[..] else {
            panic!("expected one series")
        };
        assert!(row.labels.0.iter().all(|l| &l.name[..] != b"__name__"));
        let [float, histogram] = &row.points[..] else {
            panic!("expected both window results")
        };
        assert!(matches!(float.value, OwnedValue::Float(v) if v.to_bits() == (-0.0_f64).to_bits()));
        let OwnedValue::Histogram(value) = &histogram.value else {
            panic!("expected histogram")
        };
        assert_eq!((value.as_ref().count, value.as_ref().sum), (-2., -9.));
        assert!(answer.annotations.is_empty());
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
    }
}

#[test]
fn moving_scalar_left_trim_keeps_the_winning_input_kind_at_each_tick() {
    fn alternating(index: usize) -> Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        if index % 2 == 1 {
            sample.value = SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 4.,
                sum: 4.,
                zero_count: 4.,
                ..Default::default()
            });
        }
        sample
    }

    let engine = Engine::default();
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..ParserOptions::default()
        },
        ..EngineOptions::default()
    };
    for (expression, members, expected) in [
        (
            "2 >/ last_over_time(counter_total[1s])",
            1,
            &[false, true][..],
        ),
        ("2 >/ counter_total", 1, &[false, true][..]),
        ("2 >/ max_over_time(counter_total[1s])", 2, &[false][..]),
        (
            "2 >/ (last_over_time(counter_total[1s]) >/ 2)",
            2,
            &[true][..],
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options, &Control::default())
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, members);
        for series in &mut provider.series {
            series.source.sample = alternating;
        }
        let (answer, _) = collect(&query, &provider, range(1000, 4000, 1000));
        assert!(answer.series.is_empty(), "{expression}");
        let mut kinds: Vec<_> = answer
            .annotations
            .iter()
            .filter_map(|note| {
                let span = note.span?;
                match note.kind {
                    AnnotationKind::IncompatibleBinaryTypes {
                        left_histogram: false,
                        operator: TokenKind::TRIM_LOWER,
                        right_histogram,
                    } if span.start == 0 && span.end == expression.len() => Some(right_histogram),
                    _ => None,
                }
            })
            .collect();
        kinds.sort_unstable();
        assert_eq!(kinds, expected, "{expression}");
        drop((answer, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn nested_scalar_maps_keep_the_diagnostic_from_each_productive_input_type() {
    fn histogram(index: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 4.,
                sum: 4.,
                zero_count: 4.,
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let engine = Engine::default();
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..ParserOptions::default()
        },
        ..EngineOptions::default()
    };
    for (expression, request) in [
        (
            "(counter_total + 1) </ 4",
            QueryRequest::Instant { time_ms: 3000 },
        ),
        (
            "(last_over_time(counter_total[2s] @ 3) + 1) </ 4",
            range(4000, 8000, 1000),
        ),
    ] {
        let q = engine
            .compile(expression.as_bytes(), options, &Control::default())
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        provider.series[0].source.sample = histogram;
        let (answer, _) = collect(&q, &provider, request);
        assert!(answer.series.is_empty());
        let mut notes: Vec<_> = answer
            .annotations
            .iter()
            .map(|note| {
                let span = note.span.unwrap();
                (span.start, span.end, note.kind)
            })
            .collect();
        notes.sort_by_key(|note| note.0);
        assert_eq!(
            notes,
            [
                (
                    0,
                    expression.len(),
                    AnnotationKind::IncompatibleBinaryTypes {
                        left_histogram: false,
                        operator: TokenKind::TRIM_UPPER,
                        right_histogram: false,
                    }
                ),
                (
                    1,
                    expression.rfind(')').unwrap(),
                    AnnotationKind::IncompatibleBinaryTypes {
                        left_histogram: true,
                        operator: TokenKind::ADD,
                        right_histogram: false,
                    }
                ),
            ]
        );
        drop((answer, q));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn scalar_parameters_match_literals_on_selector_and_window_clocks() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, literal) in [
        (
            "round(quantile_over_time((1 + 1) / 4, counter_total[2s]), 4 / 2) * (1 < bool 2)",
            "round(quantile_over_time(0.5, counter_total[2s]), 2) * 1",
        ),
        (
            "predict_linear(counter_total[2s], 1m)",
            "predict_linear(counter_total[2s], 60)",
        ),
        ("counter_total / (2 * 1s)", "counter_total / 2"),
    ] {
        for request in [
            QueryRequest::Instant { time_ms: 3000 },
            range(2000, 4000, 1000),
        ] {
            let run = |source: &str| {
                let query = engine
                    .compile(source.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let provider = FixtureProvider::new(4, 1, 1);
                let (answer, cost) = collect(&query, &provider, request);
                assert!(answer.annotations.is_empty());
                assert_eq!(answer.series.len(), 1);
                (
                    floats(&answer.series[0]),
                    cost.statistics.samples.total_queryable_samples,
                    cost.samples_fetched,
                )
            };
            let expected = run(literal);
            assert!(!expected.0.is_empty());
            assert_eq!(run(expression), expected, "{expression}");
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn source_free_scalar_operands_use_the_owning_request_tick() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        "counter_total - time()",
        "counter_total @ 3 + time()",
        "time() - counter_total @ 3",
        "clamp_min(counter_total, time())",
        "round(counter_total @ 3, time() - 3)",
        "predict_linear(counter_total[2s], time())",
        "predict_linear(counter_total[2s] @ 3, time())",
        "quantile_over_time(time() / 10, counter_total[2s])",
        "quantile_over_time(time() / 10, counter_total[2s] @ 3)",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let request = range(2000, 4000, 1000);
        let (actual, observed) = collect(&query, &FixtureProvider::new(5, 1, 1), request);
        reference::check(&query, None, &actual, &observed);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn parent_maps_consume_the_value_emitted_by_the_computed_range() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, histogram, expected) in [
        (
            "-sum_over_time(counter_total[2s:1s])",
            false,
            [-3., -5., -7.],
        ),
        (
            "histogram_count(last_over_time(counter_total[2s:1s]))",
            true,
            [4., 4., 4.],
        ),
        (
            "histogram_count(last_over_time(counter_total[2s:1s] @ 3))",
            true,
            [4., 4., 4.],
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        if histogram {
            provider.series[0].source.sample = zero_histogram;
        }
        let (answer, cost) = collect(&query, &provider, range(2000, 4000, 1000));
        let points: Vec<_> = (2..=4)
            .zip(expected)
            .map(|(s, v): (i64, f64)| (s * 1000, v.to_bits()))
            .collect();
        assert_eq!(answer.series.len(), 1);
        assert_eq!(floats(&answer.series[0]), points, "{expression}");
        assert!(
            answer.series[0]
                .labels
                .0
                .iter()
                .all(|label| &*label.name != b"__name__")
        );
        assert!(answer.annotations.is_empty());
        drop((answer, query));
        cost.assert_memory_released();
    }
}

#[test]
fn scalar_vector_time_adds_the_request_seconds() {
    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"counter_total + scalar(vector(time()))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(4, 1, 1);
    let (answer, _) = collect(&query, &provider, range(2000, 4000, 1000));
    // The counter equals elapsed seconds. time() contributes those seconds again.
    assert_eq!(answer.series.len(), 1);
    assert_eq!(
        floats(&answer.series[0]),
        vec![
            (2000, 4.0_f64.to_bits()),
            (3000, 6.0_f64.to_bits()),
            (4000, 8.0_f64.to_bits()),
        ]
    );
}

#[test]
fn scalar_trim_error_follows_its_argument_position() {
    let control = Control::default();
    for (expression, members, body_error) in [
        ("counter_total + (1 >/ time())", 1, true),
        ("(1 >/ time()) + counter_total", 1, false),
        ("counter_total + (1 >/ time())", 0, false),
    ] {
        let query = Engine::default()
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, members);
        if let Some(series) = provider.series.first_mut() {
            series.source.fail_acquisition = Some(1);
            series.source.failure_message = Some(b"body");
        }
        let report = query.collect_reported(&provider, range(2000, 4000, 1000), &control);
        if body_error {
            assert!(
                matches!(&report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message))))
                    if &**message == b"body"),
                "{expression}: {:?}",
                report.result
            );
        } else {
            // Prometheus scalarBinop rejects trim on scalars even when the vector is empty.
            assert!(
                matches!(&report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
                    if &**message == br#"operator ">/" not allowed for Scalar operations"#),
                "{expression}: {:?}",
                report.result
            );
            assert_eq!(report.observations.samples_fetched, 0);
        }
        provider.assert_closed();
    }
}

#[test]
fn literal_map_parameters_apply_after_the_window_is_evaluated() {
    let control = Control::default();
    for (expression, expected) in [
        (
            "clamp_max(round(sum_over_time(counter_total[2s]), (2s)), 5)",
            &[4., 5., 5., 5.][..],
        ),
        ("clamp(sum_over_time(counter_total[2s]), 4, 3)", &[][..]),
    ] {
        let query = Engine::default()
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(5, 1, 1);
        let (answer, stats) = collect(&query, &provider, range(2000, 5000, 1000));
        let actual: Vec<_> = answer.series.iter().flat_map(floats).collect();
        let points: Vec<_> = (2_i64..)
            .zip(expected.iter().copied())
            .map(|(s, value): (_, f64)| (s * 1000, value.to_bits()))
            .collect();
        assert_eq!(actual, points);
        assert!(answer.annotations.is_empty());
        let samples = stats.statistics.samples;
        assert_eq!(
            (samples.samples_read, samples.total_queryable_samples),
            (5, 8)
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        stats.assert_memory_released();
    }
}

#[test]
fn general_map_dynamic_scalar_children_and_native_parameters() {
    let control = Control::default();
    let engine = Engine::default();
    for fixed in [false, true] {
        let modifier = if fixed { " @ 1" } else { "" };
        let expression = format!("sum by(job)(counter_total{modifier}) + time()");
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
        let expected: [f64; 3] = if fixed {
            [4.0, 5.0, 6.0]
        } else {
            [3.0, 6.0, 9.0]
        };
        let times = if fixed {
            [2000, 3000, 4000]
        } else {
            [1000, 2000, 3000]
        };
        assert_eq!(
            floats(&answer.series[0]),
            times
                .into_iter()
                .zip(expected)
                .map(|(time, value)| (time, value.to_bits()))
                .collect::<Vec<_>>(),
            "{expression}"
        );
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        observations.assert_memory_released();
        provider.assert_closed();
    }

    let query = engine
        .compile(
            b"histogram_quantile(time() - 1.5, sum(counter_total))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(2, 1, 1);
    provider.series[0].source.sample = native_counter;
    let (answer, _, output) = collect_with_account(&query, &provider, range(1000, 2000, 1000));
    assert_eq!(answer.series.len(), 1);
    let values = floats(&answer.series[0]);
    assert_eq!(values.len(), 2);
    assert_eq!(values[0], (1000, f64::NEG_INFINITY.to_bits()));
    assert_eq!(values[1], (2000, 0.0f64.to_bits()));
    assert!(!answer.annotations.is_empty());
    drop(answer);
    output.snapshot().assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn general_map_repeats_lookback_value_at_range_end() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(b"abs(counter_total)", EngineOptions::default(), &control)
        .unwrap();
    let provider = FixtureProvider::new(3, 17, 2);
    let (answer, observations) = collect(&query, &provider, range(2000, 3500, 500));
    assert_eq!(answer.series.len(), 2);
    for series in &answer.series {
        assert_eq!(
            floats(series),
            [
                (2000, 2f64.to_bits()),
                (2500, 2f64.to_bits()),
                (3000, 3f64.to_bits()),
                (3500, 3f64.to_bits()),
            ]
        );
    }
    observations.assert_memory_released();
    provider.assert_closed();
}

#[test]
fn general_map_labels_sort_and_scalar_vector_conversions() {
    let control = Control::default();
    let engine = Engine::default();

    let query = engine
        .compile(
            br#"label_replace(sum by(job)(counter_total),"__name__","$1","job","(.*)")"#,
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 2);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 2f64.to_bits())]);
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .any(|label| &*label.name == b"__name__" && &*label.value == b"worker")
    );
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            br#"label_replace(counter_total,"__name__","$1","job","(.*)")"#,
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 1);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 1f64.to_bits())]);
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .any(|label| &*label.name == b"__name__" && &*label.value == b"worker")
    );
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            br#"ceil({job="worker"})"#,
            EngineOptions {
                lookback_ms: 1000,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[1].labels = provider.series[0].labels.clone();
    provider.series[0].source.sample = |_| Sample {
        time_ms: 1000,
        start_time_ms: 0,
        value: SampleValue::Float(1.0),
    };
    provider.series[1].source.sample = |_| Sample {
        time_ms: 4000,
        start_time_ms: 0,
        value: SampleValue::Float(1.0),
    };
    let (answer, observations) = collect(&query, &provider, range(1000, 4000, 1000));
    let times: Vec<_> = answer
        .series
        .iter()
        .flat_map(|series| series.points.iter().map(|point| point.time_ms))
        .collect();
    assert_eq!(times, [1000, 4000]);
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    for (function, descending) in [("sort", false), ("sort_desc", true)] {
        let expression = format!("{function}(sum by(instance)(counter_total))");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 2);
        provider.series[1].source.sample = two_counter;
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
        let expected: &[(usize, f64)] = if descending {
            &[(1, 2.0), (0, 1.0)]
        } else {
            &[(0, 1.0), (1, 2.0)]
        };
        let actual: Vec<_> = answer
            .series
            .iter()
            .map(|series| {
                let instance = series
                    .labels
                    .0
                    .iter()
                    .find(|label| &*label.name == b"instance")
                    .and_then(|label| std::str::from_utf8(&label.value).ok())
                    .and_then(|value| value.parse::<usize>().ok())
                    .expect("instance ordinal");
                let OwnedValue::Float(value) = series.points[0].value else {
                    panic!("float sort")
                };
                (instance, value)
            })
            .collect();
        assert_eq!(actual, expected, "{expression}");
        drop(answer);
        drop(query);
        observations.assert_memory_released();
        provider.assert_closed();
    }

    let query = engine
        .compile(
            b"sort(sum by(instance)(counter_total))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 2);
    let (answer, _, output) = collect_with_account(&query, &provider, range(1000, 2000, 1000));
    assert!(
        answer
            .annotations
            .iter()
            .any(|annotation| annotation.kind == AnnotationKind::SortInRangeQuery)
    );
    drop(answer);
    drop(query);
    output.snapshot().assert_memory_released();
    provider.assert_closed();

    for (expression, expected) in [
        ("scalar(sum(counter_total))", 2.0_f64.to_bits()),
        (
            "scalar(sum by(instance)(counter_total))",
            f64::from_bits(0x7ff8_0000_0000_0001).to_bits(),
        ),
        (
            "scalar(sum(nonexistent))",
            f64::from_bits(0x7ff8_0000_0000_0001).to_bits(),
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(1, 1, 2);
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
        let Some((time, value)) = answer.scalar else {
            panic!("missing scalar result")
        };
        assert_eq!(time, 1000, "{expression}");
        assert_eq!(value.to_bits(), expected, "{expression}");
        drop(answer);
        drop(query);
        observations.assert_memory_released();
        provider.assert_closed();
    }

    let query = engine
        .compile(
            b"scalar(sum(counter_total))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 2);
    let (answer, observations) = collect(&query, &provider, range(1000, 2000, 1000));
    assert_eq!(
        floats(&answer.series[0]),
        [(1000, 2f64.to_bits()), (2000, 2f64.to_bits())]
    );
    assert!(answer.series[0].labels.0.is_empty());
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            b"vector(scalar(sum(counter_total)))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 2);
    let (answer, _, output) =
        collect_with_account(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 2f64.to_bits())]);
    assert!(answer.series[0].labels.0.is_empty());
    drop(answer);
    output.snapshot().assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}
