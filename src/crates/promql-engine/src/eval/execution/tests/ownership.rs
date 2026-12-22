// SPDX-License-Identifier: GPL-3.0-or-later
//! Lifetimes: what a query, its results and its failures keep and release.
use super::*;

#[test]
fn compilation_counts_into_the_account_it_is_given() {
    let engine = Engine::default();
    let account = engine.accounting.query();
    engine
        .compile_accounted(
            b"sum(counter_total)",
            EngineOptions::default(),
            &Control::default(),
            &account,
        )
        .unwrap();
    assert_ne!(account.snapshot().work, 0);
}

#[test]
fn provider_failure_keeps_its_bytes_despite_concurrent_cancellation() {
    use std::cell::RefCell;
    struct FailingOpen {
        error: RefCell<Option<Vec<u8>>>,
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
    let bytes = b"provider\0\xfffailure".to_vec();
    let pointer = bytes.as_ptr();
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
    let Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(error)))) =
        report.result
    else {
        panic!("the returned provider error must precede post-call cancellation")
    };
    assert_eq!(&*error, b"provider\0\xfffailure");
    assert_eq!(error.as_ptr(), pointer);
    assert_eq!(engine.accounting.snapshot().completed_executions, 1);
    assert_eq!(engine.accounting.snapshot().active_executions, 0);
    drop((report.annotations, query, provider, control));
    assert_eq!(&*error, b"provider\0\xfffailure");
}

#[test]
fn every_sink_failure_phase_returns_the_error_bytes_of_the_sink() {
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
        assert!(sink.aborted);
        assert!(!sink.committed);
        provider.assert_closed();
        drop((report.annotations, query, provider, sink));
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
        fn callback(&mut self, phase: usize) -> Result<(), Vec<u8>> {
            self.calls[phase] += 1;
            if phase == self.phase {
                self.control.cancellation.cancel();
                if self.fail {
                    return Err(b"output\0\xfffailure".to_vec());
                }
            }
            Ok(())
        }
    }
    impl OutputSink for Sink<'_> {
        fn begin(&mut self, _: OutputHeader) -> Result<(), Vec<u8>> {
            self.callback(0)
        }
        fn chunk(&mut self, _: OutputChunk<'_>) -> Result<(), Vec<u8>> {
            self.callback(1)
        }
        fn commit(&mut self, _: &QueryObservations) -> Result<(), Vec<u8>> {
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
        provider.assert_closed();
        assert_eq!(engine.accounting.snapshot().active_executions, 0);
        assert_eq!(engine.accounting.snapshot().completed_executions, 1);
    }
}

#[test]
fn failed_compilation_returns_the_regex_error_bytes() {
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
}

#[test]
fn narrow_selection_retains_only_matches_from_a_large_unfiltered_catalog() {
    use std::sync::atomic::Ordering;
    for wanted in ["000000", "absent"] {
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
            let (result, _) = query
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
            // One match, and the series that is being looked at.
            let open = provider.counts.series_open_peak.load(Ordering::Relaxed);
            assert!(open <= expected + 1, "{open} series open at one time");
            provider.assert_closed();
        }
    }
}

#[test]
fn provider_and_core_regex_filtering_do_not_count_as_compilation() {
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
        let account = engine.accounting.query();
        let query = engine
            .compile_accounted(
                b"counter_total{instance=~\"a[^0-9]+c\"}",
                EngineOptions::default(),
                &control,
                &account,
            )
            .unwrap();
        let compiled = account.snapshot();
        let (result, _) = query
            .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .unwrap();
        assert_eq!(result.series.len(), 2);
        for series in &*result.series {
            assert_eq!(series.points.len(), 1);
            assert_eq!(float_bits(&series.points[0]), 1.0f64.to_bits());
        }
        assert_eq!(account.snapshot(), compiled);
        provider.assert_closed();
    }
}

#[test]
fn interrupted_matcher_copy_returns_the_cancellation() {
    let engine = Engine::default();
    let source = [b"m{l=\"".as_slice(), &vec![b'a'; 400_000], b"\"}"].concat();
    let query = engine
        .compile(&source, EngineOptions::default(), &Control::default())
        .unwrap();
    let Expr::Selector(selector) = &query.expression.arena[query.expression.root].expression else {
        panic!("expected selector")
    };
    let account = engine.accounting.query();
    let control = Control::default();
    let copy = crate::testing::test_storage::interrupt_during(&account, &control, || {
        selector
            .matchers
            .iter()
            .flatten()
            .try_for_each(|matcher| matcher.copy_for(Some(&account), &control).map(drop))
    });
    assert_eq!(copy, Err(Interrupted::Cancelled));
}

#[test]
fn sink_failures_abort_and_sink_panics_become_internal_errors() {
    for stage in 0..7 {
        let engine = Engine::default();
        let provider = FixtureProvider::new(10, 1, 1);
        let control = Control::default();
        let query = engine
            .compile(b"counter_total", EngineOptions::default(), &control)
            .unwrap();
        let mut sink = RecordingSink {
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
        provider.assert_closed();
    }
}

#[test]
fn cancellation_precedes_parse_errors_and_follows_invalid_range_times() {
    let engine = Engine::default();
    let control = Control::default();
    assert!(matches!(
        engine.compile(b"(", EngineOptions::default(), &control),
        Err(CompileError::Parse(_))
    ));
    let query = engine
        .compile(b"counter_total", EngineOptions::default(), &control)
        .unwrap();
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
    }
    let report =
        query.collect_reported(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
    assert!(matches!(
        report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
            Interrupted::Cancelled
        )))
    ));
    provider.assert_closed();
}

#[test]
fn provider_failures_and_panics_close_every_opened_scope() {
    use crate::{
        storage::SelectionRequest,
        testing::test_storage::{FixtureQuery, FixtureSelection},
    };
    struct HeldProvider {
        inner: FixtureProvider,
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
        fn select(
            &self,
            request: SelectionRequest<'_>,
            control: &Control,
        ) -> Result<Self::Selection<'_>, StorageError> {
            if self.provider.failure == 2 {
                return Err(StorageError::Invalid("synthetic select failure"));
            }
            self.inner.select(request, control)
        }
    }
    fn panic_sample(_: usize) -> crate::testing::samples::Sample {
        panic!("synthetic raw provider panic")
    }
    for failure in 0..6 {
        let engine = Engine::default();
        let control = Control::default();
        let mut provider = HeldProvider {
            inner: FixtureProvider::new(1, 1, 1),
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
        provider.inner.assert_closed();
    }
}

#[cfg(feature = "fixtures")]
#[test]
fn preparation_entries_observe_controls_on_failure_and_cancellation() {
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(
            b"counter_total[step()*1:step()*1]",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    for selection in [false, true] {
        let request = QueryRequest::Instant { time_ms: 4000 };
        let result = if selection {
            query.selection_fixture(request, &control)
        } else {
            query.preparation_fixture(request, &control)
        };
        assert!(matches!(result, Err(EvaluationError::Preparation(_))));
    }
    drop(query);
    let query = engine
        .compile(b"counter_total", EngineOptions::default(), &control)
        .unwrap();
    control.cancellation.cancel();
    for selection in [false, true] {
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
    }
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
    let (result, _) = query
        .collect(&provider, QueryRequest::Instant { time_ms: 2000 }, &control)
        .unwrap();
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
}
