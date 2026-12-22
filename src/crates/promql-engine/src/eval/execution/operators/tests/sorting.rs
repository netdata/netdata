// SPDX-License-Identifier: GPL-3.0-or-later
//! sort(), sort_by_label() and their kin.
use super::*;

#[test]
fn label_sort_orders_the_current_vector_by_effective_labels_and_keeps_histograms() {
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    let mut provider = binary_provider(1, 1, &[b"m", b"m", b"m"]);
    for (member, (instance, job)) in
        provider
            .series
            .iter_mut()
            .zip([("n10", "b"), ("n2", "z"), ("n2", "a")])
    {
        member.labels = vec![
            (b"__name__".to_vec(), b"m".to_vec()),
            (b"instance".to_vec(), instance.as_bytes().to_vec()),
            (b"job".to_vec(), job.as_bytes().to_vec()),
        ];
    }
    provider.series[0].source.sample = zero_histogram;
    let jobs = |answer: &CollectedResult| -> Vec<u8> {
        answer
            .series
            .iter()
            .map(|series| {
                let job = &series
                    .labels
                    .0
                    .iter()
                    .find(|l| &*l.name == b"job")
                    .unwrap()
                    .value;
                assert_eq!(
                    matches!(series.points[0].value, OwnedValue::Histogram(_)),
                    &**job == b"b"
                );
                job[0]
            })
            .collect()
    };
    for delayed in [false, true] {
        options.delayed_name_removal = delayed;
        // Natural order puts n2 first. Equal arguments fall back to the full label set.
        for (expr, expected) in [
            (r#"sort_by_label(m, ("instance"))"#, b"azb"),
            (r#"sort_by_label_desc(m, "instance", "job")"#, b"bza"),
            ("sort_by_label(m)", b"baz"),
            (r#"sort_by_label_desc(m, "missing")"#, b"zab"),
            (
                r#"sort_by_label(label_replace(m,"k","$1","job","(.*)"), "k")"#,
                b"abz",
            ),
        ] {
            let query = engine.compile(expr.as_bytes(), options, &control).unwrap();
            let (answer, _, account) =
                collect_with_account(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
            assert_eq!(&jobs(&answer), expected, "{expr}");
            assert!(answer.annotations.is_empty());
            drop((answer, query));
            account.snapshot().assert_memory_released();
        }
    }
    let query = engine
        .compile(br#"sort_by_label(m, "instance")"#, options, &control)
        .unwrap();
    let (answer, _, account) = collect_with_account(&query, &provider, range(1_000, 2_000, 1_000));
    // The range result is sorted by the full labels, starting with n10, on publication.
    assert_eq!(jobs(&answer), b"baz");
    assert!(answer.series.iter().all(|series| series.points.len() == 2));
    assert_eq!(
        answer
            .annotations
            .iter()
            .filter(|n| n.kind == AnnotationKind::SortInRangeQuery)
            .count(),
        1
    );
    drop((answer, query));
    account.snapshot().assert_memory_released();
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn label_sort_reads_an_empty_label_name_as_empty() {
    // `histogram_quantiles(m, "", ...)` writes a label named "". Go's `Labels.Get("")` returns ""
    // without looking (labels_stringlabels.go 192-195), so sort_by_label compares the next
    // argument and then the full labels. m{instance="i0"|"i1",le="1"|"2"|"+Inf"} is 1, 2, 4 at
    // 1s to 3s. Expected order and values: Prometheus v0.315.0 through the oracle.
    const ONE: u64 = 0x3ff0_0000_0000_0000;
    const TWO: u64 = 0x4000_0000_0000_0000;
    fn le_one(index: usize) -> Sample {
        float_sample(index, 1.0)
    }
    fn le_two(index: usize) -> Sample {
        float_sample(index, 2.0)
    }
    fn le_inf(index: usize) -> Sample {
        float_sample(index, 4.0)
    }
    fn float_sample(index: usize, value: f64) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    let quantiles = r#"histogram_quantiles(m, "", .25, .75)"#;
    let low = |instance| {
        (
            vec!["=0.25".to_string(), format!("instance={instance}")],
            ONE,
        )
    };
    let high = |instance| {
        (
            vec!["=0.75".to_string(), format!("instance={instance}")],
            TWO,
        )
    };
    let cases = [
        (
            format!(r#"sort_by_label({quantiles}, "", "instance")"#),
            [low("i0"), high("i0"), low("i1"), high("i1")],
        ),
        (
            format!(r#"sort_by_label_desc({quantiles}, "", "instance")"#),
            [high("i1"), low("i1"), high("i0"), low("i0")],
        ),
    ];
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(3, page, 6);
        let buckets = [
            (&b"1"[..], le_one as fn(usize) -> Sample),
            (b"2", le_two),
            (b"+Inf", le_inf),
        ];
        for (series, (instance, (le, sample))) in provider.series.iter_mut().zip(
            ["i0", "i1"]
                .into_iter()
                .flat_map(|instance| buckets.map(|bucket| (instance, bucket))),
        ) {
            series.labels = vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (b"instance".to_vec(), instance.as_bytes().to_vec()),
                (b"le".to_vec(), le.to_vec()),
            ];
            series.source.sample = sample;
        }
        for (source, expected) in &cases {
            let query = engine
                .compile(source.as_bytes(), options, &control)
                .unwrap();
            let (answer, _, account) =
                collect_with_account(&query, &provider, QueryRequest::Instant { time_ms: 3000 });
            let rows: Vec<_> = answer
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
            let expected: Vec<_> = expected
                .iter()
                .map(|(labels, value)| (labels.clone(), vec![(3000, *value)]))
                .collect();
            assert_eq!(rows, expected, "{source}/{page}");
            drop((answer, query));
            account.snapshot().assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn empty_range_sort_warns_at_each_call_site() {
    let control = Control::default();
    let engine = Engine::default();
    let provider = FixtureProvider::new(0, 1, 0);
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    // Prometheus range_queries.test:109–122 places the warning on the sort call.
    for (expression, call_start) in [
        ("sort(series)", 0),
        ("sort_desc(series)", 0),
        ("sort_by_label(series)", 0),
        ("sort_by_label_desc(series)", 0),
        ("sum(sort(series))", 4),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options, &control)
            .unwrap();
        let span = crate::frontend::Span {
            start: call_start,
            end: expression.find(')').unwrap() + 1,
        };
        for request in [
            QueryRequest::Instant { time_ms: 1000 },
            range(1000, 2000, 1000),
        ] {
            let (answer, cost, account) = collect_with_account(&query, &provider, request);
            assert!(answer.series.is_empty(), "{expression}");
            let expected = matches!(request, QueryRequest::Range { .. }).then_some((
                AnnotationKind::SortInRangeQuery,
                crate::model::annotations::Severity::Warning,
                Some(span),
            ));
            let first = answer
                .annotations
                .get(0)
                .map(|n| (n.kind, n.severity, n.span));
            assert_eq!(first, expected, "{expression}");
            assert!(answer.annotations.get(1).is_none(), "{expression}");
            let stats = cost.statistics.samples;
            assert_eq!((stats.total_queryable_samples, stats.samples_read), (0, 0));
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn vector_sort_warns_on_its_local_clock() {
    let engine = Engine::default();
    let control = Control::default();
    let provider = FixtureProvider::new(2, 1, 1);
    for (expression, request, notes) in [
        ("sort(counter_total @ 1)", range(1000, 3000, 1000), 0),
        ("sort(counter_total)", range(1000, 3000, 1000), 1),
        (
            "sum_over_time((sort(counter_total))[3s:1s])",
            QueryRequest::Instant { time_ms: 3000 },
            1,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, _) = collect(&query, &provider, request);
        assert_eq!(
            answer
                .annotations
                .iter()
                .filter(|n| n.kind == AnnotationKind::SortInRangeQuery)
                .count(),
            notes,
            "{expression}"
        );
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn vector_sort_credits_histograms_held_for_the_next_lookup() {
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = native_counter;
    let query = engine
        .compile(b"sort(counter_total)", EngineOptions::default(), &control)
        .unwrap();
    let (answer, work) = collect(&query, &provider, range(1000, 2000, 1000));
    assert!(answer.series.is_empty());
    // Each lookup selects the same header-only 11-unit histogram before sort discards it.
    assert_eq!(work.statistics.samples.total_queryable_samples, 22);
    assert_eq!(work.statistics.samples.samples_read, 11);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn graph_composes_sort_absence_and_scalar_over_storage() {
    let control = Control::default();
    let engine = Engine::default();
    let p = FixtureProvider::new(12, 1, 1);
    // Seven request ticks. Every rate window has live points, and each selector
    // produces one positive float. An absent series emits one at each tick.
    for (expression, count) in [
        ("sort(rate(counter_total[4s]))", 7),
        ("abs(absent_over_time(counter_total[4s]))", 0),
        ("abs(absent_over_time(missing[4s]))", 7),
        ("scalar(counter_total) > bool 0", 7),
    ] {
        let q = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut sink = Transaction::default();
        q.execute_reported(&p, range(4000, 10_000, 1000), &control, &mut sink)
            .result
            .unwrap();
        assert_eq!(
            (sink.points, sink.commits, sink.aborts),
            (count, 1, 0),
            "{expression}"
        );
    }
}

#[test]
fn projected_alias_error_waits_for_the_range_input() {
    let control = Control::default();
    let query = Engine::default()
        .compile(
            br#"ceil({__name__=~"a|b"})"#,
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    for late_failure in [false, true] {
        let mut provider = binary_provider(6, 1, &[b"a", b"b"]);
        provider.series[1].labels[1].1 = provider.series[0].labels[1].1.clone();
        if late_failure {
            provider.series[1].source.fail_page = Some(3);
        }
        let mut sink = Transaction::default();
        let report =
            query.execute_reported(&provider, range(1000, 6000, 1000), &control, &mut sink);
        match report.result {
            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(
                message,
            )))) if late_failure => {
                assert_eq!(&*message, b"injected page failure");
            }
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                "vector cannot contain metrics with the same labelset",
            ))) if !late_failure => {}
            other => panic!("late failure {late_failure}: {other:?}"),
        }
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
    }
}

#[test]
fn sparse_rate_aborts_late_failures_once() {
    let request = range(4000, 10_000, 1000);
    let engine = Engine::default();
    let control = Control::default();
    let mut p = FixtureProvider::new(12, 1, 1);
    let fold = engine
        .compile(
            b"rate(counter_total[4s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let (answer, cost) = collect(&fold, &p, range(4000, 40_000, 10_000));
    let [row] = &answer.series[..] else {
        panic!("expected one sparse output row");
    };
    assert!(
        row.labels
            .0
            .iter()
            .map(|l| (&l.name[..], &l.value[..]))
            .eq([(&b"instance"[..], &b"0"[..]), (b"job", b"worker")])
    );
    // The second window contains 11s and 12s, with 1s of left and 0.5s of right extrapolation.
    assert_eq!(
        floats(row),
        [(4000, 1.0_f64.to_bits()), (14_000, 0.625_f64.to_bits())]
    );
    assert!(answer.annotations.is_empty());
    let samples = cost.statistics.samples;
    assert_eq!(
        (samples.total_queryable_samples, samples.samples_read),
        (6, 6)
    );
    assert_eq!(p.counts.scopes_opened.load(Ordering::Relaxed), 1);
    drop(answer);
    cost.assert_memory_released();

    p.series[0].source.fail_position = Some(6);
    let q = engine
        .compile(
            b"abs(rate(counter_total[4s]))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut sink = Transaction::default();
    let report = q.execute_reported(&p, request, &control, &mut sink);
    assert!(
        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message)))) if &message[..] == b"injected page failure")
    );
    assert_eq!(
        (sink.begins, sink.points, sink.commits, sink.aborts),
        (1, 3, 0, 1)
    );
    assert!(report.annotations.is_empty());
    assert_eq!(p.counts.scopes_opened.load(Ordering::Relaxed), 2);
    p.assert_closed();
    report.assert_retained_callback_error_memory();
}
