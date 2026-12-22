// SPDX-License-Identifier: GPL-3.0-or-later
//! Accounts, memory and lifetimes: what a query, its results and its failures keep and release.
use super::*;

#[test]
fn accounted_compilation_retains_the_supplied_owner_on_success_and_parse_failure() {
    for source in [b"sum(counter_total)".as_slice(), b"m{bad=~\"(\"}"] {
        let engine = Engine::default();
        let account = engine.accounting.query();
        let outcome = engine.compile_accounted(
            source,
            EngineOptions::default(),
            &Control::default(),
            &account,
        );
        match &outcome {
            Ok(query) => assert_eq!(query.accounting.test_identity(), account.test_identity()),
            Err(CompileError::Parse(errors)) => {
                assert_eq!(
                    errors.context().unwrap().accounting().test_identity(),
                    account.test_identity()
                );
                for error in errors {
                    assert_eq!(
                        error
                            .message
                            .context()
                            .unwrap()
                            .accounting()
                            .test_identity(),
                        account.test_identity()
                    );
                }
            }
            _ => panic!("expected a plan or an ordered parse error"),
        }
        let query_bytes = account.snapshot().memory[MemoryKind::Compiled as usize].current;
        assert!(query_bytes > 0);
        let observed = engine.accounting.snapshot();
        assert_eq!(
            observed.memory[MemoryKind::Compiled as usize].current,
            query_bytes
        );
        assert_eq!(
            observed.memory[MemoryKind::Accounting as usize].current,
            EngineAccounting::allocation_bytes() + QueryAccounting::allocation_bytes()
        );
        drop(outcome);
        account.snapshot().assert_memory_released();
        drop(account);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn provider_failure_retains_capacity_and_original_owner_despite_concurrent_cancellation() {
    use std::cell::RefCell;
    struct FailingOpen {
        error: RefCell<Option<AccountedVec<u8>>>,
    }
    impl Provider for FailingOpen {
        type Query<'a> = <FixtureProvider as Provider>::Query<'a>;
        fn open(&self, _: TimeBounds, control: &Control) -> Result<Self::Query<'_>, StorageError> {
            control.cancellation.cancel();
            Err(StorageError::Provider(
                self.error.borrow_mut().take().unwrap(),
            ))
        }
    }
    for already_owned in [false, true] {
        let creator = EngineAccounting::default();
        let original = creator.query();
        let context = AllocationContext::new(&original, MemoryKind::Result);
        let mut bytes = AccountedVec::with_capacity_in(8192, already_owned.then_some(&context));
        bytes.extend_from_slice(b"provider\0\xfffailure");
        let pointer = bytes.as_ptr();
        let capacity = bytes.capacity() as u64;
        let provider = FailingOpen {
            error: RefCell::new(Some(bytes)),
        };
        let engine = Engine::default();
        let query = engine
            .compile(b"1", EngineOptions::default(), &Control::default())
            .unwrap();
        let account = query.execution_accounting();
        let control = Control::default();
        let report = query.collect_reported_in(
            &provider,
            QueryRequest::Instant { time_ms: 0 },
            &control,
            &account,
        );
        assert!(control.cancellation.cancelled());
        let Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(
            error,
        )))) = report.result
        else {
            panic!("the returned provider error must precede post-call cancellation")
        };
        assert_eq!(&*error, b"provider\0\xfffailure");
        assert_eq!(error.as_ptr(), pointer);
        assert_eq!(error.capacity() as u64, capacity);
        assert_eq!(
            error.context().unwrap().accounting().test_identity(),
            if already_owned {
                original.test_identity()
            } else {
                account.test_identity()
            }
        );
        assert_eq!(
            report.observations.memory[MemoryKind::Workspace as usize].current,
            if already_owned { 0 } else { capacity }
        );
        assert_eq!(
            original.snapshot().memory[MemoryKind::Result as usize].current,
            if already_owned { capacity } else { 0 }
        );
        assert_eq!(engine.accounting.snapshot().completed_executions, 1);
        assert_eq!(engine.accounting.snapshot().active_executions, 0);
        drop((report.annotations, query, provider, control, context));
        assert_eq!(&*error, b"provider\0\xfffailure");
        drop(error);
        account.snapshot().assert_memory_released();
        original.snapshot().assert_memory_released();
        drop((account, original));
        engine.accounting.snapshot().assert_memory_released();
        creator.snapshot().assert_memory_released();
    }
}

#[test]
fn every_sink_failure_phase_retains_error_bytes_on_the_actual_execution_owner() {
    for phase in 0..3 {
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(b"1", EngineOptions::default(), &control)
            .unwrap();
        let account = query.execution_accounting();
        let provider = FixtureProvider::new(1, 1, 1);
        let mut sink = RecordingSink {
            fail_begin: phase == 0,
            fail_after: (phase == 1).then_some(1),
            fail_commit: phase == 2,
            ..RecordingSink::default()
        };
        let report = query.execute_reported_in(
            &provider,
            QueryRequest::Instant { time_ms: 0 },
            &control,
            &mut sink,
            &account,
        );
        let Err(ExecutionError::Sink(error)) = report.result else {
            panic!("expected the selected sink failure")
        };
        assert_eq!(
            &*error,
            [
                b"sink begin failure".as_slice(),
                b"sink failure",
                b"sink commit failure"
            ][phase]
        );
        assert_eq!(
            error.context().unwrap().accounting().test_identity(),
            account.test_identity()
        );
        assert_eq!(
            report.observations.memory[MemoryKind::Workspace as usize].current,
            error.capacity() as u64
        );
        assert!(sink.aborted);
        assert!(!sink.committed);
        provider.assert_closed();
        drop((report.annotations, query, provider, sink));
        drop(error);
        account.snapshot().assert_memory_released();
        drop(account);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn checked_output_preserves_returned_error_and_successful_commit_precedence() {
    struct Sink<'a> {
        control: &'a Control,
        phase: usize,
        fail: bool,
        calls: [usize; 4],
    }
    impl Sink<'_> {
        fn callback(&mut self, phase: usize) -> Result<(), AccountedVec<u8>> {
            self.calls[phase] += 1;
            if phase == self.phase {
                self.control.cancellation.cancel();
                if self.fail {
                    return Err(b"output\0\xfffailure".to_vec().into());
                }
            }
            Ok(())
        }
    }
    impl OutputSink for Sink<'_> {
        fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
            self.callback(0)
        }
        fn chunk(&mut self, _: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
            self.callback(1)
        }
        fn commit(&mut self, _: &QueryObservations) -> Result<(), AccountedVec<u8>> {
            self.callback(2)
        }
        fn abort(&mut self) {
            self.calls[3] += 1;
        }
    }
    for (phase, fail) in [(0, true), (1, true), (2, true), (2, false)] {
        let engine = Engine::default();
        let control = Control::default();
        let query = engine
            .compile(b"1", EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(1, 1, 1);
        let mut sink = Sink {
            control: &control,
            phase,
            fail,
            calls: [0; 4],
        };
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 0 },
            &control,
            &mut sink,
        );
        assert!(control.cancellation.cancelled());
        if fail {
            let Err(ExecutionError::Sink(bytes)) = &report.result else {
                panic!("callback error precedes cancellation");
            };
            assert_eq!(&**bytes, b"output\0\xfffailure");
        } else {
            assert!(report.result.is_ok(), "successful commit is final");
        }
        assert_eq!(
            sink.calls,
            [
                1,
                usize::from(phase >= 1),
                usize::from(phase >= 2),
                usize::from(fail)
            ]
        );
        report.assert_retained_callback_error_memory();
        provider.assert_closed();
        assert_eq!(engine.accounting.snapshot().active_executions, 0);
        assert_eq!(engine.accounting.snapshot().completed_executions, 1);
        drop((report, query, sink));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn failed_compilation_releases_prior_matchers_and_retains_regex_error_bytes() {
    let engine = Engine::default();
    let error = engine
        .compile(
            b"counter_total{good=~\"a[^0-9]+c\",bad=~\"(\"}",
            EngineOptions::default(),
            &Control::default(),
        )
        .err()
        .unwrap();
    let CompileError::Parse(errors) = &error else {
        panic!("expected parse error")
    };
    assert_eq!(errors.len(), 1);
    assert!(errors[0].message.starts_with(b"error parsing regexp:"));
    let observed = engine.accounting.snapshot();
    let compiled = observed.memory[MemoryKind::Compiled as usize];
    assert_eq!(
        compiled.current,
        (errors.capacity() * size_of::<crate::frontend::ast::ParseError>()
            + errors
                .iter()
                .map(|error| error.message.capacity())
                .sum::<usize>()) as u64
    );
    assert!(compiled.peak > compiled.current);
    let estimated = observed.memory[MemoryKind::RegexEstimate as usize];
    assert!(estimated.peak > 0);
    assert_eq!(estimated.current, 0);
    drop(error);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn empty_selector_validation_observes_matcher_search_and_releases_the_plan() {
    let engine = Engine::default();
    assert!(matches!(
        engine.compile(
            b"{l=~\"a*\"}",
            EngineOptions::default(),
            &Control::default()
        ),
        Err(CompileError::Parse(_))
    ));
    let observed = engine.accounting.snapshot();
    // Empty-label validation needs the match, without exporting capture ranges.
    assert_eq!(observed.memory[MemoryKind::Workspace as usize].peak, 0);
    assert!(observed.memory[MemoryKind::RegexEstimate as usize].peak > 0);
    observed.assert_memory_released();
}

#[test]
fn parse_error_clone_retains_only_its_message_after_engine_and_list_release() {
    let engine = Engine::default();
    let observer = engine.accounting.clone();
    let error = engine
        .compile(b"sum()", EngineOptions::default(), &Control::default())
        .err()
        .unwrap();
    let CompileError::Parse(errors) = &error else {
        panic!("expected parse error")
    };
    assert_eq!(errors.len(), 1);
    assert_eq!(
        errors[0].message.as_ref(),
        b"no arguments for aggregate expression provided"
    );
    let retained = errors[0].clone();
    let bytes = retained.message.capacity() as u64;
    drop(error);
    drop(engine);
    let observed = observer.snapshot();
    assert_eq!(
        observed.memory[MemoryKind::Compiled as usize].current,
        bytes
    );
    assert_eq!(
        observed.memory[MemoryKind::Accounting as usize].current,
        EngineAccounting::allocation_bytes() + QueryAccounting::allocation_bytes()
    );
    assert!(observed.memory[MemoryKind::Compiled as usize].released > 0);
    drop(retained);
    observer.snapshot().assert_memory_released();
}

#[test]
fn narrow_selection_retains_only_matches_from_a_large_unfiltered_catalog() {
    use std::sync::atomic::Ordering;
    for wanted in ["000000", "absent"] {
        let mut peaks = Vec::new();
        for metrics in [100, 100_000] {
            let engine = Engine::default();
            let mut provider = FixtureProvider::new(1, 1, metrics);
            for (index, series) in provider.series.iter_mut().enumerate() {
                series.labels[1].1 = format!("{index:06}").into_bytes();
                if index != 0 || wanted == "absent" {
                    series.source.fail_page = Some(0);
                }
            }
            let source = format!("counter_total{{instance=\"{wanted}\"}}");
            let control = Control::default();
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let (result, observed) = query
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
            let expected = usize::from(wanted != "absent");
            assert_eq!(result.series.len(), expected);
            if expected == 1 {
                assert_eq!(result.series[0].points.len(), 3);
                assert_eq!(float_bits(&result.series[0].points[0]), 1.0f64.to_bits());
            }
            assert_eq!(
                provider.counts.series_opened.load(Ordering::Relaxed),
                metrics
            );
            assert_eq!(provider.counts.selections_opened.load(Ordering::Relaxed), 1);
            let cursors = provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed);
            assert_eq!(cursors != 0, expected != 0);
            peaks.push(observed.memory[MemoryKind::Workspace as usize].peak);
            drop(result);
            drop(query);
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(
            peaks[0], peaks[1],
            "nonmatching metadata must not remain in the query catalog"
        );
    }
}

#[test]
fn provider_and_core_regex_filtering_use_the_execution_owner() {
    for filter in [false, true] {
        let engine = Engine::default();
        let mut provider = FixtureProvider::new(1, 1, 4);
        provider.filter_selectors = filter;
        for (series, instance) in provider.series.iter_mut().zip([
            b"a\xffbc".as_slice(),
            b"a\xff9c",
            b"unrelated",
            b"abc",
        ]) {
            series.labels[1].1 = instance.to_vec();
        }
        let control = Control::default();
        let query = engine
            .compile(
                b"counter_total{instance=~\"a[^0-9]+c\"}",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let compiled = query.accounting.snapshot();
        let (result, observed) = query
            .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .unwrap();
        assert_eq!(result.series.len(), 2);
        for series in &*result.series {
            assert_eq!(series.points.len(), 1);
            assert_eq!(float_bits(&series.points[0]), 1.0f64.to_bits());
        }
        assert_eq!(query.accounting.snapshot(), compiled);
        for kind in [
            MemoryKind::Workspace,
            MemoryKind::RegexEstimate,
            MemoryKind::ProviderHeld,
        ] {
            assert!(
                observed.memory[kind as usize].peak > 0,
                "{kind:?} filter {filter}"
            );
            assert_eq!(observed.memory[kind as usize].current, 0);
        }
        assert_eq!(observed.memory[MemoryKind::Compiled as usize].acquired, 0);
        provider.assert_closed();
        drop(query);
        drop(provider);
        let retained = engine.accounting.snapshot();
        assert_eq!(retained.memory[MemoryKind::Compiled as usize].current, 0);
        assert_eq!(
            retained.memory[MemoryKind::RegexEstimate as usize].current,
            0
        );
        assert!(retained.memory[MemoryKind::Result as usize].current > 0);
        drop(result);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn interrupted_provider_matcher_copy_releases_bytes_before_open_publication() {
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.filter_selectors = true;
    let compile_control = Control::default();
    let source = [b"m{l=\"".as_slice(), &vec![b'a'; 400_000], b"\"}"].concat();
    let query = engine
        .compile(&source, EngineOptions::default(), &compile_control)
        .unwrap();
    let baseline = query.accounting.snapshot();
    let Expr::Selector(selector) = &query.expression.arena[query.expression.root].expression else {
        panic!("expected selector")
    };
    let account = engine.accounting.query();
    let control = Control::default();
    let bounds = TimeBounds {
        start_ms: 0,
        end_ms: 1000,
    };
    let scope = provider.open(bounds, &control).unwrap();
    let selection = crate::testing::test_storage::interrupt_during(&account, &control, || {
        scope.select(
            crate::storage::SelectionRequest {
                matchers: &selector.matchers,
                bounds,
                hints: crate::storage::SelectionHints::default(),
                accounting: Some(&account),
            },
            &control,
        )
    });
    assert!(matches!(
        selection,
        Err(StorageError::Interrupted(Interrupted::Cancelled))
    ));
    assert_eq!(
        provider
            .counts
            .selections_opened
            .load(std::sync::atomic::Ordering::Relaxed),
        0
    );
    assert_eq!(
        provider
            .counts
            .selections_closed
            .load(std::sync::atomic::Ordering::Relaxed),
        0
    );
    assert_eq!(query.accounting.snapshot(), baseline);
    assert!(account.snapshot().memory[MemoryKind::ProviderHeld as usize].peak > 0);
    drop(selection);
    drop(scope);
    provider.assert_closed();
    account.snapshot().assert_memory_released();
    drop(account);
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn control_references_survive_sink_failures_and_release_before_final_reports() {
    for owned in [false, true] {
        for stage in 0..7 {
            let engine = Engine::default();
            let provider = FixtureProvider::new(10, 1, 1);
            let control = Control {
                cancellation: if owned {
                    engine.cancellation()
                } else {
                    crate::storage::Cancellation::default()
                },
                deadline: None,
            };
            let query = engine
                .compile(b"counter_total", EngineOptions::default(), &control)
                .unwrap();
            let mut sink = RecordingSink {
                reference_accounting: Some(engine.accounting.clone()),
                fail_begin: stage == 1,
                fail_after: (stage == 2 || stage == 5).then_some(1),
                fail_commit: stage == 3,
                panic_after: (stage == 4).then_some(1),
                panic_abort: stage == 5,
                cancel: (stage == 6).then(|| control.cancellation.clone()),
                ..RecordingSink::default()
            };
            let report = query.execute_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 10000,
                    step_ms: 1000,
                },
                &control,
                &mut sink,
            );
            assert_eq!(report.result.is_ok(), stage == 0);
            assert_eq!(sink.aborted, stage != 0);
            if stage == 4 || stage == 5 {
                assert!(matches!(report.result, Err(ExecutionError::Internal)));
            }
            report.assert_retained_callback_error_memory();
            let refs = report.observations.cancellation_references;
            let entry = if owned {
                refs.engine_owned
            } else {
                refs.external
            };
            assert!(entry.acquired > 0);
            assert_eq!(entry.acquired, entry.released);
            provider.assert_closed();
            drop((query, control, sink, report));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn compile_and_invalid_execution_return_balanced_control_references() {
    let engine = Engine::default();
    let control = Control {
        cancellation: engine.cancellation(),
        deadline: None,
    };
    let current = engine.accounting.snapshot().memory[MemoryKind::Accounting as usize].current;
    assert!(matches!(
        engine.compile(b"(", EngineOptions::default(), &control),
        Err(CompileError::Parse(_))
    ));
    let query = engine
        .compile(b"counter_total", EngineOptions::default(), &control)
        .unwrap();
    assert_eq!(
        query
            .accounting
            .snapshot()
            .cancellation_references
            .engine_owned
            .current,
        0
    );
    control.cancellation.cancel();
    assert!(matches!(
        engine.compile(b"(", EngineOptions::default(), &control),
        Err(CompileError::Interrupted(Interrupted::Cancelled))
    ));
    let provider = FixtureProvider::new(1, 1, 1);
    for request in [
        QueryRequest::Range {
            start_ms: 2000,
            end_ms: 1000,
            step_ms: 1000,
        },
        QueryRequest::Range {
            start_ms: 0,
            end_ms: 1000,
            step_ms: 0,
        },
    ] {
        let report = query.collect_reported(&provider, request, &control);
        assert!(matches!(
            report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                "invalid range query times"
            )))
        ));
        report.observations.assert_memory_released();
        assert_eq!(
            report
                .observations
                .cancellation_references
                .engine_owned
                .acquired,
            1
        );
    }
    let report =
        query.collect_reported(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
    assert!(matches!(
        report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
            Interrupted::Cancelled
        )))
    ));
    report.observations.assert_memory_released();
    provider.assert_closed();
    drop(query);
    assert_eq!(
        engine.accounting.snapshot().memory[MemoryKind::Accounting as usize].current,
        current
    );
    let refs = engine
        .accounting
        .snapshot()
        .cancellation_references
        .engine_owned;
    assert_eq!(refs.current, 0);
    assert_eq!(refs.acquired, refs.released);
    drop(control);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn empty_and_populated_results_retain_their_query_roots_after_engine_close() {
    for expression in [
        b"1".as_slice(),
        b"counter_total > 1000000",
        b"counter_total",
    ] {
        let engine = Engine::default();
        let observer = engine.accounting.clone();
        let provider = FixtureProvider::new(1, 1, 1);
        let control = Control {
            cancellation: engine.cancellation(),
            deadline: None,
        };
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let (result, observed) = query
            .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .unwrap();
        assert_eq!(
            observed.memory[MemoryKind::Accounting as usize].current,
            QueryAccounting::allocation_bytes()
        );
        assert_eq!(observed.cancellation_references.engine_owned.current, 0);
        provider.assert_closed();
        drop((engine, query, control, provider));
        assert_eq!(
            observer.snapshot().memory[MemoryKind::Accounting as usize].current,
            EngineAccounting::allocation_bytes() + QueryAccounting::allocation_bytes()
        );
        if expression != b"counter_total" {
            observer.snapshot().assert_memory_released_with_queries(1);
        }
        drop(result);
        observer.snapshot().assert_memory_released();
    }
}

#[test]
fn retained_provider_accounts_and_scope_failures_preserve_root_lifetimes() {
    use crate::{
        storage::{ProviderResources, SelectionRequest},
        testing::test_storage::{FixtureQuery, FixtureSelection},
    };
    use std::cell::RefCell;
    struct HeldProvider {
        inner: FixtureProvider,
        retained: RefCell<Option<QueryAccounting>>,
        engine: EngineAccounting,
        failure: u8,
    }
    struct HeldQuery<'a> {
        inner: FixtureQuery<'a>,
        provider: &'a HeldProvider,
    }
    impl Provider for HeldProvider {
        type Query<'a> = HeldQuery<'a>;
        fn open(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Query<'_>, StorageError> {
            assert_eq!(
                self.engine
                    .snapshot()
                    .cancellation_references
                    .engine_owned
                    .current,
                1
            );
            if self.failure == 1 {
                return Err(StorageError::Invalid("synthetic scope open failure"));
            }
            Ok(HeldQuery {
                inner: self.inner.open(bounds, control)?,
                provider: self,
            })
        }
    }
    impl QueryProvider for HeldQuery<'_> {
        type Selection<'a>
            = FixtureSelection<'a>
        where
            Self: 'a;
        fn resources(&self) -> ProviderResources {
            self.inner.resources()
        }
        fn select(
            &self,
            request: SelectionRequest<'_>,
            control: &Control,
        ) -> Result<Self::Selection<'_>, StorageError> {
            let account = request
                .accounting
                .expect("observed provider account")
                .clone();
            assert_eq!(
                account
                    .snapshot()
                    .cancellation_references
                    .engine_owned
                    .current,
                1
            );
            *self.provider.retained.borrow_mut() = Some(account);
            if self.provider.failure == 2 {
                return Err(StorageError::Invalid("synthetic select failure"));
            }
            self.inner.select(request, control)
        }
    }
    impl Drop for HeldQuery<'_> {
        fn drop(&mut self) {
            assert_eq!(
                self.provider
                    .engine
                    .snapshot()
                    .cancellation_references
                    .engine_owned
                    .current,
                1
            );
        }
    }
    fn panic_sample(_: usize) -> crate::testing::samples::Sample {
        panic!("synthetic raw provider panic")
    }
    for failure in 0..6 {
        let engine = Engine::default();
        let control = Control {
            cancellation: engine.cancellation(),
            deadline: None,
        };
        let mut provider = HeldProvider {
            inner: FixtureProvider::new(1, 1, 1),
            retained: RefCell::new(None),
            engine: engine.accounting.clone(),
            failure,
        };
        if failure == 3 {
            provider.inner.series[0].source.fail_page = Some(0);
        }
        if failure == 4 {
            provider.inner.series[0].source.sample = panic_sample;
        }
        let expression = if failure == 5 {
            b"counter_total + on() (counter_total or vector(1))".as_slice()
        } else {
            b"counter_total"
        };
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
        assert_eq!(report.result.is_ok(), failure == 0);
        if failure == 4 {
            assert!(matches!(report.result, Err(ExecutionError::Internal)));
        }
        if failure == 5 {
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Runtime(_)))
            ));
        }
        assert_eq!(
            report
                .observations
                .cancellation_references
                .engine_owned
                .current,
            0
        );
        assert_eq!(
            report
                .observations
                .cancellation_references
                .engine_owned
                .acquired,
            report
                .observations
                .cancellation_references
                .engine_owned
                .released
        );
        provider.inner.assert_closed();
        drop((report, query, control));
        let retained_queries = u64::from(provider.retained.borrow().is_some());
        engine
            .accounting
            .snapshot()
            .assert_memory_released_with_queries(retained_queries);
        if let Some(account) = &*provider.retained.borrow() {
            account.snapshot().assert_memory_released();
        }
        provider.retained.borrow_mut().take();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[cfg(feature = "fixtures")]
#[test]
fn preparation_entries_observe_controls_on_failure_and_cancellation() {
    let engine = Engine::default();
    let control = Control {
        cancellation: engine.cancellation(),
        deadline: None,
    };
    let query = engine
        .compile(
            b"counter_total[step()*1:step()*1]",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    for selection in [false, true] {
        let before = engine
            .accounting
            .snapshot()
            .cancellation_references
            .engine_owned;
        let request = QueryRequest::Instant { time_ms: 4000 };
        let result = if selection {
            query.selection_fixture(request, &control)
        } else {
            query.preparation_fixture(request, &control)
        };
        assert!(matches!(result, Err(EvaluationError::Preparation(_))));
        let after = engine
            .accounting
            .snapshot()
            .cancellation_references
            .engine_owned;
        assert_eq!(after.current, 0);
        assert_eq!(after.acquired, before.acquired + 1);
        assert_eq!(after.released, before.released + 1);
    }
    drop(query);
    let query = engine
        .compile(b"counter_total", EngineOptions::default(), &control)
        .unwrap();
    control.cancellation.cancel();
    for selection in [false, true] {
        let before = engine
            .accounting
            .snapshot()
            .cancellation_references
            .engine_owned;
        let request = QueryRequest::Instant { time_ms: 4000 };
        let result = if selection {
            query.selection_fixture(request, &control)
        } else {
            query.preparation_fixture(request, &control)
        };
        assert!(matches!(
            result,
            Err(EvaluationError::Interrupted(Interrupted::Cancelled))
        ));
        let after = engine
            .accounting
            .snapshot()
            .cancellation_references
            .engine_owned;
        assert_eq!(after.current, 0);
        assert_eq!(after.acquired, before.acquired + 1);
        assert_eq!(after.released, before.released + 1);
    }
    drop((query, control));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn provisional_output_aborts_after_sink_failure_or_cancellation() {
    for cancel in [false, true] {
        let engine = Engine::default();
        let provider = FixtureProvider::new(10, 1, 1);
        let control = Control::default();
        let query = engine
            .compile(b"counter_total", EngineOptions::default(), &control)
            .unwrap();
        let mut sink = RecordingSink {
            fail_after: if cancel { None } else { Some(2) },
            cancel: cancel.then(|| control.cancellation.clone()),
            ..RecordingSink::default()
        };
        assert!(
            query
                .execute(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 10000,
                        step_ms: 1000
                    },
                    &control,
                    &mut sink
                )
                .is_err()
        );
        assert_eq!(sink.chunks, 2);
        assert!(!sink.committed);
        assert!(sink.aborted);
        provider.assert_closed();
        assert_eq!(engine.accounting.snapshot().active_executions, 0);
        assert_eq!(
            engine.accounting.snapshot().memory[MemoryKind::ProviderHeld as usize].current,
            0
        );
    }
}

#[test]
fn panic_discards_context_and_later_execution_still_works() {
    fn sample(index: usize) -> crate::testing::samples::Sample {
        assert_ne!(index, 4, "injected query panic");
        crate::testing::test_storage::counter(index)
    }
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(10, 1, 1);
    provider.series[0].source.sample = sample;
    let control = Control::default();
    let query = engine
        .compile(b"counter_total", EngineOptions::default(), &control)
        .unwrap();
    let mut sink = RecordingSink::default();
    assert!(matches!(
        query.execute(
            &provider,
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 10000,
                step_ms: 1000
            },
            &control,
            &mut sink
        ),
        Err(ExecutionError::Internal)
    ));
    assert!(sink.aborted && !sink.committed);
    provider.assert_closed();
    let (result, _) = query
        .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
        .unwrap();
    assert_eq!(result.series.len(), 1);
    provider.assert_closed();
}

#[test]
fn a_panic_after_provisional_chunks_aborts_and_releases_the_context() {
    let engine = Engine::default();
    let provider = FixtureProvider::new(10, 1, 1);
    let control = Control::default();
    let query = engine
        .compile(b"counter_total", EngineOptions::default(), &control)
        .unwrap();
    let mut sink = RecordingSink {
        panic_after: Some(2),
        ..RecordingSink::default()
    };
    assert!(matches!(
        query.execute(
            &provider,
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 10000,
                step_ms: 1000
            },
            &control,
            &mut sink
        ),
        Err(ExecutionError::Internal)
    ));
    assert_eq!(sink.chunks, 2);
    assert!(sink.aborted && !sink.committed);
    provider.assert_closed();
    assert_eq!(engine.accounting.snapshot().active_executions, 0);
    assert!(
        query
            .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .is_ok()
    );
    provider.assert_closed();
}

#[test]
fn immutable_dynamic_plan_preserves_original_contexts_during_concurrent_executions() {
    use std::sync::{Arc, Mutex, mpsc};
    struct GatedProvider {
        provider: FixtureProvider,
        entered: mpsc::SyncSender<()>,
        resume: Mutex<mpsc::Receiver<()>>,
        opens: std::sync::atomic::AtomicUsize,
    }
    impl Provider for GatedProvider {
        type Query<'a> = crate::testing::test_storage::FixtureQuery<'a>;
        fn open(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Query<'_>, StorageError> {
            if self.opens.fetch_add(1, Ordering::Relaxed) == 0 {
                self.entered.send(()).unwrap();
                self.resume
                    .lock()
                    .unwrap()
                    .recv_timeout(std::time::Duration::from_secs(5))
                    .unwrap();
            }
            self.provider.open(bounds, control)
        }
    }
    let (entered_tx, entered_rx) = mpsc::sync_channel(1);
    let (resume_tx, resume_rx) = mpsc::sync_channel(1);
    let provider = Arc::new(GatedProvider {
        provider: FixtureProvider::new(10, 1, 2),
        entered: entered_tx,
        resume: Mutex::new(resume_rx),
        opens: std::sync::atomic::AtomicUsize::new(0),
    });
    let engine = Engine::default();
    let control = Control::default();
    let query = Arc::new(
        engine
            .compile(b"sum(count_over_time(counter_total[step()+1s])) + start() + end() + range() + step()", EngineOptions {
                parser: ParserOptions { experimental_functions: true, ..ParserOptions::default() },
                ..EngineOptions::default()
            }, &control)
            .unwrap(),
    );
    let other_query = query.clone();
    let other_provider = provider.clone();
    let first = std::thread::spawn(move || {
        other_query.collect(
            &*other_provider,
            QueryRequest::Instant { time_ms: 1000 },
            &Control::default(),
        )
    });
    entered_rx
        .recv_timeout(std::time::Duration::from_secs(5))
        .unwrap();
    let second = query.collect(
        &*provider,
        QueryRequest::Range {
            start_ms: 2000,
            end_ms: 5000,
            step_ms: 2000,
        },
        &control,
    );
    resume_tx.send(()).unwrap();
    let first = first.join().unwrap();
    for (result, expected) in [
        (first, vec![4.0_f64.to_bits()]),
        (second, vec![16.0_f64.to_bits(), 18.0_f64.to_bits()]),
    ] {
        let (result, _) = result.unwrap();
        assert_eq!(
            result.series[0]
                .points
                .iter()
                .map(float_bits)
                .collect::<Vec<_>>(),
            expected
        );
    }
    assert_eq!(engine.accounting.snapshot().peak_executions, 2);
    assert_eq!(engine.accounting.snapshot().active_executions, 0);
    provider.provider.assert_closed();
}

#[test]
fn native_points_are_copied_into_histograms_that_outlive_the_provider() {
    use crate::histogram::Span;
    use crate::testing::samples::{IntegerHistogram, Sample, SampleValue};
    fn native(index: usize) -> Sample {
        let mut spans = Vec::with_capacity(9);
        spans.push(Span {
            offset: 0,
            length: 2,
        });
        let mut buckets = Vec::with_capacity(7);
        buckets.extend([1, 1]);
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::IntegerHistogram(IntegerHistogram {
                schema: -53,
                count: 3,
                sum: 5.0,
                positive_spans: Some(spans),
                positive_buckets: Some(buckets),
                custom_values: Some([1.0, 3.0].into()),
                ..IntegerHistogram::default()
            }),
        }
    }
    let mut provider = FixtureProvider::new(2, 1, 1);
    provider.series[0].source.sample = native;
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(b"counter_total[2s]", EngineOptions::default(), &control)
        .unwrap();
    let (result, observations) = query
        .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
        .unwrap();
    assert_eq!(
        observations.memory[MemoryKind::ProviderHeld as usize].current,
        0
    );
    provider.assert_closed();
    assert_eq!(result.series.len(), 1);
    assert_eq!(result.series[0].points.len(), 2);
    drop(query);
    drop(provider);
    for point in result.series[0].points.iter() {
        let OwnedValue::Histogram(histogram) = &point.value else {
            panic!("expected histogram")
        };
        let value = histogram.as_ref();
        assert_eq!(value.positive_buckets, Some(&[1.0, 2.0][..]));
        assert_eq!(value.custom_values, Some(&[1.0, 3.0][..]));
    }
    drop(result);
    engine.accounting.snapshot().assert_memory_released();
}
