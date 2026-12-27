// SPDX-License-Identifier: GPL-3.0-or-later
//! Operations between two vectors.
use super::*;

#[test]
fn binary_offsets_bind_each_lookup_and_publish_on_the_request_tick() {
    let control = Control::default();
    // Two samples are selected at each of three ticks. A fixed lookup reads them once.
    for (modifier, first, left, right, reads) in [
        ("", 5_000, [4, 5, 6], [2, 3, 4], 6),
        (" @ 5", -3_000, [4, 4, 4], [2, 2, 2], 2),
    ] {
        let query = CompiledQuery::compile(
            format!("a{modifier} offset 1s or b{modifier} offset 3s").as_bytes(),
            EngineOptions::default(),
            &control,
        )
        .unwrap();
        let mut provider = binary_provider(7, 1, &[b"a", b"b"]);
        provider.filter_selectors = true;
        let (answer, cost) = collect(&query, &provider, range(first, first + 2_000, 1_000));
        assert_eq!(answer.series.len(), 2);
        for (row, values) in answer.series.iter().zip([left, right]) {
            let expected: Vec<_> = values
                .into_iter()
                .enumerate()
                .map(|(i, v)| (first + 1_000 * i as i64, (v as f64).to_bits()))
                .collect();
            assert_eq!(floats(row), expected);
        }
        let samples = cost.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (6, reads)
        );
    }

    // Neither 4s nor 5s has a point. The 3s predecessor supplies both ticks or suppresses both.
    for stale in [false, true] {
        let query = CompiledQuery::compile(
            b"a offset 1s or missing",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
        let mut provider = binary_provider(2, 1, &[b"a"]);
        provider.filter_selectors = true;
        provider.series[0].source.sample = if stale {
            |i| Sample {
                time_ms: [1000, 3000][i],
                start_time_ms: 0,
                value: SampleValue::Float([1.0, f64::from_bits(STALE_NAN_BITS)][i]),
            }
        } else {
            |i| Sample {
                time_ms: [1000, 3000][i],
                start_time_ms: 0,
                value: SampleValue::Float([1.0, 3.0][i]),
            }
        };
        let (answer, cost) = collect(&query, &provider, range(5000, 6000, 1000));
        if stale {
            assert!(answer.series.is_empty());
        } else {
            assert_eq!(
                floats(&answer.series[0]),
                [(5000, 3.0_f64.to_bits()), (6000, 3.0_f64.to_bits())]
            );
        }
        assert_eq!(
            cost.statistics.samples.total_queryable_samples,
            if stale { 0 } else { 2 }
        );
    }

    for (expression, first, expected) in [
        ("rate(m_total[2s] offset -4s)", 0, [2.0_f64, 4.0, 8.0]),
        (
            "predict_linear(m_total[2s] offset 4s, 0)",
            10_000,
            [10.0, 11.0, 12.0],
        ),
    ] {
        let query =
            CompiledQuery::compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
        let mut provider = binary_provider(4, 1, &[b"m_total"]);
        provider.series[0].source.sample = if first == 0 {
            // Samples at 3..6s give three two-point windows with differences 2, 4 and 8.
            |i| Sample {
                time_ms: (3 + i as i64) * 1_000,
                start_time_ms: 0,
                value: SampleValue::Float([10.0, 12.0, 16.0, 24.0][i]),
            }
        } else {
            // The samples at 5..8s lie on y=t. The requested intercepts are at 10..12s.
            |i| Sample {
                time_ms: (5 + i as i64) * 1_000,
                start_time_ms: 0,
                value: SampleValue::Float(5.0 + i as f64),
            }
        };
        let (answer, cost) = collect(&query, &provider, range(first, first + 2_000, 1_000));
        assert_eq!(answer.series.len(), 1);
        for ((time, bits), (i, value)) in floats(&answer.series[0])
            .into_iter()
            .zip(expected.into_iter().enumerate())
        {
            assert_eq!(
                (time, bits),
                (first + 1_000 * i as i64, value.to_bits()),
                "{expression}"
            );
        }
        assert_eq!(answer.series[0].points.len(), 3);
        let samples = cost.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (6, 4)
        );
    }
}

#[test]
fn binary_source_free_vectors_keep_presence_and_the_request_clock() {
    let control = Control::default();
    for (rhs, times) in [
        ("vector(1)", &[1, 2, 3][..]),
        ("(vector(-1) == 1)", &[][..]),
        ("vector(0 / 0)", &[1, 2, 3][..]),
        ("(vector(time()) > 1)", &[2, 3][..]),
    ] {
        let query = CompiledQuery::compile(
            format!("a and on() {rhs}").as_bytes(),
            EngineOptions::default(),
            &control,
        )
        .unwrap();
        let provider = binary_provider(3, 1, &[b"a"]);
        let (answer, cost) = collect(&query, &provider, range(1_000, 3_000, 1_000));
        // AND keeps the left point whenever the right vector has a member, including NaN.
        assert_eq!(answer.series.len(), usize::from(!times.is_empty()), "{rhs}");
        if let Some(series) = answer.series.first() {
            let expected: Vec<_> = times
                .iter()
                .map(|&s| (s * 1_000, (s as f64).to_bits()))
                .collect();
            assert_eq!(floats(series), expected, "{rhs}");
        }
        assert_eq!(cost.statistics.samples.total_queryable_samples, 3);
        assert_eq!(cost.statistics.samples.samples_read, 3);
        assert_eq!(provider.counts.selections_opened.load(Ordering::Relaxed), 1);
    }

    for (timestamp, expected) in [(1_456_790_399, 2.29_f64), (1_456_790_400, 3.01_f64)] {
        // The two UTC seconds straddle midnight on February 29 and March 1, 2016.
        let expression =
            format!("month(vector({timestamp})) + day_of_month(vector({timestamp})) / 100");
        let query =
            CompiledQuery::compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
        let provider = FixtureProvider::new(0, 1, 0);
        let (answer, cost) = collect(&query, &provider, range(0, 2_000, 1_000));
        assert_eq!(answer.series.len(), 1);
        assert!(answer.series[0].labels.0.is_empty());
        assert_eq!(
            floats(&answer.series[0]),
            [0, 1_000, 2_000].map(|t| (t, expected.to_bits()))
        );
        assert_eq!(cost.statistics.samples.total_queryable_samples, 0);
        assert_eq!(cost.statistics.samples.samples_read, 0);
        assert_eq!(provider.counts.selections_opened.load(Ordering::Relaxed), 0);
    }
}

#[test]
fn fixed_child_credits_precede_delayed_duplicate_cleanup() {
    let control = Control::default();
    for expression in [
        r#"ceil({__name__=~"a|b"} @ 1)"#,
        r#"changes({__name__=~"a|b"}[1s] @ 1)"#,
    ] {
        let options = EngineOptions {
            delayed_name_removal: true,
            ..Default::default()
        };
        let query = CompiledQuery::compile(expression.as_bytes(), options, &control).unwrap();
        for (request, steps) in [
            (QueryRequest::Instant { time_ms: 1000 }, 1),
            (range(1000, 3000, 1000), 3),
        ] {
            let mut provider = binary_provider(1, 1, &[b"a", b"b"]);
            provider.series[1].labels[1].1 = provider.series[0].labels[1].1.clone();
            let mut sink = Transaction::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            assert!(
                matches!(
                    report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                        "vector cannot contain metrics with the same labelset"
                    )))
                ),
                "{expression}: {:?}",
                report.result
            );
            let samples = report.observations.statistics.samples;
            // Each fixed child reads one sample per member. Go credits both at each request step.
            assert_eq!(
                (samples.total_queryable_samples, samples.samples_read),
                (2 * steps, 2),
                "{expression}"
            );
            assert_eq!(sink.commits, 0);
            provider.assert_closed();
        }
    }
}

#[test]
fn binary_matching_failure_consumes_both_operand_matrices() {
    let control = Control::default();

    fn ends_stale(index: usize) -> Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        if index == 2 {
            sample.value = SampleValue::Float(f64::from_bits(STALE_NAN_BITS));
        }
        sample
    }

    for (expression, duplicate_right) in [("lhs > on(job) rhs", false), ("rhs > on(job) lhs", true)]
    {
        let query =
            CompiledQuery::compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
        for (request, stale, logical) in [
            (QueryRequest::Instant { time_ms: 1000 }, false, 3),
            (range(1000, 3000, 1000), false, 9),
            (range(1000, 3000, 1000), true, 8),
        ] {
            let mut provider = binary_provider(3, 1, &[b"lhs", b"lhs", b"rhs"]);
            if stale {
                provider.series[2].source.sample = ends_stale;
            }
            let mut sink = Transaction::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            match &report.result {
                Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) if duplicate_right =>
                    assert!(message.ends_with(b"many-to-many matching not allowed: matching labels must be unique on one side")),
                Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                    "multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)"
                ))) if !duplicate_right => {}
                result => panic!("{expression}: {result:?}"),
            }
            // Both complete operand matrices precede matching. A stale final point contributes zero.
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                logical,
                "{expression}"
            );
            assert_eq!(sink.commits, 0);
            provider.assert_closed();
        }
        let mut provider = binary_provider(3, 1, &[b"lhs", b"lhs", b"rhs"]);
        provider.series[2].source.fail_position = Some(2);
        let mut sink = Transaction::default();
        let report =
            query.execute_reported(&provider, range(1000, 3000, 1000), &control, &mut sink);
        assert!(
            matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(
            StorageError::Provider(message)
        ))) if &message[..] == b"injected page failure"),
            "{expression}: {:?}",
            report.result
        );
        assert_eq!(sink.commits, 0);
        provider.assert_closed();
    }
}

#[test]
fn set_matching_uses_full_delayed_labels_and_the_first_productive_mark() {
    fn rising(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(if index == 0 { 0.0 } else { 2.0 }),
            ..crate::testing::test_storage::counter(index)
        }
    }

    fn falling(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(if index == 0 { 2.0 } else { 0.0 }),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    let options = EngineOptions {
        delayed_name_removal: true,
        ..Default::default()
    };
    let mut provider = binary_provider(2, 1, &[b"m"]);
    let series = &mut provider.series[0];
    series.labels.extend([
        (b"__type__".to_vec(), b"gauge".to_vec()),
        (b"__unit__".to_vec(), b"bytes".to_vec()),
    ]);
    series.labels.sort_by(|a, b| a.0.cmp(&b.0));
    for (expression, sample, named, expected) in [
        (
            "(m + 1) and m",
            rising as fn(usize) -> Sample,
            false,
            [1.0_f64, 3.0],
        ),
        ("(m + 1) or m", rising, false, [1.0, 3.0]),
        ("((m > 0) + 1) or m", rising, true, [0.0, 3.0]),
        ("((m > 0) + 1) or m", falling, false, [3.0, 0.0]),
    ] {
        provider.series[0].source.sample = sample;
        let query = CompiledQuery::compile(expression.as_bytes(), options, &control).unwrap();
        let (answer, _) = collect(&query, &provider, range(1000, 2000, 1000));
        assert_eq!(answer.series.len(), 1, "{expression}");
        let result = &answer.series[0];
        for field in [b"__name__".as_slice(), b"__type__", b"__unit__"] {
            assert_eq!(
                result.labels.0.iter().any(|label| &label.name[..] == field),
                named,
                "{expression}"
            );
        }
        assert_eq!(
            floats(result),
            [(1000, expected[0].to_bits()), (2000, expected[1].to_bits())],
            "{expression}"
        );
    }
}

#[test]
fn delayed_root_wrappers_preserve_the_selected_members_name_mark() {
    let control = Control::default();
    let mut provider = binary_provider(2, 1, &[b"m"]);
    provider.series[0].labels = [
        ("__name__", "m"),
        ("__type__", "gauge"),
        ("__unit__", "bytes"),
        ("job", "x"),
    ]
    .map(|(k, v)| (k.as_bytes().to_vec(), v.as_bytes().to_vec()))
    .to_vec();
    let options = EngineOptions {
        delayed_name_removal: true,
        lookback: std::time::Duration::from_millis(500),
        ..Default::default()
    };
    for (expression, named, matrix) in [
        (
            r#"label_replace(m + 1, "__name__", "renamed", "job", "miss") or m"#,
            false,
            false,
        ),
        (
            r#"label_replace(m + 1, "__name__", "renamed", "job", "x") or m"#,
            true,
            false,
        ),
        ("sort((m + 1) or m)", false, false),
        (
            r#"sort(label_replace(m + 1, "__name__", "renamed", "job", "x"))"#,
            true,
            false,
        ),
        ("(m + 1)[2s:1s]", false, true),
    ] {
        let query = CompiledQuery::compile(expression.as_bytes(), options, &control).unwrap();
        let (answer, _) = collect(&query, &provider, QueryRequest::Instant { time_ms: 2000 });
        assert_eq!(answer.series.len(), 1, "{expression}");
        let row = &answer.series[0];
        let labels: Vec<_> = row
            .labels
            .0
            .iter()
            .map(|l| (&l.name[..], &l.value[..]))
            .collect();
        let job = (b"job".as_slice(), b"x".as_slice());
        let expected = if named {
            vec![
                (b"__name__".as_slice(), b"renamed".as_slice()),
                (b"__type__", b"gauge"),
                (b"__unit__", b"bytes"),
                job,
            ]
        } else {
            vec![job]
        };
        assert_eq!(labels, expected, "{expression}");
        // The source is 1 and 2 at successive seconds. Only the bare matrix publishes both ticks.
        let points = if matrix {
            vec![(1000, 2.0_f64.to_bits()), (2000, 3.0_f64.to_bits())]
        } else {
            vec![(2000, 3.0_f64.to_bits())]
        };
        assert_eq!(floats(row), points, "{expression}");
    }
}

#[test]
fn delayed_set_publication_merges_float_and_histogram_lanes() {
    let control = Control::default();
    let mut provider = binary_provider(2, 1, &[b"a", b"b"]);
    for (series, unit) in provider
        .series
        .iter_mut()
        .zip([b"other".as_slice(), b"bytes"])
    {
        series.labels[1] = (b"__unit__".to_vec(), unit.to_vec());
    }
    provider.series[1].source.sample = zero_histogram;
    for (expression, request, matrix) in [
        (
            "(-a) or (-b)",
            QueryRequest::Instant { time_ms: 1000 },
            false,
        ),
        (
            "(-b) or (-a)",
            QueryRequest::Instant { time_ms: 1000 },
            false,
        ),
        ("(-a) or (-b)", range(1000, 2000, 1000), true),
        ("(-b) or (-a)", range(1000, 2000, 1000), true),
        (
            "((-a) or (-b))[2s:1s]",
            QueryRequest::Instant { time_ms: 2000 },
            true,
        ),
    ] {
        let query = CompiledQuery::compile(
            expression.as_bytes(),
            EngineOptions {
                delayed_name_removal: true,
                ..Default::default()
            },
            &control,
        )
        .unwrap();
        let (answer, _) = collect(&query, &provider, request);
        assert_eq!(answer.series.len(), 1);
        let series = &answer.series[0];
        assert_eq!(series.labels.0.len(), 1);
        assert_eq!(&series.labels.0[0].name[..], b"job");
        let histogram = |t| {
            series
                .points
                .iter()
                .filter(|p| {
                    p.time_ms == t
                        && matches!(&p.value, OwnedValue::Histogram(h) if h.as_ref().count == -4.0)
                })
                .count()
        };
        assert_eq!(histogram(1000), 1);
        if !matrix {
            // Instant vector conversion retains the histogram from the cleaned one-step matrix.
            assert_eq!(series.points.len(), 1);
        } else {
            assert_eq!(series.points.len(), 4);
            assert_eq!(histogram(2000), 1);
            let values: Vec<_> = series
                .points
                .iter()
                .filter_map(|p| match &p.value {
                    OwnedValue::Float(value) => Some((p.time_ms, *value)),
                    _ => None,
                })
                .collect();
            assert_eq!(values, [(1000, -1.0), (2000, -2.0)], "{expression}");
        }
    }
}

#[test]
fn histogram_pointwise_identity_checks_only_productive_members() {
    let control = Control::default();
    for delayed in [false, true] {
        let options = EngineOptions {
            parser: ParserOptions {
                experimental_functions: true,
                ..Default::default()
            },
            delayed_name_removal: delayed,
            ..Default::default()
        };
        for expression in [
            r#"histogram_count({__name__=~"a|b"})"#,
            r#"abs(histogram_count({__name__=~"a|b"} >/ 2))"#,
        ] {
            let query = CompiledQuery::compile(expression.as_bytes(), options, &control).unwrap();
            let mut provider = binary_provider(1, 1, &[b"a", b"b"]);
            provider.series[1].labels[1].1 = provider.series[0].labels[1].1.clone();
            provider.series[0].source.sample = zero_histogram;
            provider.series[1].source.sample = zero_histogram;
            let mut sink = Transaction::default();
            let report = query.execute_reported(
                &provider,
                QueryRequest::Instant { time_ms: 1000 },
                &control,
                &mut sink,
            );
            assert!(
                matches!(
                    report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                        "vector cannot contain metrics with the same labelset"
                    )))
                ),
                "{expression} delayed={delayed}: {:?}",
                report.result
            );
            assert_eq!(sink.commits, 0);
            provider.assert_closed();
            provider.series[1].source.sample = crate::testing::test_storage::counter;
            let (answer, _) = collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
            assert_eq!(answer.series.len(), 1);
            // Only A has a histogram. The trim removes all of its zero-bucket mass.
            let expected: f64 = if expression.starts_with("abs(") {
                0.0
            } else {
                4.0
            };
            assert_eq!(floats(&answer.series[0]), [(1000, expected.to_bits())]);
        }
    }
}

#[test]
fn computed_range_identity_is_checked_after_the_outer_window() {
    fn gauge(index: usize) -> Sample {
        Sample {
            time_ms: 5000 + index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(10.0 + index as f64 * 2.0),
        }
    }

    let control = Control::default();
    let mut provider = binary_provider(2, 1, &[b"m_total", b"m_total"]);
    provider.series[1].source.sample = gauge;
    for (series, kind) in provider
        .series
        .iter_mut()
        .zip([b"counter".as_slice(), b"gauge"])
    {
        series.labels[1] = (b"__type__".to_vec(), kind.to_vec());
    }
    for delayed in [false, true] {
        let query = CompiledQuery::compile(
            br#"avg_over_time((sum by (__type__,job)(last_over_time(m_total[2s])))[2s:1s])"#,
            EngineOptions {
                lookback: std::time::Duration::from_millis(500),
                delayed_name_removal: delayed,
                ..Default::default()
            },
            &control,
        )
        .unwrap();
        let request = range(4000, 6000, 1000);
        if delayed {
            let (answer, _) = collect(&query, &provider, request);
            assert_eq!(answer.series.len(), 1);
            assert_eq!(answer.series[0].labels.0.len(), 1);
            assert_eq!(&answer.series[0].labels.0[0].name[..], b"job");
            assert_eq!(
                floats(&answer.series[0]),
                [
                    (4000, 2.0_f64.to_bits()),
                    (5000, 10.0_f64.to_bits()),
                    (6000, 11.0_f64.to_bits())
                ]
            );
        } else {
            // The matrix function checks all productive projected series, including disjoint ones.
            let mut sink = Transaction::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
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
            assert_eq!(sink.commits, 0);
            provider.assert_closed();
        }
    }
}

/// Compare with the pinned fixture and check that the provider is closed.
fn assert_binary_matches_reference(
    query: &CompiledQuery,
    provider: &FixtureProvider,
    request: QueryRequest,
    fixture: Option<&str>,
) -> QueryObservations {
    let (answer, observations) = collect(query, provider, request);
    reference::check(query, fixture, &answer, &observations);
    drop(answer);
    observations
}

#[test]
fn vector_binary_arithmetic_comparisons_and_parent_composition() {
    let control = Control::default();
    let mut provider = binary_provider(3, 17, &[b"left", b"right"]);
    provider.series[1].labels[1].1 = provider.series[0].labels[1].1.clone();

    let query = CompiledQuery::compile(
        b"left + on(instance,job) right",
        EngineOptions::default(),
        &control,
    )
    .unwrap();
    let (answer, _) = collect(&query, &provider, range(1000, 3000, 1000));
    assert_eq!(
        floats(&answer.series[0]),
        [
            (1000, 2f64.to_bits()),
            (2000, 4f64.to_bits()),
            (3000, 6f64.to_bits()),
        ]
    );
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .all(|label| &*label.name != b"__name__")
    );
    drop(answer);
    drop(query);

    for expression in [
        "left > on(instance,job) right",
        "left >= on(instance,job) right",
        "left == bool on(instance,job) right",
        "left + ignoring(__name__) right",
        "sum by(job)(left + on(instance,job) right)",
        "abs(left + on(instance,job) right)",
        "(left + on(instance,job) right) * 2",
    ] {
        let query =
            CompiledQuery::compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
        assert_binary_matches_reference(&query, &provider, range(1000, 3000, 1000), None);
    }
    for delayed in [false, true] {
        for expression in [
            "left == bool on(instance,job) right",
            "(left == bool on(instance,job) right) or on(job) right",
        ] {
            let query = CompiledQuery::compile(
                expression.as_bytes(),
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
            let (answer, _) = collect(&query, &provider, range(1000, 3000, 1000));
            assert_eq!(answer.series.len(), 1, "{expression}");
            assert!(
                answer.series[0]
                    .labels
                    .0
                    .iter()
                    .all(|label| &*label.name != b"__name__"),
                "{expression}"
            );
            drop(answer);
            assert_binary_matches_reference(&query, &provider, range(1000, 3000, 1000), None);
        }
    }
    provider.assert_closed();
}

#[test]
fn binary_positions_follow_the_filtered_tick_on_both_sides() {
    let mut provider = binary_provider(2, 1, &[b"left", b"left", b"right", b"right"]);

    // Only instance 1 survives on the left at 1s and only instance 0 at 2s.
    // The right roster lists 1 before 0.
    fn point<const SERIES: usize>(i: usize) -> Sample {
        Sample {
            time_ms: 1000 * (i as i64 + 1),
            start_time_ms: 0,
            value: SampleValue::Float([[0., 4.], [3., 0.], [10., 10.], [20., 20.]][SERIES][i]),
        }
    }

    provider.series[0].source.sample = point::<0>;
    provider.series[1].source.sample = point::<1>;
    provider.series[2].source.sample = point::<2>;
    provider.series[3].source.sample = point::<3>;
    provider.series[2].labels[1].1 = b"1".to_vec();
    provider.series[3].labels[1].1 = b"0".to_vec();
    for expr in [
        "(left > 0) + on(instance) right",
        "right + on(instance) (left > 0)",
    ] {
        let query = CompiledQuery::compile(
            expr.as_bytes(),
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
        let (answer, _) = collect(&query, &provider, range(1000, 2000, 1000));
        // Matrix order is by output labels. Instance 0 has 4+20, instance 1 has 3+10.
        assert_eq!(answer.series.len(), 2);
        assert_eq!(floats(&answer.series[0]), [(2000, 24f64.to_bits())]);
        assert_eq!(floats(&answer.series[1]), [(1000, 13f64.to_bits())]);
    }
}

#[test]
fn vector_binary_set_matching_grouping_and_fill_forms() {
    let control = Control::default();
    let mut sets = binary_provider(3, 1, &[b"left", b"left", b"right", b"right"]);
    sets.series[2].labels[1].1 = b"1".to_vec();
    sets.series[3].labels[1].1 = b"2".to_vec();
    for expression in [
        "left and on(instance) right",
        "left or on(instance) right",
        "left unless on(instance) right",
        "left + on(instance) right",
    ] {
        let query =
            CompiledQuery::compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
        assert_binary_matches_reference(
            &query,
            &sets,
            QueryRequest::Instant { time_ms: 3000 },
            None,
        );
    }

    let mut left_many = binary_provider(3, 17, &[b"left", b"left", b"right"]);
    left_many.series[2].labels[1].1 = b"2".to_vec();
    left_many.series[2]
        .labels
        .push((b"source".to_vec(), b"one".to_vec()));
    for expression in [
        "left * on(job) group_left right",
        "left * on(job) group_left(source) right",
    ] {
        let query =
            CompiledQuery::compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
        let (answer, _) = collect(&query, &left_many, QueryRequest::Instant { time_ms: 3000 });
        assert_eq!(answer.series.len(), 2, "{expression}");
        assert!(answer.series.iter().all(|series| {
            floats(series) == [(3000, 9f64.to_bits())]
                && (!expression.ends_with("(source) right")
                    || series
                        .labels
                        .0
                        .iter()
                        .any(|label| &*label.name == b"source" && &*label.value == b"one"))
        }));
        drop(answer);
        assert_binary_matches_reference(
            &query,
            &left_many,
            QueryRequest::Instant { time_ms: 3000 },
            None,
        );
    }

    let mut right_many = binary_provider(3, 17, &[b"left", b"right", b"right"]);
    right_many.series[1].labels[1].1 = b"1".to_vec();
    right_many.series[2].labels[1].1 = b"2".to_vec();
    let query = CompiledQuery::compile(
        b"left * on(job) group_right right",
        EngineOptions::default(),
        &control,
    )
    .unwrap();
    let (answer, _) = collect(&query, &right_many, QueryRequest::Instant { time_ms: 3000 });
    assert_eq!(answer.series.len(), 2);
    assert!(answer.series.iter().all(|series| {
        floats(series) == [(3000, 9f64.to_bits())]
            && series
                .labels
                .0
                .iter()
                .any(|label| &*label.name == b"instance" && &*label.value != b"0")
    }));
    drop(answer);
    assert_binary_matches_reference(
        &query,
        &right_many,
        QueryRequest::Instant { time_ms: 3000 },
        None,
    );
    drop(query);

    let options = EngineOptions {
        parser: ParserOptions {
            binop_fill_modifiers: true,
            ..ParserOptions::default()
        },
        ..EngineOptions::default()
    };
    let fills = binary_provider(3, 1, &[b"left", b"right"]);
    for expression in [
        "left + on(instance) fill(0) right",
        "left + on(instance) fill_left(5) fill_right(7) right",
    ] {
        let query = CompiledQuery::compile(expression.as_bytes(), options, &control).unwrap();
        let (answer, _) = collect(&query, &fills, QueryRequest::Instant { time_ms: 3000 });
        assert_eq!(answer.series.len(), 2, "{expression}");
        drop(answer);
        assert_binary_matches_reference(
            &query,
            &fills,
            QueryRequest::Instant { time_ms: 3000 },
            None,
        );
    }
}

#[test]
fn vector_binary_native_histogram_arithmetic_and_diagnostics() {
    let control = Control::default();
    let mut provider = binary_provider(3, 17, &[b"left", b"right"]);
    provider.series[1].labels[1].1 = provider.series[0].labels[1].1.clone();
    for series in &mut provider.series {
        series.source.sample = native_counter;
    }
    let query = CompiledQuery::compile(
        b"left + on(instance,job) right",
        EngineOptions::default(),
        &control,
    )
    .unwrap();
    let (answer, _) = collect(&query, &provider, QueryRequest::Instant { time_ms: 3000 });
    let OwnedValue::Histogram(value) = &answer.series[0].points[0].value else {
        panic!("expected native arithmetic")
    };
    assert_eq!(value.as_ref().count.to_bits(), 6f64.to_bits());
    assert_eq!(value.as_ref().sum.to_bits(), 12f64.to_bits());
    drop(answer);
    assert_binary_matches_reference(
        &query,
        &provider,
        QueryRequest::Instant { time_ms: 3000 },
        Some("native"),
    );

    provider.series[1].source.sample = crate::testing::test_storage::counter;
    assert_binary_matches_reference(
        &query,
        &provider,
        QueryRequest::Instant { time_ms: 3000 },
        Some("mixed"),
    );
    let (answer, _) = collect(&query, &provider, QueryRequest::Instant { time_ms: 3000 });
    assert!(answer.series.is_empty());
    assert!(answer.annotations.iter().any(|note| {
        note.kind
            == AnnotationKind::IncompatibleBinaryTypes {
                left_histogram: true,
                operator: TokenKind::ADD,
                right_histogram: false,
            }
    }));
}

#[test]
fn vector_binary_fixed_moving_clocks_and_generated_identity_growth() {
    let control = Control::default();
    for (expression, expected) in [
        ("left @ 1 + on(instance,job) right @ 2", [3f64, 3.0, 3.0]),
        ("left @ 1 + on(instance,job) right", [2.0, 3.0, 4.0]),
        ("left + on(instance,job) right @ 2", [3.0, 4.0, 5.0]),
    ] {
        let query =
            CompiledQuery::compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
        let request = if expression.starts_with("left @ 1 + on(instance,job) right @") {
            range(3000, 5000, 1000)
        } else {
            range(1000, 3000, 1000)
        };
        let mut fetched = Vec::new();
        for page in [1, 17, 1024] {
            let mut provider = binary_provider(5, page, &[b"left", b"right"]);
            provider.series[1].labels[1].1 = provider.series[0].labels[1].1.clone();
            let (answer, _) = collect(&query, &provider, request);
            let points = floats(&answer.series[0]);
            assert_eq!(
                points
                    .iter()
                    .map(|(_, bits)| f64::from_bits(*bits))
                    .collect::<Vec<_>>(),
                expected,
                "{expression}"
            );
            drop(answer);
            let observations = assert_binary_matches_reference(&query, &provider, request, None);
            fetched.push(observations.statistics.samples.samples_read);
        }
        assert!(
            fetched.windows(2).all(|pair| pair[0] == pair[1]),
            "{fetched:?}"
        );
    }

    let query = CompiledQuery::compile(
        b"sum by(job)(count_values by(job)(\"value\",left) * on(job) group_left right)",
        EngineOptions::default(),
        &control,
    )
    .unwrap();
    for page in [1, 17, 1024] {
        let provider = binary_provider(3, page, &[b"left", b"right"]);
        let (answer, _) = collect(&query, &provider, range(1000, 3000, 1000));
        assert_eq!(
            floats(&answer.series[0]),
            [
                (1000, 1f64.to_bits()),
                (2000, 2f64.to_bits()),
                (3000, 3f64.to_bits()),
            ]
        );
        drop(answer);
        assert_binary_matches_reference(&query, &provider, range(1000, 3000, 1000), None);
    }
}

#[test]
fn vector_binary_duplicate_output_left_error_priority_and_cancellation() {
    let control = Control::default();
    let mut duplicates = binary_provider(3, 1, &[b"left", b"left", b"right"]);
    duplicates.series[1].labels[1].1 = duplicates.series[0].labels[1].1.clone();
    let query = CompiledQuery::compile(
        b"left > bool on(job) group_left right",
        EngineOptions::default(),
        &control,
    )
    .unwrap();
    let mut sink = Transaction::default();
    let report = query.execute_reported(
        &duplicates,
        QueryRequest::Instant { time_ms: 3000 },
        &control,
        &mut sink,
    );
    assert!(matches!(
        &report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
            "vector cannot contain metrics with the same labelset"
        )))
    ));
    assert_eq!(sink.commits, 0);
    duplicates.assert_closed();
    drop(query);

    let mut delayed = binary_provider(3, 1, &[b"left", b"other", b"right"]);
    delayed.series[1].labels[1].1 = delayed.series[0].labels[1].1.clone();
    let query = CompiledQuery::compile(
        br#"{__name__=~"left|other"} > bool on(job) group_left right"#,
        EngineOptions {
            delayed_name_removal: true,
            ..EngineOptions::default()
        },
        &control,
    )
    .unwrap();
    let mut sink = Transaction::default();
    let report = query.execute_reported(
        &delayed,
        QueryRequest::Instant { time_ms: 3000 },
        &control,
        &mut sink,
    );
    assert!(matches!(
        &report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
            "vector cannot contain metrics with the same labelset"
        )))
    ));
    assert_eq!(sink.commits, 0);
    delayed.assert_closed();
    drop(query);

    for mode in ["open", "read"] {
        let mut provider = binary_provider(3, 1, &[b"left", b"right"]);
        provider.series[1].labels[1].1 = provider.series[0].labels[1].1.clone();
        for series in &mut provider.series {
            series.source.failure_message = Some(if series.labels[0].1 == b"left" {
                b"left binary failure"
            } else {
                b"right binary failure"
            });
            if mode == "open" {
                series.source.fail_open = true;
            } else {
                series.source.fail_page = Some(0);
            }
        }
        let query = CompiledQuery::compile(
            b"left + on(instance,job) right",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
        let mut sink = Transaction::default();
        let report =
            query.execute_reported(&provider, range(1000, 3000, 1000), &control, &mut sink);
        assert!(matches!(
            &report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Provider(message)
            ))) if &message[..] == b"left binary failure"
        ));
        assert_eq!(sink.commits, 0);
        provider.assert_closed();
    }

    let mut provider = binary_provider(3, 1, &[b"left", b"right"]);
    provider.series[1].labels[1].1 = provider.series[0].labels[1].1.clone();
    let query = CompiledQuery::compile(
        b"left + on(instance,job) right",
        EngineOptions::default(),
        &control,
    )
    .unwrap();
    let cancel = Control::default();
    let mut sink = Transaction {
        cancel_on_chunk: Some(cancel.cancellation.clone()),
        ..Default::default()
    };
    let report = query.execute_reported(&provider, range(1000, 3000, 1000), &cancel, &mut sink);
    assert!(report.result.is_err());
    assert_eq!((sink.points, sink.commits), (1, 0));
    provider.assert_closed();
    let (answer, _) = collect(&query, &provider, range(1000, 3000, 1000));
    assert_eq!(answer.series[0].points.len(), 3);
}

#[test]
fn vector_binary_right_failure_preserves_the_combined_logical_prefix() {
    let control = Control::default();
    let query = CompiledQuery::compile(
        b"sum by(job)(left) + on(job) sum by(job)(right)",
        EngineOptions::default(),
        &control,
    )
    .unwrap();
    let mut provider = binary_provider(5, 1, &[b"left", b"right", b"right", b"right", b"right"]);
    provider.series[2].source.count = 2;
    provider.series[2].source.failure_message = Some(b"right middle failure");
    provider.series[2].source.fail_position = Some(2);
    let right_query =
        CompiledQuery::compile(b"sum by(job)(right)", EngineOptions::default(), &control).unwrap();
    let mut right_sink = Transaction::default();
    let right_report = right_query.execute_reported(
        &provider,
        range(1000, 5000, 1000),
        &control,
        &mut right_sink,
    );
    assert!(matches!(
        &right_report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Storage(
            StorageError::Provider(message)
        ))) if &message[..] == b"right middle failure"
    ));
    assert_eq!(
        right_report
            .observations
            .statistics
            .samples
            .total_queryable_samples,
        7
    );
    assert_eq!((right_sink.points, right_sink.commits), (2, 0));
    drop(right_report);
    drop(right_query);
    let mut sink = Transaction::default();
    let report = query.execute_reported(&provider, range(1000, 5000, 1000), &control, &mut sink);
    assert!(matches!(
        &report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Storage(
            StorageError::Provider(message)
        ))) if &message[..] == b"right middle failure"
    ));
    // Left earns three units. On the right, the arbiter drains the earlier member through all five
    // ticks and retains the failing member's two units; both later members are excluded.
    assert_eq!(
        report
            .observations
            .statistics
            .samples
            .total_queryable_samples,
        10
    );
    assert_eq!((sink.points, sink.commits), (2, 0));
    provider.assert_closed();
}

/// A series of 32 steps that is present where MASK has a bit.
fn present_in<const MASK: u32>(index: usize) -> Sample {
    let present = MASK >> (index % 32) & 1 != 0;
    let value = if present {
        (index % 5) as f64 + 1.0
    } else {
        f64::from_bits(STALE_NAN_BITS)
    };
    Sample {
        time_ms: (index as i64 + 1) * 1000,
        start_time_ms: 0,
        value: SampleValue::Float(value),
    }
}

type Presence = fn(usize) -> Sample;

/// Series with the labels `job` (one letter of the text) and `source`, on both sides of a join.
fn partners(left: &[(&str, Presence)], right: &[(&str, Presence)]) -> FixtureProvider {
    let names: Vec<_> = std::iter::repeat_n(&b"left"[..], left.len())
        .chain(std::iter::repeat_n(&b"right"[..], right.len()))
        .collect();
    let mut provider = binary_provider(32, 17, &names);
    for (series, (labels, sample)) in provider.series.iter_mut().zip(left.iter().chain(right)) {
        let (job, source) = labels.split_once('/').expect("job/source");
        let name = series.labels[0].clone();
        series.labels = vec![
            name,
            (b"job".to_vec(), job.as_bytes().to_vec()),
            (b"source".to_vec(), source.as_bytes().to_vec()),
        ];
        series.source.sample = *sample;
    }
    provider
}

const JOINS: [&str; 12] = [
    "left - ignoring(source) right",
    "right - on(job) left",
    "left > on(job) right",
    "left > bool on(job) right",
    "left - on(job) group_left right",
    "left - on(job) group_left(source) right",
    "right - on(job) group_right(source) left",
    "left < on(job) group_left right",
    "left < bool on(job) group_left right",
    "left - on(job) fill(7) right",
    "left - on(job) group_left fill_right(7) right",
    "right - on(job) group_right(source) fill_left(7) fill_right(3) left",
];

/// Rises above the values of `present_in`.
fn rising(index: usize) -> Sample {
    Sample {
        value: SampleValue::Float(index as f64 / 3.0),
        ..present_in::<{ u32::MAX }>(index)
    }
}

/// A step of a range knows the earlier steps, the same time as an instant query does not.
#[test]
fn a_join_answers_a_step_as_if_it_were_the_first() {
    let control = Control::default();
    let options = EngineOptions {
        parser: ParserOptions {
            binop_fill_modifiers: true,
            ..ParserOptions::default()
        },
        ..EngineOptions::default()
    };
    let always: Presence = present_in::<{ u32::MAX }>;
    let gaps: Presence = present_in::<0xf0f0_cc35>;
    let holes: Presence = present_in::<0x0f0f_33ca>;
    let late: Presence = present_in::<0xffff_0000>;
    let datasets: [(&str, FixtureProvider); 7] = [
        // The partner of `a` alternates between two series, once with a label of its own and once without.
        (
            "partners take turns",
            partners(
                &[("a/l1", always), ("b/l2", gaps)],
                &[("a/r1", gaps), ("a/r2", holes), ("b/r1", always)],
            ),
        ),
        (
            "the many side takes turns",
            partners(
                &[("a/l1", gaps), ("a/l2", holes), ("b/l1", late)],
                &[("a/r1", always), ("b/r1", gaps)],
            ),
        ),
        (
            "many matches come late",
            partners(
                &[("a/l1", always), ("a/l2", late), ("b/l1", always)],
                &[("a/r1", always), ("b/r1", always)],
            ),
        ),
        (
            "a second partner comes late",
            partners(&[("a/l1", always)], &[("a/r1", always), ("a/r2", late)]),
        ),
        (
            "a partner comes late",
            partners(
                &[("a/l1", always), ("b/l1", always)],
                &[("a/r1", late), ("b/r1", gaps)],
            ),
        ),
        (
            "rows with equal labels take turns",
            partners(
                &[("a/l1", always), ("b/l1", always)],
                &[("a/r1", gaps), ("a/r1", holes), ("b/r1", always)],
            ),
        ),
        (
            "a comparison drops the first values",
            partners(
                &[("a/l1", rising), ("b/l1", rising)],
                &[("a/r1", always), ("b/r1", gaps)],
            ),
        ),
    ];
    let (mut answers, mut errors) = (0, 0);
    for (name, provider) in &datasets {
        for expression in JOINS {
            let query = CompiledQuery::compile(expression.as_bytes(), options, &control).unwrap();
            let run = |request| {
                let report = query.collect_reported(provider, request, &control);
                provider.assert_closed();
                let mut points = Vec::new();
                for series in &report.result.as_ref().map_err(|e| format!("{e:?}"))?.series {
                    let labels = format!("{:?}", series.labels);
                    points.extend(floats(series).into_iter().map(|p| (p, labels.clone())));
                }
                points.sort();
                Ok::<_, String>(points)
            };
            let range = run(range(1000, 32000, 1000));
            let steps: Result<Vec<_>, _> = (1..=32)
                .map(|step| {
                    run(QueryRequest::Instant {
                        time_ms: step * 1000,
                    })
                })
                .collect();
            assert_eq!(
                range,
                steps.map(|steps| steps.concat()),
                "{name}: {expression}"
            );
            match range {
                Ok(points) => answers += usize::from(!points.is_empty()),
                Err(_) => errors += 1,
            }
        }
    }
    assert!(
        answers >= 40 && errors >= 10,
        "{answers} answers, {errors} errors"
    );
}

/// The work of a sum over `steps` steps. The bytes of the labels count as work, so it tells how often they were read.
fn work_of(expression: &str, provider: &FixtureProvider, steps: i64) -> u64 {
    let options = EngineOptions {
        parser: ParserOptions {
            binop_fill_modifiers: true,
            ..ParserOptions::default()
        },
        ..EngineOptions::default()
    };
    let query =
        CompiledQuery::compile(expression.as_bytes(), options, &Control::default()).unwrap();
    let (answer, seen) = collect(&query, provider, range(1000, steps * 1000, 1000));
    assert_eq!(
        answer.series[0].points.len(),
        steps as usize,
        "{expression}"
    );
    seen.work
}

#[test]
fn a_join_reads_the_labels_of_a_pair_once() {
    let always: Presence = present_in::<{ u32::MAX }>;
    let gaps: Presence = present_in::<0xf0f0_cc35>;
    let holes: Presence = present_in::<0x0f0f_33ca>;
    let left = [("a/l1", always), ("a/l2", always), ("b/l1", always)];
    let stay = [("a/r1", always), ("b/r1", always)];
    let turns = [("a/r1", gaps), ("a/r2", holes), ("b/r1", always)];
    for (expression, right) in [
        ("sum(left - on(job) group_left right)", &stay[..]),
        (
            "sum(left{source=~\".*l1\"} - on(job) group_left(source) right)",
            &stay,
        ),
        ("sum(right - on(job) group_right left)", &stay),
        ("sum(left > bool on(job) group_left right)", &stay),
        ("sum(left{source=~\".*l1\"} / on(job) right)", &stay),
        ("sum(left - on(job) group_left right)", &turns),
        (
            "sum(left{source=~\".*l1\"} - on(job) group_left(source) right)",
            &turns,
        ),
        (
            "sum(left - on(job) group_left fill(7) right{job=\"b\"})",
            &stay,
        ),
        (
            "sum(left{job=\"b\"} - on(job) group_left fill(7) right)",
            &stay,
        ),
        ("sum(left and on(job) right)", &stay),
        ("sum(left{job=\"b\"} or on(job) right)", &stay),
        ("sum(left unless on(job) right{job=\"b\"})", &stay),
    ] {
        let work = |width: usize, steps: i64| {
            let mut provider = partners(&left, right);
            for series in &mut provider.series {
                series.labels[2].1.splice(..0, vec![b'x'; width]);
            }
            work_of(expression, &provider, steps)
        };
        let bytes = |steps| work(4096, steps) - work(64, steps);
        // The rest is a different number of probes in the hash tables.
        assert!(bytes(30).abs_diff(bytes(8)) < 4096, "{expression}");
    }
}

#[test]
fn a_join_copies_no_labels_of_an_operand() {
    let always: Presence = present_in::<{ u32::MAX }>;
    for expression in [
        "sum(left - on(job) group_left right)",
        "sum(left and on(job) right)",
        "sum(max_over_time(left[2s]) - on(job) group_left right)",
        "sum(left - on(job) sum by (job) (right))",
    ] {
        // Only a row without a partner has the long label.
        let work = |width: usize| {
            let mut provider = partners(
                &[("a/l1", always), ("b/l1", always)],
                &[("a/r1", always), ("c/r1", always)],
            );
            provider.series[1].labels[2].1 = vec![b'x'; width];
            work_of(expression, &provider, 4)
        };
        // The search for series reads the label once.
        assert!(work(4096) - work(64) < 4096, "{expression}");
    }
}

/// `x and x` gives the rows of `x`. Some operators make the labels of their rows only when they are asked for.
#[test]
fn a_join_reads_the_labels_of_every_kind_of_operand() {
    let always: Presence = present_in::<{ u32::MAX }>;
    let gaps: Presence = present_in::<0xf0f0_cc35>;
    let provider = partners(
        &[("a/l1", always), ("a/l2", gaps), ("b/l1", rising)],
        &[("a/r1", gaps), ("b/r1", always)],
    );
    for operand in [
        "left",
        "-left",
        "sum by (job) (left)",
        "max by (job) (-left)",
        "topk(2, left)",
        "quantile by (job) (0.5, left)",
        "count_values(\"value\", left)",
        "label_replace(left, \"new\", \"$1\", \"source\", \"(.).*\")",
        "-label_replace(left, \"job\", \"c\", \"job\", \"b\")",
        "label_replace(sum by (job) (left), \"__name__\", \"sum\", \"\", \"\")",
        "max_over_time(left[3s])",
        "last_over_time(left[3s:1s])",
        "max_over_time((-left)[3s:1s])",
        "(left or right)",
        "(left - ignoring(source) group_left() max without (source) (right))",
        "vector(1)",
        "absent(nosuch)",
        "info(left)",
    ] {
        for delayed_name_removal in [false, true] {
            let options = EngineOptions {
                delayed_name_removal,
                parser: ParserOptions {
                    experimental_functions: true,
                    ..ParserOptions::default()
                },
                ..EngineOptions::default()
            };
            let rows = |expression: String| {
                let query =
                    CompiledQuery::compile(expression.as_bytes(), options, &Control::default())
                        .unwrap();
                let (answer, _) = collect(&query, &provider, range(1000, 32000, 1000));
                provider.assert_closed();
                let mut rows: Vec<_> = answer
                    .series
                    .iter()
                    .map(|series| (format!("{:?}", series.labels), floats(series)))
                    .collect();
                rows.sort();
                rows
            };
            let expected = rows(operand.to_owned());
            assert!(!expected.is_empty(), "{operand}");
            assert_eq!(
                rows(format!("{operand} and {operand}")),
                expected,
                "{operand}"
            );
        }
    }
}

/// The answer over the 32 steps, each series with its labels but the name of the metric, and its number of points.
fn labels_and_points(expression: &str, provider: &FixtureProvider) -> Vec<(String, usize)> {
    let options = EngineOptions {
        parser: ParserOptions {
            binop_fill_modifiers: true,
            ..ParserOptions::default()
        },
        ..EngineOptions::default()
    };
    let query =
        CompiledQuery::compile(expression.as_bytes(), options, &Control::default()).unwrap();
    let (answer, _) = collect(&query, provider, range(1000, 32000, 1000));
    let mut rows: Vec<_> = answer
        .series
        .iter()
        .map(|series| {
            let labels: Vec<_> = series
                .labels
                .0
                .iter()
                .filter(|label| label.name[..] != b"__name__"[..])
                .map(|label| {
                    let value = String::from_utf8_lossy(&label.value);
                    format!("{}={value}", String::from_utf8_lossy(&label.name))
                })
                .collect();
            (labels.join(","), series.points.len())
        })
        .collect();
    rows.sort();
    rows
}

/// Go finds the labels of a pair by the bytes of both label sets, one after the other. Two pairs of rows have the same
/// bytes here, so the second gets the labels of the first, however often it comes back.
#[test]
fn a_pair_with_the_bytes_of_another_keeps_its_labels() {
    // `source` belongs to the left row in the first pair, and to the right row in the second.
    let first: Presence = present_in::<0b0_0001>;
    let second: Presence = present_in::<0b1_1110>;
    let bare: Presence = present_in::<0b0_1001>;
    let labelled: Presence = present_in::<0b1_0110>;
    let mut provider = partners(
        &[("a/x", first), ("a/x", second)],
        &[("a/x", bare), ("a/x", labelled)],
    );
    for index in [1, 2] {
        provider.series[index].labels.pop();
    }
    for series in &mut provider.series {
        series.labels.remove(1);
    }
    assert_eq!(
        labels_and_points(
            "left <= bool on() group_left(source) sum by (source) (right)",
            &provider
        ),
        [(String::new(), 5)]
    );
}

#[test]
fn a_fill_value_has_only_the_labels_of_the_match() {
    let always: Presence = present_in::<{ u32::MAX }>;
    let provider = partners(&[("a/l1", always)], &[("b/r1", always)]);
    for (expression, expected) in [
        (
            "left - on(job) group_left fill(7) right",
            ["job=a,source=l1", "job=b"],
        ),
        (
            "left - on(job) group_left(source) fill(7) right",
            ["job=a", "job=b,source=r1"],
        ),
        (
            "left - on(job) group_right(source) fill(7) right",
            ["job=a,source=l1", "job=b"],
        ),
    ] {
        assert_eq!(
            labels_and_points(expression, &provider),
            expected.map(|labels| (labels.to_owned(), 32)),
            "{expression}"
        );
    }
}

#[test]
fn a_grouped_match_reserves_the_labels_of_its_result() {
    let always: Presence = present_in::<{ u32::MAX }>;
    // Both left rows get the `source` of the right row, and the comparison drops both results.
    let provider = partners(&[("a/l1", always), ("a/l2", always)], &[("a/r1", always)]);
    let expression = "left > on(job) group_left(source) right + 1e9";
    let query = CompiledQuery::compile(
        expression.as_bytes(),
        EngineOptions::default(),
        &Control::default(),
    )
    .unwrap();
    let request = QueryRequest::Instant { time_ms: 1000 };
    let report = query.collect_reported(&provider, request, &Control::default());
    let expected = "multiple matches for labels: grouping labels must ensure unique matches";
    assert!(
        matches!(
            report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(message))) if message == expected
        ),
        "{:?}",
        report.result
    );
}

/// The series without a sample would get a label that is too long. Only a sample makes that an error.
#[test]
fn a_join_passes_over_the_labels_of_a_row_without_a_sample() {
    let always: Presence = present_in::<{ u32::MAX }>;
    let never: Presence = present_in::<0>;
    let mut provider = partners(
        &[("a/l1", never), ("b/l1", always)],
        &[("a/r1", always), ("b/r1", always)],
    );
    let long = crate::model::label_encoding::FIELD_BOUNDARY - 1;
    provider.series[0].labels[2].1 = vec![b'x'; long];
    let joined =
        |input: &str| format!("label_join({input}, \"new\", \"--\", \"source\", \"none\")");
    for operand in [
        joined("left"),
        format!("-{}", joined("left")),
        format!("topk(3, {})", joined("left")),
        joined("sum by (job, source) (left)"),
        joined("max_over_time(left[2s])"),
    ] {
        for (expression, labels) in [
            (format!("{operand} - on(job) right"), "job=b"),
            (
                format!("{operand} and on(job) right"),
                "job=b,new=l1--,source=l1",
            ),
            (
                format!("right - on(job) group_right {operand}"),
                "job=b,new=l1--,source=l1",
            ),
        ] {
            assert_eq!(
                labels_and_points(&expression, &provider),
                [(labels.to_owned(), 32)],
                "{expression}"
            );
        }
    }
}
