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
            let engine = Engine::default();
            let query = engine
                .compile(source.as_bytes(), options, &Control::default())
                .unwrap();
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
                let account = engine.accounting.query();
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
                drop(report);
                account.snapshot().assert_memory_released();
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

// Cancellation must be observed inside a window replay, an aggregated window or a member loop,
// not only at the next step. One page per series, so the test provider's own page-load poll
// never falls inside these stretches.
const CANCELLATION_OVERSHOOT_BOUND: u64 = 1024;

fn dense_point(index: usize) -> Sample {
    Sample {
        time_ms: index as i64,
        start_time_ms: 0,
        value: SampleValue::Float(index as f64),
    }
}

/// The largest work charged after a cancellation, over landing points spread over the query.
fn cancellation_overshoot(
    engine: &Engine,
    query: &CompiledQuery,
    provider: &FixtureProvider,
    request: QueryRequest,
    landings: u64,
) -> u64 {
    cancellation_overshoot_with(engine, provider, landings, |control, account| {
        query.collect_reported_in(provider, request, control, account)
    })
}

/// The same measure for any way of running the query, such as through a particular sink.
fn cancellation_overshoot_with<T>(
    engine: &Engine,
    provider: &FixtureProvider,
    landings: u64,
    run: impl Fn(&Control, &QueryAccounting) -> ExecutionReport<T>,
) -> u64 {
    let complete = run(&Control::default(), &engine.accounting.query());
    assert!(complete.result.is_ok(), "{:?}", complete.result.err());
    let total = complete.observations.work;
    drop(complete);
    provider.assert_closed();
    let mut worst = 0;
    for landing in 1..=landings {
        let remaining = (total * landing / (landings + 1)).max(1);
        let control = Control::default();
        let account = engine.accounting.query();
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
        account.snapshot().assert_memory_released();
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
    let engine = Engine::default();
    let mut provider = dense_provider(8_000, 3);
    provider.series[2].labels[0].1 = b"p".to_vec();
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    for source in [
        format!("quantile(scalar(sum_over_time(p[7s:1ms] @ 7.99)) / 1e12, {body})"),
        format!("quantile(scalar(rate(p[7s:1ms] @ 7.99)) / 1e3, {body})"),
    ] {
        let query = engine
            .compile(
                source.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let worst =
            cancellation_overshoot(&engine, &query, &provider, range(8_000, 9_000, 1000), 16);
        assert!(worst <= CANCELLATION_OVERSHOOT_BOUND, "{source}: {worst}");
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn aggregated_window_routes_observe_cancellation_inside_a_member_window() {
    let engine = Engine::default();
    let provider = dense_provider(40_000, 2);
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    for source in [
        "sum(rate(counter_total[39s] anchored @ 39.99))",
        "sum(rate(counter_total[39s] @ 39.99))",
        "sum(quantile_over_time(0.5, counter_total[39s]))",
    ] {
        let query = engine
            .compile(source.as_bytes(), options, &Control::default())
            .unwrap();
        let worst =
            cancellation_overshoot(&engine, &query, &provider, range(40_000, 42_000, 1000), 64);
        assert!(worst <= CANCELLATION_OVERSHOOT_BOUND, "{source}: {worst}");
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn changing_stored_window_observes_cancellation_inside_a_member_window() {
    let engine = Engine::default();
    // Re-evaluated at every tick over the matrix read at the first tick.
    let provider = dense_provider(40_000, 2);
    let source = "sum(predict_linear(counter_total[39s] @ 39.99, 1))";
    let query = engine
        .compile(
            source.as_bytes(),
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let worst = cancellation_overshoot(&engine, &query, &provider, range(40_000, 44_000, 1000), 64);
    assert!(worst <= CANCELLATION_OVERSHOOT_BOUND, "{source}: {worst}");
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn range_steps_over_many_members_observe_cancellation_inside_a_step() {
    let engine = Engine::default();
    // Every member's page is resident after the first step; later steps load no page.
    let provider = FixtureProvider::new(8, 8, 4000);
    for source in [
        "sum(counter_total)",
        "counter_total * 2",
        "topk(5, counter_total)",
    ] {
        let query = engine
            .compile(
                source.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let worst = cancellation_overshoot(&engine, &query, &provider, range(1000, 8000, 1000), 64);
        assert!(worst <= CANCELLATION_OVERSHOOT_BOUND, "{source}: {worst}");
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn half_interval_range_steps_observe_cancellation_inside_a_step_without_points() {
    let engine = Engine::default();
    // Samples every second and steps every half second: at every other step no member delivers
    // a point, and each member re-uses the point it holds.
    let provider = FixtureProvider::new(8, 8, 4000);
    let request = range(1000, 8000, 500);
    for source in ["counter_total", "sum(counter_total)"] {
        let query = engine
            .compile(
                source.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        // The collecting sink checks at each point it stores, which would hide the gap; this
        // sink does no work per point, as a streaming C consumer.
        let worst = cancellation_overshoot_with(&engine, &provider, 64, |control, account| {
            let mut sink = Transaction::default();
            query.execute_reported_in(&provider, request, control, &mut sink, account)
        });
        assert!(worst <= CANCELLATION_OVERSHOOT_BOUND, "{source}: {worst}");
    }
    engine.accounting.snapshot().assert_memory_released();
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
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(20_000, 20_000, 1);
    provider.series[0].source.sample = signed_zero_point;
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    for source in [
        "quantile_over_time(0.5, counter_total[20s])",
        "mad_over_time(counter_total[20s])",
    ] {
        let query = engine
            .compile(source.as_bytes(), options, &Control::default())
            .unwrap();
        let worst = cancellation_overshoot(
            &engine,
            &query,
            &provider,
            QueryRequest::Instant { time_ms: 19_999 },
            32,
        );
        assert!(worst <= CANCELLATION_OVERSHOOT_BOUND, "{source}: {worst}");
    }
    engine.accounting.snapshot().assert_memory_released();
}
