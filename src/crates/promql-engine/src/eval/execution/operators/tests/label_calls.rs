// SPDX-License-Identifier: GPL-3.0-or-later
//! label_replace(), label_join() and the names and labels that later parts see.
use super::*;

#[test]
fn label_calls_see_the_range_result_before_delayed_name_removal() {
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [false, true] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..EngineOptions::default()
        };
        for selector in [r#"{job="worker"}[2s]"#, r#"{job="worker"}[2s] @ 3"#] {
            let expression =
                format!(r#"label_replace(rate({selector}), "source", "$1", "__name__", "(.+)")"#);
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            let mut provider = FixtureProvider::new(4, 1, 2);
            for (member, name) in provider.series.iter_mut().zip([b"a_total", b"b_total"]) {
                member.labels[0].1 = name.to_vec();
                member.labels[1].1 = b"same".to_vec();
            }
            let request = range(2000, 4000, 1000);
            if delayed {
                let (answer, cost) = collect(&query, &provider, request);
                assert!(answer.annotations.is_empty());
                assert_eq!(answer.series.len(), 2);
                for (series, name) in answer.series.iter().zip([b"a_total", b"b_total"]) {
                    let labels = &series.labels.0;
                    assert!(labels.iter().all(|l| &l.name[..] != b"__name__"));
                    assert!(
                        labels
                            .iter()
                            .any(|l| &l.name[..] == b"source" && &l.value[..] == name)
                    );
                    assert_eq!(
                        floats(series),
                        [2000, 3000, 4000].map(|t| (t, 1.0_f64.to_bits()))
                    );
                }
                let samples = cost.statistics.samples;
                let read = if selector.ends_with("@ 3") { 4 } else { 8 };
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    (12, read)
                );
                drop(answer);
                cost.assert_memory_released();
            } else {
                assert_overlapping_window_rows(&query, &provider, request, 0);
            }
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                2
            );
            provider.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn labels_with_the_same_delimited_hash_keep_their_distinct_rows() {
    let mut p = FixtureProvider::new(12, 1, 2);
    for metric in &mut p.series {
        metric.labels.truncate(1);
    }
    p.series[0]
        .labels
        .push((b"a".to_vec(), b"x\xffb\xffy".to_vec()));
    p.series[1].labels.extend([
        (b"a".to_vec(), b"x".to_vec()),
        (b"b".to_vec(), b"y".to_vec()),
    ]);
    let q = Engine::default()
        .compile(
            b"abs(rate(counter_total[4s]))",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let request = range(4000, 9000, 1000);
    let (answer, cost) = collect(&q, &p, request);
    assert_eq!(answer.series.len(), 2);
    assert!(answer.annotations.is_empty());
    // Range matrices sort by labels. For label a, the shorter prefix value sorts first.
    let keys: [&[(&[u8], &[u8])]; 2] = [&[(b"a", b"x"), (b"b", b"y")], &[(b"a", b"x\xffb\xffy")]];
    for (row, key) in answer.series.iter().zip(keys) {
        let labels: Vec<_> = row
            .labels
            .0
            .iter()
            .map(|label| (&label.name[..], &label.value[..]))
            .collect();
        assert_eq!(labels.as_slice(), key);
        assert_eq!(
            floats(row),
            [4000, 5000, 6000, 7000, 8000, 9000].map(|t| (t, 1f64.to_bits()))
        );
    }
    let samples = cost.statistics.samples;
    assert_eq!(
        (samples.total_queryable_samples, samples.samples_read),
        (48, 18)
    );
    drop(answer);
    cost.assert_memory_released();
    p.series[1].labels = p.series[0].labels.clone();
    assert_overlapping_window_rows(&q, &p, request, 0);
}

#[test]
fn projected_labels_are_reused_only_for_an_interning_sink_and_a_delivered_id() {
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(
            b"avg_over_time(counter_total[1s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    for retain_labels in [false, true] {
        let mut provider = FixtureProvider::new(3, 1, 3);
        // The middle ordinal first appears at 2s. ID 2 cannot prove ID 1 was sent.
        provider.series[1].source.count = 2;
        provider.series[1].source.sample = |i| crate::testing::test_storage::counter(i + 1);
        let mut sink = Transaction {
            retain_labels,
            label_events: Some(Vec::new()),
            ..Default::default()
        };
        let report =
            query.execute_reported(&provider, range(1000, 3000, 1000), &control, &mut sink);
        report.result.unwrap();
        provider.assert_closed();
        // Average removes the metric name and keeps instance and job.
        let repeat = if retain_labels { 0 } else { 2 };
        assert_eq!(
            sink.label_events.unwrap(),
            [
                (0, 2),
                (2, 2),
                (0, repeat),
                (1, 2),
                (2, 2),
                (0, repeat),
                (1, repeat),
                (2, repeat),
            ]
        );
        assert_eq!((sink.commits, sink.aborts), (1, 0));
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn publication_group_keys_preserve_the_name_mode_and_point_overlap() {
    // Grouping by a name whose removal is delayed gives distinct groups with identical output labels
    // (engine.go:1645-1667). Cleanup then merges disjoint series or rejects their overlap (4316-4328, 4345-4396).
    // Without the delay the map's own output is merged or rejected, with the same answer.
    let control = Control::default();
    let engine = Engine::default();
    for operator in ["count", "group"] {
        for (operand, mapped) in [("", false), ("+0", true)] {
            for delayed in [false, true] {
                let expression =
                    format!("{operator} by(__name__,job)({{__name__=~\"a|b\"}}{operand})");
                let options = EngineOptions {
                    delayed_name_removal: delayed,
                    lookback_ms: 1000,
                    ..EngineOptions::default()
                };
                let query = engine
                    .compile(expression.as_bytes(), options, &control)
                    .unwrap();
                for disjoint in [false, true] {
                    let mut provider = FixtureProvider::new(1, 1, 2);
                    for (series, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
                        series.labels = vec![
                            (b"__name__".to_vec(), name.to_vec()),
                            (b"job".to_vec(), b"worker".to_vec()),
                        ];
                    }
                    if disjoint {
                        provider.series[1].source.sample = |_| Sample {
                            time_ms: 4000,
                            start_time_ms: 0,
                            value: SampleValue::Float(1.0),
                        };
                    }
                    let request = if disjoint {
                        range(1000, 4000, 1000)
                    } else {
                        QueryRequest::Instant { time_ms: 1000 }
                    };
                    let report = query.collect_reported(&provider, request, &control);
                    if mapped && !disjoint {
                        assert!(matches!(
                            report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                                "vector cannot contain metrics with the same labelset"
                            )))
                        ));
                    } else {
                        let result = report.result.unwrap();
                        let labels: Vec<Vec<_>> = result
                            .series
                            .iter()
                            .map(|series| {
                                let labels = series.labels.0.iter();
                                labels.map(|label| (&*label.name, &*label.value)).collect()
                            })
                            .collect();
                        let job = (&b"job"[..], &b"worker"[..]);
                        let named = |name| vec![(&b"__name__"[..], name), job];
                        assert_eq!(
                            labels,
                            if mapped {
                                vec![vec![job]]
                            } else {
                                vec![named(&b"a"[..]), named(&b"b"[..])]
                            },
                            "{expression}, {delayed}, {disjoint}"
                        );
                        let points: Vec<_> = result.series.iter().flat_map(floats).collect();
                        assert_eq!(
                            points,
                            [
                                (1000, 1f64.to_bits()),
                                (if disjoint { 4000 } else { 1000 }, 1f64.to_bits())
                            ]
                        );
                        assert_eq!(
                            report
                                .observations
                                .statistics
                                .samples
                                .total_queryable_samples,
                            2
                        );
                    }
                    provider.assert_closed();
                }
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn direct_label_merges_and_negation_join_disjoint_points_and_finish_the_child_on_overlap() {
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [false, true] {
        for (expr, sign) in [
            (
                r#"label_replace({job="worker"}, "__name__", "merged", "", "")"#,
                1.0_f64,
            ),
            (r#"label_join({job="worker"}, "__name__", "", "job")"#, 1.0),
            (
                r#"abs(label_replace({job="worker"}, "__name__", "merged", "", ""))"#,
                1.0,
            ),
            (r#"-{job="worker"}"#, -1.0),
        ] {
            let query = engine
                .compile(
                    expr.as_bytes(),
                    EngineOptions {
                        delayed_name_removal: delayed,
                        lookback_ms: 500,
                        ..Default::default()
                    },
                    &control,
                )
                .unwrap();
            let members = |count| {
                let mut provider = binary_provider(count, 1, &[b"a", b"b"]);
                for member in &mut provider.series {
                    member.labels[1].1 = b"shared".to_vec();
                    member.source.sample = doubled_counter;
                }
                provider
            };
            let mut disjoint = members(1);
            disjoint.series[1].source.sample = |i| doubled_counter(i + 1);
            let (answer, obs) = collect(&query, &disjoint, range(1000, 2000, 1000));
            let [series] = &answer.series[..] else {
                panic!("both inputs have the same output labels")
            };
            assert_eq!(
                floats(series),
                [
                    (1000, (sign * 2.0).to_bits()),
                    (2000, (sign * 4.0).to_bits())
                ]
            );
            assert_eq!(obs.statistics.samples.total_queryable_samples, 2);
            drop(answer);
            for fault in [false, true] {
                let mut overlap = members(3);
                if fault {
                    overlap.series[1].source.fail_position = Some(2);
                }
                let mut sink = Transaction::default();
                let report =
                    query.execute_reported(&overlap, range(1000, 3000, 1000), &control, &mut sink);
                if fault {
                    assert!(
                        matches!(report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(ref error)))) if &error[..] == b"injected page failure"),
                        "{expr}: {:?}",
                        report.result
                    );
                } else {
                    assert!(
                        matches!(
                            report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                                "vector cannot contain metrics with the same labelset"
                            )))
                        ),
                        "{expr}: {:?}",
                        report.result
                    );
                }
                assert_eq!((sink.commits, sink.aborts), (0, 1));
                overlap.assert_closed();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn series_with_equal_output_labels_at_different_steps_form_one_series() {
    // engine.go:1597-1610 keys rangeEval output by labels: a later step appends to the
    // series, the same step fails. Delayed cleanup merges each value lane (4345-4398).
    // Expected values: Prometheus v0.315.0 through the conformance oracle.
    fn alternate_a(index: usize) -> Sample {
        let value = if index % 2 == 0 {
            index as f64 + 1.0
        } else {
            f64::from_bits(STALE_NAN_BITS)
        };
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    fn alternate_b(index: usize) -> Sample {
        let value = if index % 2 == 0 {
            -(index as f64 + 3.0)
        } else {
            f64::from_bits(STALE_NAN_BITS)
        };
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    fn every_a(index: usize) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(index as f64 + 1.0),
        }
    }
    fn every_b_histogram(index: usize) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                zero_threshold: 0.001,
                zero_count: 1.0,
                count: 1.0,
                sum: -(index as f64 + 2.0),
                ..Default::default()
            }),
        }
    }
    let provider = |page, a: fn(usize) -> Sample, b: fn(usize) -> Sample, b_count| {
        let mut provider = FixtureProvider::new(7, page, 2);
        for (member, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
            member.labels = vec![
                (b"__name__".to_vec(), name.to_vec()),
                (b"instance".to_vec(), b"one".to_vec()),
                (b"job".to_vec(), b"j".to_vec()),
            ];
        }
        provider.series[0].source.sample = a;
        provider.series[1].source.sample = b;
        provider.series[1].source.count = b_count;
        provider
    };
    let abs = [1.0_f64, 3.0, 3.0, 5.0, 5.0, 7.0, 7.0];
    let scaled = [1.0_f64, -3.0, 3.0, -5.0, 5.0, -7.0, 7.0];
    let negated = [3.0_f64, -3.0, 5.0, -5.0, 7.0, -7.0];
    let selector = r#"{__name__=~"a|b"}"#;
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let options = EngineOptions {
                delayed_name_removal: delayed,
                lookback_ms: 300_000,
                ..Default::default()
            };
            for (expression, request, first, values) in [
                (
                    format!("abs({selector})"),
                    range(0, 6000, 1000),
                    0,
                    &abs[..],
                ),
                (
                    format!("{selector}*1"),
                    range(0, 6000, 1000),
                    0,
                    &scaled[..],
                ),
                (
                    format!("{selector}>bool 0"),
                    range(0, 6000, 1000),
                    0,
                    &[1.0_f64, 0.0, 1.0, 0.0, 1.0, 0.0, 1.0][..],
                ),
                (
                    format!("topk(1,abs({selector}))"),
                    range(0, 6000, 1000),
                    0,
                    &abs[..],
                ),
                (
                    format!("sort(abs({selector}))"),
                    range(0, 6000, 1000),
                    0,
                    &abs[..],
                ),
                (
                    format!("(abs({selector}))[6s:1s]"),
                    QueryRequest::Instant { time_ms: 6000 },
                    1000,
                    &abs[1..],
                ),
                (
                    format!("(-{selector})[6s:1s]"),
                    QueryRequest::Instant { time_ms: 6000 },
                    1000,
                    &negated[..],
                ),
            ] {
                if delayed && first != 0 {
                    // Only the default profile's bare subquery was checked against the oracle.
                    continue;
                }
                let query = engine
                    .compile(expression.as_bytes(), options, &control)
                    .unwrap();
                let members = provider(page, alternate_a, alternate_b, 6);
                let (answer, observations, account) =
                    collect_with_account(&query, &members, request);
                let [series] = &answer.series[..] else {
                    panic!(
                        "{expression}/{page}/{delayed}: one series, got {}",
                        answer.series.len()
                    )
                };
                assert_eq!(
                    series
                        .labels
                        .0
                        .iter()
                        .map(|l| (&*l.name, &*l.value))
                        .collect::<Vec<_>>(),
                    [(&b"instance"[..], &b"one"[..]), (b"job", b"j")],
                    "{expression}"
                );
                let expected: Vec<_> = (first..)
                    .step_by(1000)
                    .zip(values)
                    .map(|(time, value)| (time, value.to_bits()))
                    .collect();
                assert_eq!(floats(series), expected, "{expression}/{page}/{delayed}");
                assert_eq!(
                    observations.statistics.samples.total_queryable_samples,
                    values.len() as u64,
                    "{expression}/{page}/{delayed}"
                );
                drop(answer);
                account.snapshot().assert_memory_released();
                members.assert_closed();
            }
            // The same labels at one step are an error, as in Go.
            let query = engine
                .compile(format!("abs({selector})").as_bytes(), options, &control)
                .unwrap();
            let members = provider(page, every_a, alternate_b, 6);
            let report = query.collect_reported(&members, range(0, 6000, 1000), &control);
            assert!(
                matches!(
                    report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                        "vector cannot contain metrics with the same labelset"
                    )))
                ),
                "{page}/{delayed}: {:?}",
                report.result
            );
            members.assert_closed();
        }
        // Delayed cleanup keeps a float and a histogram of one step in their own lanes.
        let query = engine
            .compile(
                format!("{selector}*1").as_bytes(),
                EngineOptions {
                    delayed_name_removal: true,
                    lookback_ms: 300_000,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let members = provider(page, every_a, every_b_histogram, 7);
        let (answer, _, account) = collect_with_account(&query, &members, range(0, 6000, 1000));
        let [series] = &answer.series[..] else {
            panic!(
                "page {page}: one series with two lanes, got {}",
                answer.series.len()
            )
        };
        let mut lanes: Vec<_> = series
            .points
            .iter()
            .map(|point| match point.value.as_ref() {
                SampleValueRef::Float(value) => (point.time_ms, 0, value.to_bits()),
                SampleValueRef::FloatHistogram(value) => (point.time_ms, 1, value.sum.to_bits()),
                SampleValueRef::IntegerHistogram(_) => panic!("float histogram output"),
            })
            .collect();
        lanes.sort_unstable();
        let expected: Vec<_> = (0..7)
            .flat_map(|step| {
                let time = step * 1000;
                [
                    (time, 0, (step as f64 + 1.0).to_bits()),
                    (time, 1, (-(step as f64) - 2.0).to_bits()),
                ]
            })
            .collect();
        assert_eq!(lanes, expected, "page {page}");
        drop(answer);
        account.snapshot().assert_memory_released();
        members.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn fused_maps_over_a_label_keeping_window_check_and_merge_like_their_own_steps() {
    // engine.go:2314 keeps the name for last_over_time, so the matrix check at 2512 finds no
    // equal labels. The maps above run in rangeEval (1597-1610): the same labels at one step
    // fail, at later steps they are one series. Each map checks its own output, so a filter
    // above cannot hide a duplicate, nor the matrix check of a name-dropping function (2512).
    // Delayed removal skips 2512 and merges at the end (4316-4398).
    // Expected values: Prometheus v0.315.0 through the conformance oracle.
    fn alternate_a(index: usize) -> Sample {
        let value = if index % 2 == 0 {
            index as f64 + 1.0
        } else {
            f64::from_bits(STALE_NAN_BITS)
        };
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    fn alternate_b(index: usize) -> Sample {
        let value = if index % 2 == 0 {
            -(index as f64 + 3.0)
        } else {
            f64::from_bits(STALE_NAN_BITS)
        };
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    fn every_a(index: usize) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(index as f64 + 1.0),
        }
    }
    fn small_a(index: usize) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(1.0),
        }
    }
    let provider = |page, a: fn(usize) -> Sample| {
        let mut provider = FixtureProvider::new(7, page, 2);
        for (member, name) in provider.series.iter_mut().zip([b"a", b"b"]) {
            member.labels = vec![
                (b"__name__".to_vec(), name.to_vec()),
                (b"instance".to_vec(), b"one".to_vec()),
                (b"job".to_vec(), b"j".to_vec()),
            ];
        }
        provider.series[0].source.sample = a;
        provider.series[1].source.sample = alternate_b;
        provider.series[1].source.count = 6;
        provider
    };
    let options = |delayed| EngineOptions {
        delayed_name_removal: delayed,
        lookback_ms: 300_000,
        ..Default::default()
    };
    let merged = [1.0_f64, 3.0, 3.0, 5.0, 5.0, 7.0, 7.0];
    let window = r#"abs(last_over_time({__name__=~"a|b"}[1s]))"#;
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        for (expression, delayed, request, first) in [
            (window.to_string(), false, range(0, 6000, 1000), 0),
            (
                format!("({window})[6s:1s]"),
                false,
                QueryRequest::Instant { time_ms: 6000 },
                1,
            ),
            (
                format!("({window})[6s:1s]"),
                true,
                QueryRequest::Instant { time_ms: 6000 },
                1,
            ),
        ] {
            let query = engine
                .compile(expression.as_bytes(), options(delayed), &control)
                .unwrap();
            let members = provider(page, alternate_a);
            let (answer, observations, account) = collect_with_account(&query, &members, request);
            let [series] = &answer.series[..] else {
                panic!(
                    "{expression}/{page}/{delayed}: one series, got {}",
                    answer.series.len()
                )
            };
            assert_eq!(
                series
                    .labels
                    .0
                    .iter()
                    .map(|l| (&*l.name, &*l.value))
                    .collect::<Vec<_>>(),
                [(&b"instance"[..], &b"one"[..]), (b"job", b"j")],
                "{expression}/{page}/{delayed}"
            );
            let expected: Vec<_> = (first..7)
                .map(|step| (step as i64 * 1000, merged[step].to_bits()))
                .collect();
            assert_eq!(floats(series), expected, "{expression}/{page}/{delayed}");
            assert_eq!(
                observations.statistics.samples.total_queryable_samples,
                expected.len() as u64,
                "{expression}/{page}/{delayed}"
            );
            drop(answer);
            account.snapshot().assert_memory_released();
            members.assert_closed();
        }
        for (expression, delayed, a, error) in [
            // Both members at 1s, 3s and 5s.
            (
                window.to_string(),
                false,
                every_a as fn(usize) -> Sample,
                true,
            ),
            // abs(b) = 3 alone passes the filter: the duplicate of abs at 1s still fails.
            (format!("{window} > 2"), false, small_a, true),
            // Members at disjoint steps: one matrix with equal labels.
            (
                r#"max_over_time({__name__=~"a|b"}[1s]) > 100"#.to_string(),
                false,
                alternate_a,
                true,
            ),
            (
                r#"max_over_time({__name__=~"a|b"}[1s]) > 100"#.to_string(),
                true,
                alternate_a,
                false,
            ),
        ] {
            let query = engine
                .compile(expression.as_bytes(), options(delayed), &control)
                .unwrap();
            let members = provider(page, a);
            let report = query.collect_reported(&members, range(0, 6000, 1000), &control);
            if error {
                assert!(
                    matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                            "vector cannot contain metrics with the same labelset"
                        )))
                    ),
                    "{expression}/{page}/{delayed}: {:?}",
                    report.result
                );
            } else {
                let answer = report.result.as_ref().unwrap();
                assert!(answer.series.is_empty(), "{expression}/{page}/{delayed}");
            }
            drop(report.result);
            report.observations.assert_memory_released();
            members.assert_closed();
        }
        // Go reads the window's whole range (engine.go:1450-1480) before abs checks its steps
        // (1597-1601): a storage error after the duplicate's step wins.
        let mut rows: Vec<(
            String,
            bool,
            fn(usize) -> Sample,
            QueryRequest,
            bool,
            Result<&[(i64, f64)], &str>,
        )> = vec![
            (
                window.to_string(),
                false,
                every_a,
                range(0, 6000, 1000),
                true,
                Err("late fault"),
            ),
            (
                format!("({window})[6s:1s]"),
                false,
                every_a,
                QueryRequest::Instant { time_ms: 6000 },
                true,
                Err("late fault"),
            ),
        ];
        // A name-dropping function over a subquery window checks its whole matrix (2512) at any
        // steps, below a map, an aggregation or another subquery too.
        let subquery = r#"max_over_time({__name__=~"a|b"}[1s:1s])"#;
        rows.extend([
            (
                format!("{subquery} > 0"),
                false,
                alternate_a as fn(usize) -> Sample,
                range(0, 6000, 1000),
                true,
                Err("late fault"),
            ),
            (
                format!("{subquery} > 0"),
                false,
                alternate_a,
                range(0, 6000, 1000),
                false,
                Err("vector cannot contain metrics with the same labelset"),
            ),
            (
                format!("({subquery})[6s:1s]"),
                false,
                alternate_a,
                QueryRequest::Instant { time_ms: 6000 },
                false,
                Err("vector cannot contain metrics with the same labelset"),
            ),
            (
                format!("sum by (job) ({subquery})"),
                false,
                alternate_a,
                range(0, 6000, 1000),
                false,
                Err("vector cannot contain metrics with the same labelset"),
            ),
            (
                format!("({subquery})[6s:1s]"),
                true,
                alternate_a,
                QueryRequest::Instant { time_ms: 6000 },
                false,
                Ok(&[
                    (1000, -3.0),
                    (2000, 3.0),
                    (3000, -5.0),
                    (4000, 5.0),
                    (5000, -7.0),
                    (6000, 7.0),
                ][..]),
            ),
            (
                format!("{subquery} > 0"),
                true,
                alternate_a,
                range(0, 6000, 1000),
                false,
                Ok(&[(0, 1.0), (2000, 3.0), (4000, 5.0), (6000, 7.0)][..]),
            ),
        ]);
        for (expression, delayed, a, request, fault, expected) in rows {
            let query = engine
                .compile(expression.as_bytes(), options(delayed), &control)
                .unwrap();
            let mut members = provider(page, a);
            if fault {
                // The page that holds a's sample at 6s.
                members.series[0].source.fail_position = Some(6 / page);
                members.series[0].source.failure_message = Some(b"late fault");
            }
            let report = query.collect_reported(&members, request, &control);
            match (&report.result, expected) {
                (Ok(answer), Ok(points)) => {
                    let [series] = &answer.series[..] else {
                        panic!(
                            "{expression}/{page}: one series, got {}",
                            answer.series.len()
                        )
                    };
                    let expected: Vec<_> = points
                        .iter()
                        .map(|&(time, value): &(i64, f64)| (time, value.to_bits()))
                        .collect();
                    assert_eq!(floats(series), expected, "{expression}/{page}");
                }
                (
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Provider(error),
                    ))),
                    Err(message),
                ) if &error[..] == message.as_bytes() => {}
                (
                    Err(ExecutionError::Evaluation(EvaluationError::Invalid(error))),
                    Err(message),
                ) if *error == message => {}
                (result, _) => panic!("{expression}/{page}/{delayed}: {result:?}"),
            }
            // An answer holds its output, and a provider's message its bytes, until dropped;
            // the engine's final snapshot checks both.
            if report.result.is_err() {
                report.assert_retained_callback_error_memory();
            }
            drop(report);
            members.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn graph_roots_preserve_empty_selection_results_and_notes() {
    let control = Control::default();
    let engine = Engine::default();
    let instant = QueryRequest::Instant { time_ms: 2_000 };
    let window = range(2_000, 4_000, 1_000);
    for delayed in [false, true] {
        let mut options = EngineOptions {
            delayed_name_removal: delayed,
            ..EngineOptions::default()
        };
        options.parser.extended_range_selectors = true;
        for expression in [
            "missing",
            "timestamp(missing)",
            "missing smoothed",
            "last_over_time(missing[2s])",
            "changes(missing[2s] anchored)",
            "last_over_time(missing[2s] @ 2)",
            "quantile_over_time(.5,missing[2s])",
            "sum(missing)",
            "sum(abs(missing))",
            "topk(1,missing)",
            r#"count_values("v",missing)"#,
            "quantile(2,missing)",
            "abs(missing)",
            "sort(missing)",
            "sum(sort(missing))",
            "histogram_quantile(2,missing)",
            "missing + other_missing",
            "missing or other_missing",
            "sum_over_time((missing)[2s:1s])",
            "missing[2s]",
            "(missing)[2s:1s]",
        ] {
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            for request in [instant, window] {
                let moving = matches!(request, QueryRequest::Range { .. });
                if moving && expression.ends_with(']') {
                    continue; // Matrix-valued roots are instant queries.
                }
                let provider = FixtureProvider::new(0, 1, 0);
                let (answer, cost, account) = collect_with_account(&query, &provider, request);
                assert!(answer.series.is_empty(), "{expression}");
                let note = match expression {
                    "quantile(2,missing)" | "histogram_quantile(2,missing)" => {
                        Some(AnnotationKind::InvalidQuantile)
                    }
                    "sort(missing)" | "sum(sort(missing))" if moving => {
                        Some(AnnotationKind::SortInRangeQuery)
                    }
                    _ => None,
                };
                assert!(
                    answer.annotations.iter().map(|n| n.kind).eq(note),
                    "{expression}"
                );
                let stats = cost.statistics.samples;
                assert_eq!(
                    (stats.total_queryable_samples, stats.samples_read),
                    (0, 0),
                    "{expression}"
                );
                drop(answer);
                account.snapshot().assert_memory_released();
            }
        }
        // Absence produces one, and scalar(empty) produces Prometheus's quiet NaN.
        for (expression, value, scalar) in [
            ("absent(missing)", 1.0, false),
            ("absent(missing + other_missing)", 1.0, false),
            ("absent(missing and other_missing)", 1.0, false),
            ("absent(sum(missing))", 1.0, false),
            ("absent_over_time(missing[2s])", 1.0, false),
            (
                "scalar(missing)",
                f64::from_bits(0x7ff8_0000_0000_0001),
                true,
            ),
            (
                "vector(scalar(missing))",
                f64::from_bits(0x7ff8_0000_0000_0001),
                false,
            ),
            ("4", 4.0, true),
            ("vector(4)", 4.0, false),
        ] {
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            for request in [instant, window] {
                let provider = FixtureProvider::new(0, 1, 0);
                let (answer, cost, account) = collect_with_account(&query, &provider, request);
                if scalar && matches!(request, QueryRequest::Instant { .. }) {
                    let (time, result) = answer.scalar.expect("instant scalar");
                    assert_eq!(
                        (time, result.to_bits()),
                        (2_000, value.to_bits()),
                        "{expression}"
                    );
                } else {
                    assert_eq!(answer.series.len(), 1, "{expression}");
                    assert!(answer.series[0].labels.0.is_empty(), "{expression}");
                    let times: &[i64] = match request {
                        QueryRequest::Instant { .. } => &[2_000],
                        QueryRequest::Range { .. } => &[2_000, 3_000, 4_000],
                    };
                    assert!(
                        floats(&answer.series[0])
                            .into_iter()
                            .eq(times.iter().map(|t| (*t, value.to_bits()))),
                        "{expression}"
                    );
                }
                assert!(answer.annotations.is_empty(), "{expression}");
                let stats = cost.statistics.samples;
                assert_eq!(
                    (stats.total_queryable_samples, stats.samples_read),
                    (0, 0),
                    "{expression}"
                );
                drop(answer);
                account.snapshot().assert_memory_released();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn a_delayed_sum_uses_the_contributors_to_its_last_emitted_tick() {
    fn raw_for_delayed_sum(index: usize) -> Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = SampleValue::Float(if index == 2 {
            f64::from_bits(STALE_NAN_BITS)
        } else {
            10.0
        });
        sample
    }
    let engine = Engine::default();
    let control = Control::default();
    for rate_first in [false, true] {
        let raw = r#"counter_total{instance="0"}"#;
        let rate = r#"rate(counter_total{instance="1"}[2s])"#;
        let (left, right) = if rate_first { (rate, raw) } else { (raw, rate) };
        let expression = format!("sum by (__name__) ({left} or {right})");
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    delayed_name_removal: true,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        provider.filter_selectors = true;
        provider.series[0].source.sample = raw_for_delayed_sum;
        provider.series[1].source.sample = |index| Sample {
            value: SampleValue::Float(3.0 * (index + 1) as f64),
            ..crate::testing::test_storage::counter(index)
        };
        for (request, expected, drops_name) in [
            (QueryRequest::Instant { time_ms: 1000 }, vec![10.0], false),
            (range(1000, 2000, 1000), vec![10.0, 13.0], true),
            (range(1000, 3000, 1000), vec![10.0, 13.0, 3.0], true),
        ] {
            // At 1 s only the raw ten exists. At 2 s the two rate samples rise by three per
            // second. At 3 s the raw lane goes stale. Go assigns the final group's mark
            // from its last emitted tick (engine.go aggregation), including on earlier points.
            let (answer, _) = collect(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{expression}");
            assert_eq!(
                answer.series[0].labels.0.is_empty(),
                drops_name,
                "{expression}"
            );
            let values: Vec<_> = floats(&answer.series[0])
                .into_iter()
                .map(|(_, v)| f64::from_bits(v))
                .collect();
            assert_eq!(values, expected);
        }
    }
}

#[test]
fn a_sink_without_final_identity_receives_no_provisional_points_for_a_changing_name() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(4, 1, 2);
    provider.filter_selectors = true;
    for (expression, needs_identity) in [
        ("counter_total", false),
        // The two instance labels remain distinct. The match sets the name for
        // ordinal 0 on every tick; no future row can choose its representative.
        (
            r#"label_replace(abs(counter_total), "__name__", "new", "instance", "0")"#,
            false,
        ),
        (
            r#"sum by (__name__) (counter_total{instance="0"} or rate(counter_total{instance="1"}[2s]))"#,
            true,
        ),
    ] {
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    delayed_name_removal: true,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let mut sink = Transaction::default();
        let report =
            query.execute_reported(&provider, range(1000, 3000, 1000), &control, &mut sink);
        if needs_identity {
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Unsupported(
                    "output sink lacks final series identity support"
                )))
            ));
            assert_eq!((sink.points, sink.commits, sink.aborts), (0, 0, 1));
        } else {
            assert!(report.result.is_ok());
            assert_eq!((sink.points, sink.commits, sink.aborts), (6, 1, 0));
        }
    }
}

#[test]
fn filters_and_sets_inherit_the_completed_aggregate_name() {
    fn raw(i: usize) -> Sample {
        Sample {
            value: SampleValue::Float(10.0),
            ..crate::testing::test_storage::counter(i)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(2, 1, 2);
    provider.filter_selectors = true;
    provider.series[0].source.sample = raw;
    let group = r#"sum by (__name__) (counter_total{instance="0"} or rate(counter_total{instance="1"}[2s]))"#;
    let first = format!("(({group}) == 10)");
    for expr in [
        first.clone(),
        format!("sum by (__name__) ({first})"),
        format!("topk(1, {first})"),
        format!("({group}) and on() (vector(time()) < 2)"),
    ] {
        let q = engine
            .compile(
                expr.as_bytes(),
                EngineOptions {
                    delayed_name_removal: true,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let (answer, _) = collect(&q, &provider, range(1000, 2000, 1000));
        // Only the raw 10 survives the parent at 1s. The inner group gains a
        // marked rate at 2s, so Go drops its name for both points of that group.
        assert_eq!(answer.series.len(), 1, "{expr}");
        assert!(answer.series[0].labels.0.is_empty(), "{expr}");
        assert_eq!(
            floats(&answer.series[0]),
            [(1000, 10.0f64.to_bits())],
            "{expr}"
        );
    }
}

#[test]
fn a_label_merge_applies_its_new_representative_to_the_current_subquery_tick() {
    fn future(i: usize) -> Sample {
        Sample {
            value: SampleValue::Float(if i == 7 {
                17.0
            } else {
                f64::from_bits(STALE_NAN_BITS)
            }),
            ..crate::testing::test_storage::counter(i)
        }
    }
    fn stale(i: usize) -> Sample {
        Sample {
            value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            ..crate::testing::test_storage::counter(i)
        }
    }
    fn preceding(i: usize) -> Sample {
        let value = [3., 8., 2., 7., 5., 11., 13., f64::from_bits(STALE_NAN_BITS)][i];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(i)
        }
    }
    let control = Control::default();
    let matched = r#"(last_over_time((label_join(label_replace(label_replace(sum_over_time(m[1s]), "__name__", "", "env", "A"), "__type__", "gauge", "", ".*"), "env", "", "missing"))[1s:1s])) and on(__type__) label_replace(vector(1), "__type__", "gauge", "", ".*")"#;
    let engine = Engine::default();
    let options = EngineOptions {
        lookback_ms: 1000,
        ..EngineOptions::default()
    };
    let q = engine
        .compile(
            format!("sum(({matched}) or on() vector(-1))").as_bytes(),
            options,
            &control,
        )
        .unwrap();
    let delayed = engine
        .compile(
            matched.as_bytes(),
            EngineOptions {
                delayed_name_removal: true,
                start_timestamps: true,
                ..options
            },
            &control,
        )
        .unwrap();
    for live in [false, true] {
        let mut provider = FixtureProvider::new(8, 1, 2);
        for (row, env) in provider.series.iter_mut().zip([b"A", b"B"]) {
            row.labels = vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (b"env".to_vec(), env.to_vec()),
                (b"job".to_vec(), b"x".to_vec()),
            ];
        }
        provider.series[0].source.sample = if live { future } else { stale };
        provider.series[1].source.sample = preceding;
        let (answer, _) = collect(&q, &provider, range(1000, 8000, 1000));
        assert_eq!(answer.series.len(), 1);
        assert!(answer.series[0].labels.0.is_empty());
        // At 8s the first ordinal is known. Its successful empty-name write cleared
        // DropName, so last_over_time keeps __type__ and the parent match takes 17.
        let expected: f64 = if live { 17.0 } else { -1.0 };
        assert_eq!(
            floats(&answer.series[0]).last(),
            Some(&(8000, expected.to_bits()))
        );
        // With delayed removal, B still has its working metric name inside the
        // subquery. AND must keep both distinct left-hand keys until root cleanup.
        let (answer, _) = collect(&delayed, &provider, range(1000, 8000, 1000));
        assert_eq!(answer.series.len(), if live { 2 } else { 1 });
        for row in &answer.series {
            if row.labels.0.iter().any(|label| &*label.name == b"__type__") {
                assert!(live);
                assert_eq!(floats(row), [(8000, 17.0f64.to_bits())]);
            } else {
                assert_eq!(
                    floats(row),
                    (1..=7)
                        .zip([3.0f64, 8.0, 2.0, 7.0, 5.0, 11.0, 13.0])
                        .map(|(s, v)| (1000 * s, v.to_bits()))
                        .collect::<Vec<_>>()
                );
            }
        }
    }
}

#[test]
fn oversized_label_calls_preserve_the_other_members_dense_ordinals() {
    fn stale(i: usize) -> Sample {
        Sample {
            value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            ..crate::testing::test_storage::counter(i)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = binary_provider(1, 1, &[b"m", b"m", b"r", b"bucket", b"bucket", b"bucket"]);
    provider.filter_selectors = true;
    for (i, series) in provider.series.iter_mut().enumerate() {
        let bad = matches!(i, 0 | 3);
        series.labels.retain(|(label, _)| label == b"__name__");
        series.labels.push((
            b"job".to_vec(),
            if bad { b"a".to_vec() } else { b"z".to_vec() },
        ));
        if i >= 3 {
            series.labels.push((
                b"le".to_vec(),
                if i == 5 {
                    b"+Inf".to_vec()
                } else {
                    b"1".to_vec()
                },
            ));
        }
        if i != 2 {
            series.labels.push((
                b"part".to_vec(),
                if bad {
                    b"123456789".to_vec()
                } else {
                    b"s".to_vec()
                },
            ));
        }
    }
    for (source, outer, value) in [
        ("m", "sum by(job) ($)", 1.0f64),
        ("last_over_time(m[500ms])", "sum by(job) ($)", 1.0),
        ("m", "quantile by(job) (0.5, $)", 1.0),
        ("m", "$ + on(job) r", 2.0),
        // Both valid buckets have count one: rank 0.5 lands halfway to the first upper bound.
        ("bucket", "histogram_quantile(0.5, $)", 0.5),
    ] {
        let mut child = source.to_owned();
        // Nine bytes doubled 21 times exceed the pinned encoder's three-byte length.
        for _ in 0..21 {
            child = format!(r#"label_join({child}, "part", "", "part", "part")"#);
        }
        let query = outer.replace(
            '$',
            &format!(r#"label_replace({child}, "part", "", "", "")"#),
        );
        let query = engine
            .compile(query.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for live in [false, true] {
            for i in [0, 3] {
                provider.series[i].source.sample = if live {
                    crate::testing::test_storage::counter
                } else {
                    stale
                };
            }
            let account = EngineAccounting::default().query();
            let mut sink = Collector::new(&account);
            let report =
                query.execute_reported(&provider, range(1000, 1000, 1000), &control, &mut sink);
            if live {
                assert!(
                    matches!(report.result, Err(ExecutionError::Evaluation(ref error))
                    if crate::model::label_encoding::is_too_long(error)),
                    "{outer}: {:?}",
                    report.result
                );
            } else {
                report.result.unwrap();
                let answer = sink.take().unwrap();
                assert_eq!(answer.series.len(), 1, "{outer}");
                assert_eq!(
                    floats(&answer.series[0]),
                    [(1000, value.to_bits())],
                    "{outer}"
                );
            }
            provider.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn label_merge_checks_float_and_histogram_overlap_in_their_own_lanes() {
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [false, true] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..EngineOptions::default()
        };
        let query = engine
            .compile(
                br#"label_join({job="worker"}, "__name__", "", "job")"#,
                options,
                &control,
            )
            .unwrap();
        let mut provider = binary_provider(2, 1, &[b"a", b"b"]);
        for series in &mut provider.series {
            series.labels.retain(|(name, _)| name != b"instance");
        }
        provider.series[1].source.sample = zero_histogram;
        for (request, tick_count, expected_floats) in [
            (QueryRequest::Instant { time_ms: 1000 }, 1, 0),
            (range(1000, 2000, 1000), 2, 2),
        ] {
            // Prometheus merges each lane separately (engine.go:4375–4398).
            // A matrix keeps both. Converting the one-step matrix to a vector picks the histogram.
            let (answer, _) = collect(&query, &provider, request);
            let [series] = &*answer.series else {
                panic!("both inputs rewrite to the same key")
            };
            assert_eq!(
                series
                    .points
                    .iter()
                    .filter(|p| matches!(p.value, OwnedValue::Histogram(_)))
                    .count(),
                tick_count
            );
            assert_eq!(
                series
                    .points
                    .iter()
                    .filter(|p| matches!(p.value, OwnedValue::Float(_)))
                    .count(),
                expected_floats
            );
        }
    }
}

#[test]
fn subquery_over_label_merge_keeps_both_sample_kinds_at_one_time() {
    fn histogram_at_two_seconds(index: usize) -> Sample {
        if index == 1 {
            zero_histogram(index)
        } else {
            Sample {
                value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
                ..crate::testing::test_storage::counter(index)
            }
        }
    }

    let control = Control::default();
    let engine = Engine::default();
    let mut provider = binary_provider(3, 1, &[b"a", b"b"]);
    for (series, unit) in provider
        .series
        .iter_mut()
        .zip([b"other" as &[u8], b"bytes"])
    {
        series.labels.retain(|(name, _)| name != b"instance");
        series.labels.push((b"__unit__".to_vec(), unit.to_vec()));
        series.labels.sort_unstable_by(|a, b| a.0.cmp(&b.0));
    }
    provider.series[1].source.sample = histogram_at_two_seconds;

    let source = r#"label_replace({__name__=~"a|b"}, "__unit__", "", "", "")"#;
    for (rewrite, metric) in [
        (
            format!(r#"label_replace({source}, "__name__", "same", "", "")"#),
            "same",
        ),
        (
            format!(r#"label_join({source}, "__name__", "", "job")"#),
            "worker",
        ),
    ] {
        for delayed_name_removal in [false, true] {
            for function in ["irate", "idelta"] {
                let expression = format!("{function}(({rewrite})[2s:1s])");
                let query = engine
                    .compile(
                        expression.as_bytes(),
                        EngineOptions {
                            delayed_name_removal,
                            ..EngineOptions::default()
                        },
                        &control,
                    )
                    .unwrap();
                let (answer, _) = collect(&query, &provider, range(2000, 3000, 1000));
                let [series] = &*answer.series else {
                    panic!("expected exactly one output series");
                };
                // Go merges the float and histogram lanes separately (engine.go:4375–4398).
                // The exact upper edge at 2s supplies floats 1 and 2. At 3s the last
                // two operands are the 2s histogram and the 3s float (functions.go:851–896).
                assert_eq!(floats(series), [(2000, 1.0_f64.to_bits())], "{expression}");
                let mut notes = answer.annotations.iter();
                let note = notes.next().expect("mixed float and histogram warning");
                assert_eq!(note.kind, AnnotationKind::MixedFloatsHistograms);
                assert_eq!(
                    note.message,
                    format!(
                        "PromQL warning: encountered a mix of histograms and floats for metric name \"{metric}\" (1:1)"
                    )
                    .as_bytes()
                );
                assert!(notes.next().is_none());
            }
        }
    }
}

#[test]
fn delayed_stored_root_merges_distinct_sample_kinds() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = binary_provider(3, 1, &[b"a", b"b"]);
    for series in &mut provider.series {
        series.labels.retain(|(name, _)| name != b"instance");
    }
    provider.series[1].source.sample = zero_histogram;

    for (selector, request, ticks) in [
        (
            r#"{job="worker"}[1s]"#,
            QueryRequest::Instant { time_ms: 2000 },
            1,
        ),
        (r#"{job="worker"}[1s] @ 2"#, range(2000, 3000, 1000), 2),
    ] {
        let sum = format!("sum_over_time({selector})");
        for expression in [
            sum.clone(),
            format!(r#"label_join({sum}, "copied", "", "job") * 1"#),
        ] {
            let query = engine
                .compile(
                    expression.as_bytes(),
                    EngineOptions {
                        delayed_name_removal: true,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let (answer, _) = collect(&query, &provider, request);
            let [series] = &*answer.series else {
                panic!("expected the final labels to identify one series");
            };
            // The fixed window has float 2 and a histogram with count 4. Go's delayed
            // matrix cleanup merges both (engine.go:4310–4398). Instant conversion
            // keeps the histogram, and the range response preserves both lanes.
            let histograms: Vec<_> = series
                .points
                .iter()
                .filter_map(|point| match &point.value {
                    OwnedValue::Histogram(value) => Some((point.time_ms, value.as_ref().count)),
                    _ => None,
                })
                .collect();
            assert_eq!(histograms, [(2000, 4.0), (3000, 4.0)][..ticks]);
            let floats: Vec<_> = series
                .points
                .iter()
                .filter_map(|point| match point.value {
                    OwnedValue::Float(value) => Some((point.time_ms, value.to_bits())),
                    _ => None,
                })
                .collect();
            assert_eq!(
                floats,
                [(2000, 2.0_f64.to_bits()), (3000, 2.0_f64.to_bits())][..2 * (ticks - 1)]
            );
        }
    }
}

#[test]
fn failed_invariant_unwrap_preserves_completed_logical_samples() {
    let control = Control::default();
    let engine = Engine::default();
    let label_join = r#"label_join({__name__=~"a|b"} @ 2, "__name__", "", "job")"#;
    let nested = format!("timestamp({label_join})");
    for delayed_name_removal in [false, true] {
        let options = EngineOptions {
            delayed_name_removal,
            ..EngineOptions::default()
        };
        for page in [1, 17, 1024] {
            let mut provider = binary_provider(3, page, &[b"a", b"b", b"c"]);
            provider.filter_selectors = true;
            for series in &mut provider.series {
                series.labels.retain(|(name, _)| name != b"instance");
            }
            provider.series[1].source.sample = zero_histogram;
            for (expression, logical) in [
                (nested.clone(), 24),
                (format!("timestamp(+(({label_join})))"), 24),
                (label_join.to_owned(), 24),
                (format!("{nested} or c"), 24),
                (format!("c or {nested}"), 26),
                (format!("(c @ 2) or {nested}"), 26),
                (format!("c + scalar({nested})"), 26),
                (format!("last_over_time(({nested})[2s:1s])"), 0),
            ] {
                let query = engine
                    .compile(expression.as_bytes(), options, &control)
                    .unwrap();
                let report = query.collect_reported(&provider, range(2000, 3000, 1000), &control);
                assert!(
                    matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                            "unexpected number of samples"
                        )))
                    ),
                    "{expression}: {:?}",
                    report.result
                );
                // Go transfers the completed child's 1 float + 11 histogram units
                // for both steps before rejecting the two values (engine.go:2638–2664).
                // An earlier c supplies one float on each step. A failed subquery
                // never transfers its private units (engine.go:2044–2046).
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    logical,
                    "{expression}"
                );
                assert!(report.annotations.is_empty(), "{expression}");
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
            provider.series[1].source.sample = crate::testing::test_storage::counter;
            let query = engine
                .compile(nested.as_bytes(), options, &control)
                .unwrap();
            let report = query.collect_reported(&provider, range(2000, 3000, 1000), &control);
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                    crate::histogram::call::DUPLICATE_LABELSET
                )))
            ));
            // Same-kind overlap fails inside the child's merge, before any transfer.
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                0
            );
            provider.assert_closed();
        }
    }

    let mut provider = binary_provider(3, 1, &[b"a", b"b", b"c", b"d"]);
    provider.filter_selectors = true;
    for series in &mut provider.series {
        series.labels.retain(|(name, _)| name != b"instance");
    }
    provider.series[1].source.sample = zero_histogram;
    for (expression, failed, position, logical) in [
        (nested.clone(), 1, 1, 0),
        (format!("c or {nested}"), 2, 2, 1),
    ] {
        provider.series[failed].source.fail_position = Some(position);
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let report = query.collect_reported(&provider, range(2000, 3000, 1000), &control);
        assert!(
            matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Storage(_)))
            ),
            "{expression}: {:?}",
            report.result
        );
        // A producer error leaves its fixed credits private. If c fails on the
        // second step, its first result is the only completed earlier credit.
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            logical,
            "{expression}"
        );
        provider.assert_closed();
        provider.series[failed].source.fail_position = None;
    }
    // Binary setup can open the cursor before evaluation. Arm the later read.
    // The scalar-left case can avoid expanding its input entirely.
    for (expression, later, fail_open, logical) in [
        (format!("{nested} or c"), 2, false, 24),
        (format!("scalar({nested}) + c"), 2, true, 24),
        (format!("c or (scalar({nested}) + d)"), 3, true, 26),
        (
            format!("histogram_fraction(scalar(c), scalar({nested}), d)"),
            3,
            true,
            26,
        ),
    ] {
        provider.series[later].source.fail_open = fail_open;
        provider.series[later].source.fail_position = (!fail_open).then_some(0);
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let report = query.collect_reported(&provider, range(2000, 3000, 1000), &control);
        assert!(
            matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                    "unexpected number of samples"
                )))
            ),
            "{expression}: {:?}",
            report.result
        );
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            logical,
            "{expression}"
        );
        provider.assert_closed();
        provider.series[later].source.fail_open = false;
        provider.series[later].source.fail_position = None;
    }

    provider.series[2].source.fail_position = Some(2);
    provider.series[3].source.fail_open = true;
    let expr = format!("histogram_fraction(scalar(c), scalar({nested}), d)");
    let query = engine
        .compile(expr.as_bytes(), EngineOptions::default(), &control)
        .unwrap();
    let report = query.collect_reported(&provider, range(2000, 3000, 1000), &control);
    assert!(matches!(
        report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Storage(_)))
    ));
    assert_eq!(
        report
            .observations
            .statistics
            .samples
            .total_queryable_samples,
        1
    );
    provider.assert_closed();
}

#[test]
fn label_merge_keeps_the_first_productive_inputs_name_mark() {
    fn first(i: usize) -> Sample {
        Sample {
            value: SampleValue::Float(if i == 1 {
                2.0
            } else {
                f64::from_bits(STALE_NAN_BITS)
            }),
            ..crate::testing::test_storage::counter(i)
        }
    }
    fn second(i: usize) -> Sample {
        Sample {
            value: SampleValue::Float(if i == 0 {
                1.0
            } else {
                f64::from_bits(STALE_NAN_BITS)
            }),
            ..crate::testing::test_storage::counter(i)
        }
    }
    fn stale(i: usize) -> Sample {
        Sample {
            value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            ..crate::testing::test_storage::counter(i)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let expression = br#"label_join(label_replace(sum_over_time(counter_total[1s]), "__name__", "counter_total", "instance", "0"), "instance", "", "missing")"#;
    let query = engine
        .compile(
            expression,
            EngineOptions {
                delayed_name_removal: true,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    let filtered = engine
        .compile(
            format!("({}) == 1", std::str::from_utf8(expression).unwrap()).as_bytes(),
            EngineOptions {
                delayed_name_removal: true,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    for live in [false, true] {
        let mut provider = FixtureProvider::new(2, 1, 2);
        provider.series[0].source.sample = if live { first } else { stale };
        provider.series[1].source.sample = second;
        let (answer, _) = collect(&query, &provider, range(1000, 2000, 1000));
        // Go merges the full equal label sets at label_join, before root cleanup.
        // When ordinal 0 participates at 2s its successful name write keeps the
        // merged name, including on ordinal 1's earlier point (engine.go:4375).
        let [row] = &answer.series[..] else {
            panic!("both productive sources have one full key");
        };
        assert_eq!(
            row.labels.0.iter().any(|label| &*label.name == b"__name__"),
            live
        );
        let mut expected = vec![(1000, 1.0f64.to_bits())];
        if live {
            expected.push((2000, 2.0f64.to_bits()));
        }
        assert_eq!(floats(row), expected);
        // The parent filter drops 2, after the child has chosen its representative.
        let (filtered, _) = collect(&filtered, &provider, range(1000, 2000, 1000));
        let [row] = &*filtered.series else {
            panic!("only the 1 at the first tick survives")
        };
        assert_eq!(
            row.labels.0.iter().any(|label| &*label.name == b"__name__"),
            live
        );
        assert_eq!(floats(row), [(1000, 1.0f64.to_bits())]);
    }
}

#[test]
fn name_dropping_maps_drop_a_name_that_a_label_call_wrote() {
    // Without delayed name removal Go drops the name at every arithmetic step (engine.go
    // 3497-3503), also one that label_join wrote after abs dropped the original (functions.go
    // 2562-2567). Consumers of the map's labels (a parent, a bare subquery, a grouping) must not
    // see it. With delayed removal the final cleanup drops it. counter_total{instance="0"|"1"}
    // is 1, 2, 3 at 1s to 3s. Expected values: Prometheus v0.315.0 through the oracle.
    let call = r#"label_join(abs(counter_total), "__name__", "-", "instance")"#;
    let instant = QueryRequest::Instant { time_ms: 3000 };
    const FOUR: u64 = 0x4010_0000_0000_0000;
    const SIX: u64 = 0x4018_0000_0000_0000;
    const EIGHT: u64 = 0x4020_0000_0000_0000;
    const TWELVE: u64 = 0x4028_0000_0000_0000;
    let rows = |labels: &'static [&'static str], points: &'static [(i64, u64)]| (labels, points);
    let cases = [
        (
            format!("topk(5, {call} * 2)"),
            instant,
            vec![
                rows(&["instance=0", "job=worker"], &[(3000, SIX)]),
                rows(&["instance=1", "job=worker"], &[(3000, SIX)]),
            ],
        ),
        (
            format!("({call} * 2)[2s:1s]"),
            instant,
            vec![
                rows(&["instance=0", "job=worker"], &[(2000, FOUR), (3000, SIX)]),
                rows(&["instance=1", "job=worker"], &[(2000, FOUR), (3000, SIX)]),
            ],
        ),
        (
            format!("sum by(__name__)({call} * 2)"),
            range(1000, 3000, 1000),
            vec![rows(&[], &[(1000, FOUR), (2000, EIGHT), (3000, TWELVE)])],
        ),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [false, true] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..EngineOptions::default()
        };
        for page in [1, 17, 1024] {
            for (source, request, expected) in &cases {
                // Delayed cleanup merges the equal label sets of the grouping: an error in Go too.
                if delayed && source.starts_with("sum") {
                    continue;
                }
                let query = engine
                    .compile(source.as_bytes(), options, &control)
                    .unwrap();
                let provider = FixtureProvider::new(3, page, 2);
                let (answer, _, account) = collect_with_account(&query, &provider, *request);
                let mut series: Vec<_> = answer
                    .series
                    .iter()
                    .map(|series| {
                        let labels: Vec<_> = series
                            .labels
                            .0
                            .iter()
                            .map(|label| {
                                format!(
                                    "{}={}",
                                    String::from_utf8_lossy(&label.name),
                                    String::from_utf8_lossy(&label.value)
                                )
                            })
                            .collect();
                        (labels, floats(series))
                    })
                    .collect();
                series.sort();
                let expected: Vec<_> = expected
                    .iter()
                    .map(|(labels, points)| {
                        let labels: Vec<_> = labels.iter().map(|label| label.to_string()).collect();
                        (labels, points.to_vec())
                    })
                    .collect();
                assert_eq!(series, expected, "{source}/{delayed}/{page}");
                drop(answer);
                account.snapshot().assert_memory_released();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn label_calls_keep_the_reserved_labels_that_a_label_call_wrote() {
    // Go's label calls never drop reserved labels (functions.go 2483-2570). Without delayed
    // removal their input already lost them, so a name or type that a call wrote stays through
    // later calls; a name-dropping map still drops it (engine.go 3497-3503). counter_total
    // {instance="0"|"1"} is 1, 2, 3 at 1s to 3s. Expected values: Prometheus v0.315.0 through the
    // oracle.
    let named = r#"label_replace(abs(counter_total), "__name__", "x$1", "instance", "(.+)")"#;
    let instant = QueryRequest::Instant { time_ms: 3000 };
    const ONE: u64 = 0x3ff0_0000_0000_0000;
    const TWO: u64 = 0x4000_0000_0000_0000;
    const THREE: u64 = 0x4008_0000_0000_0000;
    const SIX: u64 = 0x4018_0000_0000_0000;
    let rows = |labels: &'static [&'static str], points: &'static [(i64, u64)]| (labels, points);
    let ramp: &[(i64, u64)] = &[(1000, ONE), (2000, TWO), (3000, THREE)];
    let cases = [
        (
            format!(
                r#"sum by(__name__)(label_replace({named}, "instance", "", "instance", ".*"))"#
            ),
            instant,
            vec![
                rows(&["__name__=x0"], &[(3000, THREE)]),
                rows(&["__name__=x1"], &[(3000, THREE)]),
            ],
            None,
        ),
        (
            format!(
                r#"sum by(__name__)(label_replace({named}, "instance", "", "instance", ".*"))"#
            ),
            range(1000, 3000, 1000),
            vec![rows(&["__name__=x0"], ramp), rows(&["__name__=x1"], ramp)],
            None,
        ),
        (
            r#"count by(__type__)(label_replace(abs(counter_total), "__type__", "gauge", "", ""))"#
                .to_string(),
            instant,
            vec![rows(&["__type__=gauge"], &[(3000, TWO)])],
            // Delayed removal drops the type at the end: the write kept abs's mark.
            Some(vec![rows(&[], &[(3000, TWO)])]),
        ),
        (
            format!(r#"topk(5, label_replace({named}, "a", "b", "", "") * 2)"#),
            instant,
            vec![
                rows(&["a=b", "instance=0", "job=worker"], &[(3000, SIX)]),
                rows(&["a=b", "instance=1", "job=worker"], &[(3000, SIX)]),
            ],
            None,
        ),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [false, true] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..EngineOptions::default()
        };
        for page in [1, 17, 1024] {
            for (source, request, expected, expected_delayed) in &cases {
                let expected = match expected_delayed {
                    Some(rows) if delayed => rows,
                    _ => expected,
                };
                let query = engine
                    .compile(source.as_bytes(), options, &control)
                    .unwrap();
                let provider = FixtureProvider::new(3, page, 2);
                let (answer, _, account) = collect_with_account(&query, &provider, *request);
                let mut series: Vec<_> = answer
                    .series
                    .iter()
                    .map(|series| {
                        let labels: Vec<_> = series
                            .labels
                            .0
                            .iter()
                            .map(|label| {
                                format!(
                                    "{}={}",
                                    String::from_utf8_lossy(&label.name),
                                    String::from_utf8_lossy(&label.value)
                                )
                            })
                            .collect();
                        (labels, floats(series))
                    })
                    .collect();
                series.sort();
                let expected: Vec<_> = expected
                    .iter()
                    .map(|(labels, points)| {
                        let labels: Vec<_> = labels.iter().map(|label| label.to_string()).collect();
                        (labels, points.to_vec())
                    })
                    .collect();
                assert_eq!(series, expected, "{source}/{delayed}/{page}");
                drop(answer);
                account.snapshot().assert_memory_released();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

/// The rows of `answer`, sorted, as `name=value` labels and float bits.
fn labelled_rows(answer: &CollectedResult) -> Vec<(Vec<String>, Vec<(i64, u64)>)> {
    let mut rows: Vec<_> = answer
        .series
        .iter()
        .map(|series| {
            let labels = series
                .labels
                .0
                .iter()
                .map(|label| {
                    format!(
                        "{}={}",
                        String::from_utf8_lossy(&label.name),
                        String::from_utf8_lossy(&label.value)
                    )
                })
                .collect();
            (labels, floats(series))
        })
        .collect();
    rows.sort();
    rows
}

fn expected_rows(rows: &[(&[&str], &[(i64, u64)])]) -> Vec<(Vec<String>, Vec<(i64, u64)>)> {
    rows.iter()
        .map(|(labels, points)| {
            (
                labels.iter().map(|label| label.to_string()).collect(),
                points.to_vec(),
            )
        })
        .collect()
}

#[test]
fn histogram_functions_keep_a_type_that_a_label_call_wrote() {
    // Without delayed removal Go's histogram_count, _sum, _avg, _stddev and _stdvar drop only
    // the name (functions.go 2044-2048): a type that a label call wrote after an earlier drop
    // reaches the consumers of their labels. With delayed removal the final cleanup drops it.
    // h{__type__="histogram",instance="0"|"1"} holds histograms of count 1, 2, 3 and sum 2, 4,
    // 6 at 1s to 3s. Expected values: Prometheus v0.315.0 through the oracle.
    fn native(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: index as f64 + 1.0,
                sum: (index as f64 + 1.0) * 2.0,
                ..Default::default()
            }),
        }
    }
    const TWO: u64 = 0x4000_0000_0000_0000;
    const MINUS_SIX: u64 = 0xc018_0000_0000_0000;
    let written = r#"label_replace(h * 2, "__type__", "gauge", "", "")"#;
    let instant = QueryRequest::Instant { time_ms: 3000 };
    type Rows = &'static [(&'static [&'static str], &'static [(i64, u64)])];
    let cases: [(String, QueryRequest, Rows, Rows); 4] = [
        (
            format!("count by(__type__)(histogram_count({written}))"),
            instant,
            &[(&["__type__=gauge"], &[(3000, TWO)])],
            &[(&[], &[(3000, TWO)])],
        ),
        (
            r#"topk(5, histogram_sum(label_replace(-h, "__type__", "gauge", "", "")))"#.to_string(),
            instant,
            &[
                (
                    &["__type__=gauge", "instance=0", "job=worker"],
                    &[(3000, MINUS_SIX)],
                ),
                (
                    &["__type__=gauge", "instance=1", "job=worker"],
                    &[(3000, MINUS_SIX)],
                ),
            ],
            &[
                (&["instance=0", "job=worker"], &[(3000, MINUS_SIX)]),
                (&["instance=1", "job=worker"], &[(3000, MINUS_SIX)]),
            ],
        ),
        // A label call above the histogram function keeps what the function kept.
        (
            format!(
                r#"count by(__type__)(label_replace(histogram_count({written}), "a", "b", "", ""))"#
            ),
            instant,
            &[(&["__type__=gauge"], &[(3000, TWO)])],
            &[(&[], &[(3000, TWO)])],
        ),
        (
            format!("count by(__type__)(histogram_count({written}))"),
            range(1000, 3000, 1000),
            &[(
                &["__type__=gauge"],
                &[(1000, TWO), (2000, TWO), (3000, TWO)],
            )],
            &[(&[], &[(1000, TWO), (2000, TWO), (3000, TWO)])],
        ),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [false, true] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..EngineOptions::default()
        };
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(3, page, 2);
            for (index, series) in provider.series.iter_mut().enumerate() {
                series.labels = vec![
                    (b"__name__".to_vec(), b"h".to_vec()),
                    (b"__type__".to_vec(), b"histogram".to_vec()),
                    (b"instance".to_vec(), index.to_string().into_bytes()),
                    (b"job".to_vec(), b"worker".to_vec()),
                ];
                series.source.sample = native;
            }
            for (source, request, expected, expected_delayed) in &cases {
                let query = engine
                    .compile(source.as_bytes(), options, &control)
                    .unwrap();
                let (answer, _, account) = collect_with_account(&query, &provider, *request);
                let expected = if delayed { expected_delayed } else { expected };
                assert_eq!(
                    labelled_rows(&answer),
                    expected_rows(expected),
                    "{source}/{delayed}/{page}"
                );
                drop(answer);
                account.snapshot().assert_memory_released();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn an_empty_named_label_fails_no_label_call_or_binary_operation() {
    // `histogram_quantiles(m, "", ...)` writes a label named "". Go's `Labels.Get("")` returns ""
    // without looking (labels_stringlabels.go 192-195), and a binary operation between vectors
    // deletes reserved labels through its builder (engine.go 3439-3442), never through the
    // `DropReserved` that fails on an empty first name. m{le="1"|"2"|"+Inf",role="r"} is 1, 2, 4
    // at 1s to 3s. Expected values: Prometheus v0.315.0 through the oracle.
    const ONE: u64 = 0x3ff0_0000_0000_0000;
    const TWO: u64 = 0x4000_0000_0000_0000;
    const THREE: u64 = 0x4008_0000_0000_0000;
    const FOUR: u64 = 0x4010_0000_0000_0000;
    const SIX: u64 = 0x4018_0000_0000_0000;
    fn bucket(value: f64) -> Sample {
        Sample {
            time_ms: 0,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    fn le_one(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            ..bucket(1.0)
        }
    }
    fn le_two(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            ..bucket(2.0)
        }
    }
    fn le_inf(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            ..bucket(4.0)
        }
    }
    let quantiles = r#"histogram_quantiles(m, "", .25, .75)"#;
    type Rows = &'static [(&'static [&'static str], &'static [(i64, u64)])];
    // (query, rows with delayed removal (None: not asked), rows without it)
    let cases: [(String, Option<Rows>, Rows); 4] = [
        (
            format!(r#"label_replace({quantiles}, "__name__", "x", "", "")"#),
            Some(&[
                (&["=0.25", "__name__=x", "role=r"], &[(3000, ONE)]),
                (&["=0.75", "__name__=x", "role=r"], &[(3000, TWO)]),
            ]),
            &[
                (&["=0.25", "__name__=x", "role=r"], &[(3000, ONE)]),
                (&["=0.75", "__name__=x", "role=r"], &[(3000, TWO)]),
            ],
        ),
        // Without delayed removal the call writes "" and the empty label goes.
        (
            format!(r#"label_replace({quantiles}, "a", "$1", "", "(.*)")"#),
            None,
            &[
                (&["=0.25", "role=r"], &[(3000, ONE)]),
                (&["=0.75", "role=r"], &[(3000, TWO)]),
            ],
        ),
        (
            format!("{quantiles} + {quantiles}"),
            Some(&[
                (&["=0.25", "role=r"], &[(3000, TWO)]),
                (&["=0.75", "role=r"], &[(3000, FOUR)]),
            ]),
            &[
                (&["=0.25", "role=r"], &[(3000, TWO)]),
                (&["=0.75", "role=r"], &[(3000, FOUR)]),
            ],
        ),
        (
            format!("{quantiles} * on(role) group_left sum by(role)({quantiles})"),
            Some(&[
                (&["=0.25", "role=r"], &[(3000, THREE)]),
                (&["=0.75", "role=r"], &[(3000, SIX)]),
            ]),
            &[
                (&["=0.25", "role=r"], &[(3000, THREE)]),
                (&["=0.75", "role=r"], &[(3000, SIX)]),
            ],
        ),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [false, true] {
        let mut options = EngineOptions {
            delayed_name_removal: delayed,
            ..EngineOptions::default()
        };
        options.parser.experimental_functions = true;
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(3, page, 3);
            for (series, (le, sample)) in provider.series.iter_mut().zip([
                (&b"1"[..], le_one as fn(usize) -> Sample),
                (b"2", le_two),
                (b"+Inf", le_inf),
            ]) {
                series.labels = vec![
                    (b"__name__".to_vec(), b"m".to_vec()),
                    (b"le".to_vec(), le.to_vec()),
                    (b"role".to_vec(), b"r".to_vec()),
                ];
                series.source.sample = sample;
            }
            for (source, expected_delayed, expected) in &cases {
                let expected = match (delayed, expected_delayed) {
                    (false, _) => expected,
                    (true, Some(rows)) => rows,
                    (true, None) => continue,
                };
                let query = engine
                    .compile(source.as_bytes(), options, &control)
                    .unwrap();
                let (answer, _, account) = collect_with_account(
                    &query,
                    &provider,
                    QueryRequest::Instant { time_ms: 3000 },
                );
                assert_eq!(
                    labelled_rows(&answer),
                    expected_rows(expected),
                    "{source}/{delayed}/{page}"
                );
                drop(answer);
                account.snapshot().assert_memory_released();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn a_parameter_lookup_past_the_stored_end_selects_nothing() {
    // An `@` selector in an aggregation parameter is not preprocessed, so its lookup moves with
    // the step (engine.go 4718-4748, 2603) and can pass the end of the data the query reads.
    // There it selects nothing. counter_total is 1, 2, 3 at 1s to 3s; q is 1, 2, 3 at -0.5s,
    // 0.5s and 1.5s; lookback 1ms. Expected values: Prometheus v0.315.0 through the oracle.
    fn off_grid(index: usize) -> Sample {
        Sample {
            time_ms: index as i64 * 1000 - 500,
            start_time_ms: 0,
            value: SampleValue::Float(index as f64 + 1.0),
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let options = EngineOptions {
        lookback_ms: 1,
        ..EngineOptions::default()
    };
    let provider = |page| {
        let mut provider = FixtureProvider::new(3, page, 2);
        provider.series[1].labels = vec![(b"__name__".to_vec(), b"q".to_vec())];
        provider.series[1].source.sample = off_grid;
        provider
    };
    for page in [1, 17, 1024] {
        // At 2s the lookup is 2.5s, past the 2s end: quantile's parameter is NaN there.
        let query = engine
            .compile(
                b"quantile(scalar(q @ 1.5) / 10, counter_total)",
                options,
                &control,
            )
            .unwrap();
        let members = provider(page);
        let (answer, _, account) = collect_with_account(&query, &members, range(1000, 2000, 1000));
        let points: Vec<_> = answer.series.iter().map(floats).collect();
        assert_eq!(
            points,
            [vec![
                (1000, 0x3ff0_0000_0000_0000),
                (2000, 0x7ff8_0000_0000_0001)
            ]],
            "{page}"
        );
        drop(answer);
        account.snapshot().assert_memory_released();
        for (source, request) in [
            ("topk(scalar(q @ 0.5), counter_total)", range(0, 1000, 1000)),
            (
                "topk(scalar(q @ 1.5), counter_total)",
                range(1000, 2000, 1000),
            ),
        ] {
            let query = engine
                .compile(source.as_bytes(), options, &control)
                .unwrap();
            let members = provider(page);
            let mut sink = Transaction::default();
            let report = query.execute_reported(&members, request, &control, &mut sink);
            let Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) = &report.result
            else {
                panic!(
                    "unexpected {source} result at page {page}: {:?}",
                    report.result
                );
            };
            assert_eq!(&**message, b"Parameter value is NaN", "{source}/{page}");
            assert_eq!((sink.commits, sink.aborts), (0, 1));
            members.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}
