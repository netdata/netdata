// SPDX-License-Identifier: GPL-3.0-or-later
//! How much a query still does after its cancellation.
use super::*;

#[test]
fn aggregate_parameter_and_extended_windows_stop_on_later_ticks_when_cancelled() {
    fn p_sample(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float((index * index) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    let request = range(3000, 202_000, 1000);
    for source in [
        format!("quantile(scalar(rate(p[2s] @ 3)) / 10, {body})"),
        format!("topk(scalar(sum_over_time(p[2s] @ 3)), {body})"),
        "sum by (instance) (rate(counter_total[2s] anchored))".to_string(),
        "sum(increase(counter_total[2s] smoothed))".to_string(),
        "sum(changes(counter_total[2s] anchored))".to_string(),
        // Fixed by @: one read of the extended window, then its value on every tick.
        "sum by (instance) (rate(counter_total[50s] anchored @ 100))".to_string(),
        "sum(increase(counter_total[50s] smoothed @ 100))".to_string(),
        "max(changes(counter_total[50s] anchored @ 100))".to_string(),
    ] {
        for page in [1, 17, 1024] {
            let query =
                CompiledQuery::compile(source.as_bytes(), options, &Control::default()).unwrap();
            let mut provider = FixtureProvider::new(400, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            provider.series[2].source.counters = Default::default();
            let complete = query.collect_reported(&provider, request, &Control::default());
            assert!(complete.result.is_ok(), "{source}");
            // A parameter window returns its two samples again on each of the 201 ticks: the
            // provider replays them from its retained pages.
            if source.contains("p[2s]") {
                let returned = provider.series[2]
                    .source
                    .counters
                    .samples_returned
                    .load(Ordering::Relaxed);
                assert!(returned >= 201 * 2, "{source}, page {page}");
            }
            let work = complete.observations.work;
            let samples = complete
                .observations
                .statistics
                .samples
                .total_queryable_samples;
            drop(complete);
            // Most of the work is the 200 ticks after the first, so the cancellation lands there.
            for remaining in [work / 2, work * 3 / 4] {
                let control = Control::default();
                let account = QueryAccounting::default();
                let report = crate::testing::test_storage::interrupt_after_work(
                    &account,
                    &control,
                    remaining,
                    || query.collect_reported_in(&provider, request, &control, &account),
                );
                assert!(
                    matches!(
                        &report.result,
                        Err(ExecutionError::Evaluation(
                            EvaluationError::Interrupted(crate::storage::Interrupted::Cancelled)
                                | EvaluationError::Storage(StorageError::Interrupted(
                                    crate::storage::Interrupted::Cancelled
                                ))
                        ))
                    ),
                    "{source}, page {page}"
                );
                // Some ticks completed, and the rest did not run.
                let reached = report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples;
                assert!(0 < reached && reached < samples, "{source}, page {page}");
                provider.assert_closed();
            }
        }
    }
}

// The engine looks at the control in few places (`CONTROL_POLLING.md`). What bounds the time a cancelled
// query goes on is the work between two of them: some units for each of 1,024 points of a window, or some
// hundred for each series in one pass over all of them. The test storage's own checks do not count.
const WORK_PER_STRIDE: u64 = 8 * 1024;
const WORK_PER_SERIES: u64 = 400;

const SHAPES: &[&str] = &[
    r#"counter_total"#,
    r#"sum(counter_total)"#,
    r#"sum by (instance) (counter_total)"#,
    r#"count_values("v", counter_total)"#,
    r#"count_values by (instance) ("v", counter_total)"#,
    r#"topk(5, counter_total)"#,
    r#"topk by (instance) (5, counter_total)"#,
    r#"quantile(0.5, counter_total)"#,
    r#"quantile by (instance) (0.5, counter_total)"#,
    r#"sort(counter_total)"#,
    r#"sort_desc(counter_total)"#,
    r#"sort_by_label(counter_total, "instance")"#,
    r#"label_replace(counter_total, "x", "$1", "instance", "(.*)")"#,
    r#"label_join(counter_total, "x", ",", "instance", "job")"#,
    r#"counter_total * on(instance) counter_total"#,
    r#"counter_total * ignoring(foo) group_left counter_total"#,
    r#"counter_total and counter_total"#,
    r#"counter_total or counter_total"#,
    r#"counter_total unless counter_total"#,
    r#"counter_total * 2"#,
    r#"-counter_total"#,
    r#"abs(counter_total)"#,
    r#"absent(counter_total)"#,
    r#"scalar(counter_total)"#,
    r#"vector(1)"#,
    r#"timestamp(counter_total)"#,
    r#"rate(counter_total[5s])"#,
    r#"sum(rate(counter_total[5s]))"#,
    r#"quantile_over_time(0.5, counter_total[20s])"#,
    r#"mad_over_time(counter_total[20s])"#,
    r#"max_over_time(counter_total[5s])"#,
    r#"avg_over_time(counter_total[39s])"#,
    r#"max_over_time((counter_total * 2)[5s:1s])"#,
    r#"sum_over_time(sum(counter_total)[5s:1s])"#,
    r#"limitk(5, counter_total)"#,
    r#"limit_ratio(0.5, counter_total)"#,
    r#"stddev(counter_total)"#,
    r#"predict_linear(counter_total[5s], 1)"#,
    r#"double_exponential_smoothing(counter_total[5s], 0.5, 0.5)"#,
    r#"sum(counter_total) by (instance) / sum(counter_total) by (instance)"#,
    r#"histogram_quantile(0.5, counter_total)"#,
    r#"info(counter_total)"#,
    r#"changes(counter_total[5s])"#,
    r#"resets(counter_total[39s])"#,
    r#"absent_over_time(counter_total[5s])"#,
];

fn dense_point(index: usize) -> Sample {
    Sample {
        time_ms: index as i64,
        start_time_ms: 0,
        value: SampleValue::Float(index as f64),
    }
}

/// The largest work charged after a cancellation, over landing points spread over the query.
fn cancellation_overshoot(
    query: &CompiledQuery,
    provider: &FixtureProvider,
    request: QueryRequest,
    landings: u64,
) -> u64 {
    cancellation_overshoot_with(provider, landings, |control, account| {
        query.collect_reported_in(provider, request, control, account)
    })
}

/// The same measure for any way of running the query, such as through a particular sink.
fn cancellation_overshoot_with<T>(
    provider: &FixtureProvider,
    landings: u64,
    run: impl Fn(&Control, &QueryAccounting) -> ExecutionReport<T>,
) -> u64 {
    let complete = run(&Control::default(), &QueryAccounting::default());
    assert!(complete.result.is_ok(), "{:?}", complete.result.err());
    let total = complete.observations.work;
    drop(complete);
    provider.assert_closed();
    let mut worst = 0;
    for landing in 1..=landings {
        let remaining = (total * landing / (landings + 1)).max(1);
        let control = Control::default();
        let account = QueryAccounting::default();
        let (report, after) =
            crate::testing::test_storage::interrupt_after_units(&control, remaining, || {
                run(&control, &account)
            });
        assert!(
            matches!(
                &report.result,
                Err(ExecutionError::Evaluation(
                    EvaluationError::Interrupted(crate::storage::Interrupted::Cancelled)
                        | EvaluationError::Storage(StorageError::Interrupted(
                            crate::storage::Interrupted::Cancelled
                        ))
                ))
            ),
            "landing at {remaining} of {total}: {:?}",
            report.result.as_ref().err()
        );
        provider.assert_closed();
        drop(report);
        worst = worst.max(after.expect("the cancellation landed"));
    }
    worst
}

fn dense_provider(points: usize, series: usize) -> FixtureProvider {
    let mut provider = FixtureProvider::new(points, points, series);
    for series in &mut provider.series {
        series.source.sample = dense_point;
    }
    provider
}

#[test]
fn computed_window_replay_observes_cancellation_inside_the_window() {
    let mut provider = dense_provider(8_000, 3);
    provider.series[2].labels[0].1 = b"p".to_vec();
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    for source in [
        format!("quantile(scalar(sum_over_time(p[7s:1ms] @ 7.99)) / 1e12, {body})"),
        format!("quantile(scalar(rate(p[7s:1ms] @ 7.99)) / 1e3, {body})"),
    ] {
        let query = CompiledQuery::compile(
            source.as_bytes(),
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
        let worst = cancellation_overshoot(&query, &provider, range(8_000, 9_000, 1000), 16);
        assert!(worst <= WORK_PER_STRIDE, "{source}: {worst}");
    }
}

#[test]
fn aggregated_window_routes_observe_cancellation_inside_a_member_window() {
    let provider = dense_provider(40_000, 2);
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    for source in [
        "sum(rate(counter_total[39s] anchored @ 39.99))",
        "sum(rate(counter_total[39s] @ 39.99))",
        "sum(quantile_over_time(0.5, counter_total[39s]))",
    ] {
        let query =
            CompiledQuery::compile(source.as_bytes(), options, &Control::default()).unwrap();
        let worst = cancellation_overshoot(&query, &provider, range(40_000, 42_000, 1000), 64);
        assert!(worst <= WORK_PER_STRIDE, "{source}: {worst}");
    }
}

#[test]
fn changing_stored_window_observes_cancellation_inside_a_member_window() {
    // Re-evaluated at every tick over the matrix read at the first tick.
    let provider = dense_provider(40_000, 2);
    let source = "sum(predict_linear(counter_total[39s] @ 39.99, 1))";
    let query = CompiledQuery::compile(
        source.as_bytes(),
        EngineOptions::default(),
        &Control::default(),
    )
    .unwrap();
    let worst = cancellation_overshoot(&query, &provider, range(40_000, 44_000, 1000), 64);
    assert!(worst <= WORK_PER_STRIDE, "{source}: {worst}");
}

#[test]
fn range_steps_over_many_members_observe_cancellation_inside_a_step() {
    // Every member's page is resident after the first step; later steps load no page.
    let provider = FixtureProvider::new(8, 8, 4000);
    for source in [
        "sum(counter_total)",
        "counter_total * 2",
        "topk(5, counter_total)",
    ] {
        let query = CompiledQuery::compile(
            source.as_bytes(),
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
        // The sort of a collected result has no check, so this needs a sink that does no work.
        let request = range(1000, 8000, 1000);
        let worst = cancellation_overshoot_with(&provider, 64, |control, account| {
            let mut sink = Transaction::default();
            query.execute_reported_in(&provider, request, control, &mut sink, account)
        });
        assert!(worst <= 4000 * WORK_PER_SERIES, "{source}: {worst}");
    }
}

#[test]
fn half_interval_range_steps_observe_cancellation_inside_a_step_without_points() {
    // Samples every second and steps every half second: at every other step no member delivers
    // a point, and each member re-uses the point it holds.
    let provider = FixtureProvider::new(8, 8, 4000);
    let request = range(1000, 8000, 500);
    for source in ["counter_total", "sum(counter_total)"] {
        let query = CompiledQuery::compile(
            source.as_bytes(),
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
        let worst = cancellation_overshoot_with(&provider, 64, |control, account| {
            let mut sink = Transaction::default();
            query.execute_reported_in(&provider, request, control, &mut sink, account)
        });
        assert!(worst <= 4000 * WORK_PER_SERIES, "{source}: {worst}");
    }
}

#[test]
fn window_quantile_sort_observes_cancellation_inside_the_sort() {
    // Equal values with different bits (signed zeros) send the exact quantile to its RAM sort,
    // which runs after the window's last replayed point.
    fn signed_zero_point(index: usize) -> Sample {
        Sample {
            time_ms: index as i64,
            start_time_ms: 0,
            value: SampleValue::Float([-1.0, -0.0, 0.0, 1.0][index % 4]),
        }
    }

    let mut provider = FixtureProvider::new(20_000, 20_000, 1);
    provider.series[0].source.sample = signed_zero_point;
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    for source in [
        "quantile_over_time(0.5, counter_total[20s])",
        "mad_over_time(counter_total[20s])",
    ] {
        let query =
            CompiledQuery::compile(source.as_bytes(), options, &Control::default()).unwrap();
        let worst = cancellation_overshoot(
            &query,
            &provider,
            QueryRequest::Instant { time_ms: 19_999 },
            32,
        );
        assert!(worst <= WORK_PER_STRIDE, "{source}: {worst}");
    }
}

#[test]
fn no_operator_works_long_without_a_check() {
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    options.parser.extended_range_selectors = true;
    for (provider, request, bound) in [
        (
            FixtureProvider::new(8, 8, 1000),
            range(1000, 8000, 1000),
            1000 * WORK_PER_SERIES,
        ),
        (
            dense_provider(40_000, 2),
            range(38_000, 40_000, 1000),
            WORK_PER_STRIDE,
        ),
    ] {
        for source in SHAPES {
            let query =
                CompiledQuery::compile(source.as_bytes(), options, &Control::default()).unwrap();
            let account = QueryAccounting::default();
            let control = Control::default();
            let (report, longest) = crate::testing::test_storage::longest_stretch(|| {
                let mut sink = Transaction::default();
                query.execute_reported_in(&provider, request, &control, &mut sink, &account)
            });
            assert!(report.result.is_ok(), "{source}: {:?}", report.result.err());
            assert!(longest <= bound, "{source}: {longest}");
            provider.assert_closed();
        }
    }
}

#[test]
fn every_operator_closes_its_series_when_the_query_fails() {
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    let request = range(3000, 8000, 1000);
    for delayed in [false, true] {
        options.delayed_name_removal = delayed;
        for page_size in [1, 17] {
            for source in SHAPES.iter().filter(|source| **source != "vector(1)") {
                let query = CompiledQuery::compile(source.as_bytes(), options, &Control::default())
                    .unwrap();
                for stopped in [false, true] {
                    // The read of the last sample of the last series, or of its only page.
                    let page = Some(7 / page_size);
                    let mut provider = FixtureProvider::new(8, page_size, 4);
                    let series = &mut provider.series[3].source;
                    if stopped {
                        series.cancel_position = page;
                    } else {
                        series.fail_position = page;
                    }
                    let report = query.collect_reported(&provider, request, &Control::default());
                    assert!(
                        match &report.result {
                            Err(ExecutionError::Evaluation(
                                EvaluationError::Interrupted(_)
                                | EvaluationError::Storage(StorageError::Interrupted(_)),
                            )) => stopped,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(_),
                            ))) => !stopped,
                            _ => false,
                        },
                        "{source}: {:?}",
                        report.result.as_ref().err()
                    );
                    provider.assert_closed();
                }
                if delayed {
                    continue;
                }

                let provider = FixtureProvider::new(8, page_size, 4);
                for (fail_on_chunk, expected) in [(true, "chunk"), (false, "commit")] {
                    let mut sink = Transaction {
                        fail_on_chunk,
                        fail_on_commit: true,
                        ..Transaction::default()
                    };
                    let control = Control::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    // An operator without a result fails only at the end.
                    let expected = if sink.points == 0 { "commit" } else { expected };
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Sink(bytes))
                            if &**bytes == expected.as_bytes()),
                        "{source}: {:?}",
                        report.result.as_ref().err()
                    );
                    provider.assert_closed();
                }
            }
        }
    }
}

/// The steps check even if they have no value, and so do the windows that one point is folded into.
#[test]
fn many_steps_do_not_work_long_without_a_check() {
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    // Three seeds that each fill 20,000 windows at the first step.
    let sparse = FixtureProvider::new(8, 8, 3);
    // 2,000 points at the first step, each in up to 2,000 windows.
    let dense = dense_provider(4_000, 1);
    for (provider, request, source) in [
        (&sparse, range(1, 20_000, 1), "vector(0) > 1"),
        (
            &sparse,
            range(1, 20_000, 1),
            "rate(counter_total[5s] anchored)",
        ),
        (
            &sparse,
            range(1, 20_000, 1),
            "rate(counter_total[5s] smoothed)",
        ),
        (
            &sparse,
            range(1, 20_000, 1),
            "changes(counter_total[5s] anchored)",
        ),
        (
            &dense,
            range(2_000, 4_000, 1),
            "sum_over_time(counter_total[2s])",
        ),
        (&dense, range(2_000, 4_000, 1), "deriv(counter_total[2s])"),
        (
            &dense,
            range(2_000, 4_000, 1),
            "rate(counter_total[2s] anchored)",
        ),
        (
            &dense,
            range(2_000, 4_000, 1),
            "changes(counter_total[2s] anchored)",
        ),
    ] {
        let query =
            CompiledQuery::compile(source.as_bytes(), options, &Control::default()).unwrap();
        let account = QueryAccounting::default();
        let control = Control::default();
        let (report, longest) = crate::testing::test_storage::longest_stretch(|| {
            query.collect_reported_in(provider, request, &control, &account)
        });
        assert!(report.result.is_ok(), "{source}: {:?}", report.result.err());
        // At most the windows of one point, and the points of one stride.
        assert!(longest <= 24_000, "{source}: {longest}");
        drop(report);
        provider.assert_closed();
    }
}

fn checks_of(source: &str, provider: &FixtureProvider, request: QueryRequest) -> u64 {
    let query = CompiledQuery::compile(
        source.as_bytes(),
        EngineOptions::default(),
        &Control::default(),
    )
    .unwrap();
    let (control, account) = (Control::default(), QueryAccounting::default());
    let (report, checks) = crate::testing::test_storage::control_checks(|| {
        query.collect_reported_in(provider, request, &control, &account)
    });
    assert!(report.result.is_ok(), "{source}: {:?}", report.result.err());
    checks
}

/// What follows the last step counts no work, so the test counts the checks.
#[test]
fn a_chain_of_operators_checks_for_each_operand_while_it_finishes() {
    let checks = |operands: usize| {
        let source = vec!["counter_total"; operands].join(" + ");
        let request = QueryRequest::Instant { time_ms: 8000 };
        checks_of(&source, &FixtureProvider::new(8, 8, 0), request)
    };
    // Each operand adds 7 checks before the end, and at least one at the end.
    let (short, long) = (checks(100), checks(200));
    assert!(long - short >= 800, "{short} {long}");
}
