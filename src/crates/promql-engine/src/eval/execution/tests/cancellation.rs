// SPDX-License-Identifier: GPL-3.0-or-later
//! Cancellation and deadlines: how soon a query stops, and what it releases.
use super::*;

#[test]
fn failed_selection_positions_account_work_without_replacing_provider_error() {
    use crate::storage::{
        ProviderDiagnosticRef, ProviderResources, SelectionRequest, SeriesSelection,
    };
    #[derive(Clone, Copy)]
    struct FailedSelection {
        position: usize,
    }
    impl Provider for FailedSelection {
        type Query<'a> = Self;
        fn open(&self, _: TimeBounds, _: &Control) -> Result<Self, StorageError> {
            Ok(*self)
        }
    }
    impl QueryProvider for FailedSelection {
        type Selection<'a> = Self;
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }
        fn select(&self, _: SelectionRequest<'_>, _: &Control) -> Result<Self, StorageError> {
            Ok(*self)
        }
    }
    impl SeriesSelection for FailedSelection {
        type Owner = crate::storage::TrackResources;
        type Series = crate::testing::test_storage::FixtureHandle<'static>;
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }
        fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError> {
            control.cancellation.cancel();
            Err(StorageError::Provider(b"selection failure".to_vec().into()))
        }
        fn diagnostic_count(&self) -> usize {
            1
        }
        fn diagnostic<R>(
            &self,
            _: usize,
            visit: impl for<'a> FnOnce(ProviderDiagnosticRef<'a>) -> R,
        ) -> R {
            visit(ProviderDiagnosticRef {
                message: b"",
                severity: crate::model::annotations::Severity::Info,
                position: Some(crate::frontend::Span {
                    start: self.position,
                    end: self.position,
                }),
            })
        }
    }
    let engine = Engine::default();
    let source = format!("{}counter_total", " ".repeat(32_768));
    let query = engine
        .compile(
            source.as_bytes(),
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut work = Vec::new();
    for position in [0, 32_768] {
        let control = Control::default();
        let account = query.execution_accounting();
        let report = query.collect_reported_in(
            &FailedSelection { position },
            QueryRequest::Instant { time_ms: 0 },
            &control,
            &account,
        );
        assert!(control.cancellation.cancelled());
        let Err(ExecutionError::Evaluation(EvaluationError::Expansion(error))) = &report.result
        else {
            panic!("the completed selection error must precede cancellation")
        };
        assert_eq!(&**error, b"expanding series: selection failure");
        let note = report
            .annotations
            .iter()
            .next()
            .expect("positioned diagnostic");
        assert!(note.raw_message.is_empty());
        assert_eq!(note.message, format!(" (1:{})", position + 1).as_bytes());
        assert_eq!(note.span.unwrap().start, position);
        work.push(report.observations.work);
        drop(report);
        account.snapshot().assert_memory_released();
    }
    assert!(
        work[1] - work[0] >= 32_768,
        "visited prefix bytes must be charged after a completed error: {work:?}"
    );
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn parenthesis_projection_reports_work_and_observes_cancellation() {
    use crate::storage::Interrupted;
    let engine = Engine::default();
    let control = Control::default();
    let source = format!(
        "sum({}counter_total{})",
        "(".repeat(10_000),
        ")".repeat(10_000)
    );
    let query = engine
        .compile(source.as_bytes(), EngineOptions::default(), &control)
        .unwrap();
    let Expr::Aggregate {
        expression: Some(argument),
        ..
    } = query.expression.arena[query.expression.root].expression
    else {
        panic!("aggregate argument");
    };
    let account = engine.accounting.query();
    let before = account.snapshot().work;
    let result = crate::testing::test_storage::interrupt_during(&account, &control, || {
        let child = query.preprocessing.child(
            &query.expression,
            query.expression.root,
            argument,
            &control,
            &account,
        )?;
        control.check()?;
        Ok(child)
    });
    assert_eq!(result, Err(Interrupted::Cancelled));
    assert!(account.snapshot().work - before < 10_000);
    drop(query);
    account.snapshot().assert_memory_released();
    drop(account);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn cancellation_in_label_callbacks_stops_each_metadata_walk_and_releases_owners() {
    use crate::{storage::Interrupted, testing::test_storage::observe_label_reads};
    const LABELS: usize = 4096;
    for source in [
        &b"counter_total"[..],
        b"counter_total[2s]",
        b"rate(counter_total[2s])",
        b"sum(counter_total)",
        b"scalar(counter_total)",
    ] {
        let mut provider = FixtureProvider::new(2, 1, 1);
        for index in 2..LABELS {
            provider.series[0]
                .labels
                .push((format!("z{index:05}").into_bytes(), b"v".to_vec()));
        }
        let engine = Engine::default();
        let control = Control::default();
        let query = engine.compile(source, options(true), &control).unwrap();
        let mut sink = RecordingSink::default();
        let (result, reads) = observe_label_reads(&control, None, || {
            query.execute(
                &provider,
                QueryRequest::Instant { time_ms: 2000 },
                &control,
                &mut sink,
            )
        });
        result.unwrap();
        assert!(reads >= LABELS);
        provider.assert_closed();
        drop((query, sink));
        engine.accounting.snapshot().assert_memory_released();
        for cancel_at in (2..reads).step_by(provider.series[0].labels.len()) {
            let control = Control::default();
            let query = engine.compile(source, options(true), &control).unwrap();
            let mut sink = RecordingSink::default();
            let (result, observed) = observe_label_reads(&control, Some(cancel_at), || {
                query.execute(
                    &provider,
                    QueryRequest::Instant { time_ms: 2000 },
                    &control,
                    &mut sink,
                )
            });
            let error = result.unwrap_err();
            assert!(matches!(
                error,
                ExecutionError::Evaluation(EvaluationError::Interrupted(Interrupted::Cancelled))
                    | ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Interrupted(Interrupted::Cancelled)
                    ))
            ));
            assert!(sink.begun && sink.aborted && !sink.committed);
            provider.assert_closed();
            drop((error, query, sink));
            engine.accounting.snapshot().assert_memory_released();
            assert_eq!(
                observed,
                cancel_at,
                "{}: cancellation callback must end this walk",
                String::from_utf8_lossy(source)
            );
        }
    }
}

#[test]
fn selection_input_cancellation_and_partial_output_release_all_owners() {
    use crate::testing::test_storage::counter as sample;
    fn native_sample(index: usize) -> crate::testing::samples::Sample {
        let mut point = sample(index);
        point.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram {
                schema: -53,
                count: 3.0,
                sum: 5.0,
                zero_count: 7.0,
                positive_buckets: Some(vec![1.0, 2.0].into()),
                custom_values: Some(vec![1.0].into()),
                ..crate::histogram::FloatHistogram::default()
            },
        );
        point
    }
    for (operator, native) in [
        ("topk", false),
        ("bottomk", false),
        ("limitk", false),
        ("limit_ratio", false),
        ("limitk", true),
        ("limit_ratio", true),
    ] {
        for cancel in [false, true] {
            let mut provider = FixtureProvider::new(1, 1, 8);
            for series in &mut provider.series {
                series.source.sample = if native { native_sample } else { sample };
            }
            let engine = Engine::default();
            let control = Control::default();
            let parameter = if operator == "limit_ratio" { "-1" } else { "8" };
            let source = format!("{operator}({parameter},counter_total)");
            let mut settings = EngineOptions::default();
            settings.parser.experimental_functions = true;
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            let mut sink = RecordingSink {
                fail_after: (!cancel).then_some(2),
                ..RecordingSink::default()
            };
            if cancel {
                // All eight inputs have one sample. Interrupt the last input before ranking.
                provider.series[7].source.cancel_position = Some(0);
            }
            let error = query
                .execute(
                    &provider,
                    QueryRequest::Instant { time_ms: 1000 },
                    &control,
                    &mut sink,
                )
                .unwrap_err();
            if cancel {
                assert_eq!(sink.chunks, 0);
                assert!(matches!(
                    error,
                    ExecutionError::Evaluation(EvaluationError::Interrupted(
                        Interrupted::Cancelled
                    )) | ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Interrupted(Interrupted::Cancelled)
                    ))
                ));
            } else {
                assert!(matches!(error, ExecutionError::Sink(_)));
            }
            assert!(sink.begun && sink.aborted && !sink.committed);
            provider.assert_closed();
            drop((error, query, sink));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn raw_sample_walk_observes_deadline_mid_walk() {
    // One long walk without per-sample clock reads must still stop at an expired deadline.
    let engine = Engine::default();
    let control = Control {
        deadline: Some(std::time::Instant::now() + std::time::Duration::from_millis(2)),
        ..Control::default()
    };
    let provider = FixtureProvider::new(4_000_000, 1024, 1);
    let query = engine
        .compile(
            b"sum_over_time(counter_total[4000000s])",
            options(false),
            &control,
        )
        .unwrap();
    let report = query.collect_reported(
        &provider,
        QueryRequest::Instant {
            time_ms: 4_000_000_000,
        },
        &control,
    );
    assert!(
        matches!(
            report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                Interrupted::Deadline
            ))) | Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Interrupted(Interrupted::Deadline)
            )))
        ),
        "{:?}",
        report.result.as_ref().err()
    );
    assert!(report.observations.samples_fetched < 4_000_000);
    drop(report);
    provider.assert_closed();
}

#[test]
fn raw_sample_walks_amortize_deadline_clock_reads() {
    // Deadline cadence is owned by the walk stride; per-sample sites check cancellation only.
    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(3600);
    for expression in [
        "counter_total",
        "rate(counter_total[2m])",
        "irate(counter_total[2m])",
        "sum(rate(counter_total[2m]))",
        "increase(counter_total[10m])",
        "deriv(counter_total[10m])",
        "avg_over_time(counter_total[10m])",
        "max_over_time(counter_total[10m])",
        "sum_over_time(counter_total[10m])",
        "last_over_time(counter_total[10m])",
        "changes(counter_total[10m])",
        "resets(counter_total[10m])",
        "stddev_over_time(counter_total[10m])",
        "quantile_over_time(0.5, counter_total[10m])",
        "mad_over_time(counter_total[10m])",
        "predict_linear(counter_total[10m], 60)",
        "present_over_time(counter_total[10m])",
        "absent_over_time(counter_total[10m])",
        "timestamp(counter_total)",
    ] {
        let engine = Engine::default();
        let control = Control {
            deadline: Some(deadline),
            ..Control::default()
        };
        let provider = FixtureProvider::new(20_000, 1024, 3);
        let mut engine_options = options(false);
        engine_options.parser.experimental_functions = true;
        let query = engine
            .compile(expression.as_bytes(), engine_options, &control)
            .unwrap();
        crate::storage::clock_reads::take();
        let report = query.collect_reported(
            &provider,
            QueryRequest::Range {
                start_ms: 900_000,
                end_ms: 19_800_000,
                step_ms: 60_000,
            },
            &control,
        );
        let sites = crate::storage::clock_reads::take();
        assert!(report.result.is_ok(), "{expression}");
        let fetched = report.observations.samples_fetched;
        assert!(
            !sites.is_empty() && fetched > 0,
            "{expression}: no observed clock reads"
        );
        // Per-sample sites made about one clock read per fetched sample before the stride.
        for ((file, line), reads) in &sites {
            assert!(
                reads * 4 <= fetched,
                "{expression}: {file}:{line} read the clock {reads} times for {fetched} samples"
            );
        }
        drop(report);
        provider.assert_closed();
    }
}

const CLOCK_SHAPES: [&str; 10] = [
    "counter_total",
    "sum by (job) (rate(counter_total[2m]))",
    "topk(3, counter_total)",
    "quantile by (job) (0.5, counter_total)",
    "counter_total * on(instance) group_left counter_total",
    "count_values(\"v\", counter_total)",
    "sort_desc(counter_total)",
    "label_replace(counter_total, \"x\", \"$1\", \"instance\", \"(.*)\")",
    "quantile_over_time(0.5, counter_total[10m])",
    "sum(rate(counter_total[2m]))",
];

const CLOCK_RANGE: QueryRequest = QueryRequest::Range {
    start_ms: 900_000,
    end_ms: 1_800_000,
    step_ms: 15_000,
};

fn far_deadline() -> Control {
    Control {
        deadline: Some(std::time::Instant::now() + std::time::Duration::from_secs(3600)),
        ..Control::default()
    }
}

fn deadline_interruption(error: &ExecutionError) -> bool {
    matches!(
        error,
        ExecutionError::Evaluation(EvaluationError::Interrupted(Interrupted::Deadline))
            | ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Interrupted(
                Interrupted::Deadline
            )))
    )
}

/// Every reported figure except wall time.
fn reported_figures(
    report: &ExecutionReport<crate::model::result::CollectedResult>,
) -> (String, String) {
    let result = report.result.as_ref().expect("query succeeds");
    let series: Vec<_> = result
        .series
        .iter()
        .map(|series| {
            let points: Vec<_> = series
                .points
                .iter()
                .map(|point| (point.time_ms, float_bits(point)))
                .collect();
            let labels: Vec<_> = series
                .labels
                .0
                .iter()
                .map(|label| (&label.name[..], &label.value[..]))
                .collect();
            format!("{labels:?} {points:?}")
        })
        .collect();
    let observed = &report.observations;
    let figures = format!(
        "{:?} {:?} {:?} {} {} {} {} {}",
        observed.statistics.samples,
        observed.memory,
        observed.cancellation_references,
        observed.provider_calls,
        observed.samples_fetched,
        observed.work,
        observed.output_samples,
        observed.counter_overflowed,
    );
    (format!("{series:?} {:?}", result.scalar), figures)
}

#[test]
fn deadline_clock_budget_keeps_figures_and_bounds_reads_per_check() {
    use crate::storage::{CLOCK_CHECKS, clock_reads};
    for expression in CLOCK_SHAPES {
        let mut figures = Vec::new();
        for deadline in [false, true] {
            let engine = Engine::default();
            let control = if deadline {
                far_deadline()
            } else {
                Control::default()
            };
            let provider = FixtureProvider::new(2_000, 1024, 40);
            let query = engine
                .compile(expression.as_bytes(), options(false), &control)
                .unwrap();
            clock_reads::take_both();
            let report = query.collect_reported(&provider, CLOCK_RANGE, &control);
            let counts = clock_reads::counts();
            figures.push(reported_figures(&report));
            if deadline {
                // Budgeted checks read the clock once per CLOCK_CHECKS, plus once after each scope entry.
                assert!(
                    counts.budgeted_reads
                        <= counts.budgeted.div_ceil(u64::from(CLOCK_CHECKS)) + counts.scopes,
                    "{expression}: {counts:?}"
                );
                let reads = counts.budgeted_reads + counts.unconditional;
                assert!(
                    counts.full() > 0 && reads * 8 <= counts.full(),
                    "{expression}: {reads} clock reads for {counts:?}"
                );
            } else {
                assert_eq!(counts.full(), 0, "{expression}");
            }
            drop(report);
            drop(query);
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(figures[0], figures[1], "{expression}");
    }
}

#[test]
fn deadline_expiring_in_label_comparisons_is_noticed_within_the_clock_budget() {
    use crate::storage::{CLOCK_CHECKS, clock_reads};
    let expression = b"quantile by (job) (0.5, counter_total)";
    let run = |expire: Option<u64>| {
        let engine = Engine::default();
        let control = far_deadline();
        let provider = FixtureProvider::new(2_000, 1024, 40);
        let query = engine
            .compile(expression, options(false), &control)
            .unwrap();
        clock_reads::take_both();
        if let Some(checks) = expire {
            clock_reads::expire_after(checks);
        }
        let report = query.collect_reported(&provider, CLOCK_RANGE, &control);
        let counts = clock_reads::counts();
        let latency = clock_reads::notice_latency();
        let deadline = report.result.as_ref().err().map(deadline_interruption);
        drop(report);
        drop(query);
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
        (counts, latency, deadline)
    };
    let (complete, _, failed) = run(None);
    assert_eq!(failed, None);
    // Most checks of this shape are per-label comparisons that the budget governs.
    assert!(
        complete.budgeted > 10 * complete.unconditional,
        "{complete:?}"
    );
    let mut longest = 0;
    for eighth in 1..8 {
        let at = complete.full() * eighth / 8;
        let (_, latency, deadline) = run(Some(at));
        assert_eq!(deadline, Some(true), "expiry after {at} checks");
        let latency = latency.unwrap();
        assert!(
            (1..=u64::from(CLOCK_CHECKS)).contains(&latency),
            "expiry after {at} checks noticed after {latency}"
        );
        longest = longest.max(latency);
    }
    // The budget is in effect: some expiry waited for a budgeted read.
    assert!(longest > 1);
}

#[test]
fn deadline_expired_before_a_query_or_between_compile_and_execute_is_noticed_at_once() {
    use crate::storage::clock_reads;
    let engine = Engine::default();
    let provider = FixtureProvider::new(2_000, 1024, 4);
    let expired = Control {
        deadline: Some(std::time::Instant::now()),
        ..Control::default()
    };
    assert!(matches!(
        engine.compile(
            b"quantile by (job) (0.5, counter_total)",
            options(false),
            &expired
        ),
        Err(CompileError::Interrupted(Interrupted::Deadline))
    ));
    let control = far_deadline();
    let query = engine
        .compile(
            b"quantile by (job) (0.5, counter_total)",
            options(false),
            &control,
        )
        .unwrap();
    clock_reads::take_both();
    clock_reads::expire_after(0);
    let report = query.collect_reported(&provider, CLOCK_RANGE, &control);
    assert!(
        report.result.as_ref().is_err_and(deadline_interruption),
        "{:?}",
        report.result.as_ref().err()
    );
    // The entry's first full check read the clock.
    assert_eq!(clock_reads::notice_latency(), Some(1));
    assert_eq!(report.observations.samples_fetched, 0);
    drop(report);
    drop(query);
    provider.assert_closed();
    engine.accounting.snapshot().assert_memory_released();
}
