// SPDX-License-Identifier: GPL-3.0-or-later
//! Cancellation and deadlines: how soon a query stops, and what it releases.
use super::*;

#[test]
fn an_error_of_the_storage_comes_before_a_cancellation_in_the_same_call() {
    use crate::storage::{SelectionRequest, SeriesSelection};

    #[derive(Clone, Copy)]
    struct FailedSelection;

    impl Provider for FailedSelection {
        type Query<'a> = Self;

        fn open(&self, _: TimeBounds, _: &Control) -> Result<Self, StorageError> {
            Ok(*self)
        }
    }

    impl QueryProvider for FailedSelection {
        type Selection<'a> = Self;

        fn select(&self, _: SelectionRequest<'_>, _: &Control) -> Result<Self, StorageError> {
            Ok(*self)
        }
    }

    impl SeriesSelection for FailedSelection {
        type Series = crate::testing::test_storage::FixtureHandle<'static>;

        fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError> {
            control.cancellation.cancel();
            Err(StorageError::Provider(b"selection failure".to_vec()))
        }
    }

    let control = Control::default();
    let query =
        CompiledQuery::compile(b"counter_total", EngineOptions::default(), &control).unwrap();
    let report = query.collect_reported(
        &FailedSelection,
        QueryRequest::Instant { time_ms: 0 },
        &control,
    );
    assert!(control.cancellation.cancelled());
    let Err(ExecutionError::Evaluation(EvaluationError::Expansion(error))) = &report.result else {
        panic!("{:?}", report.result)
    };
    assert_eq!(&**error, b"expanding series: selection failure");
}

#[test]
fn cancellation_while_labels_are_read_stops_the_query() {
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
        let control = Control::default();
        let query = CompiledQuery::compile(source, options(true), &control).unwrap();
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
        for cancel_at in (2..reads).step_by(provider.series[0].labels.len()) {
            let control = Control::default();
            let query = CompiledQuery::compile(source, options(true), &control).unwrap();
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
            assert!(sink.begun && !sink.committed);
            provider.assert_closed();
            drop((error, query, sink));
            // A label set is read to its end; the query stops at the check after it.
            assert!(
                (cancel_at..cancel_at + 4 * LABELS).contains(&observed),
                "{}: {observed}",
                String::from_utf8_lossy(source)
            );
        }
    }
}

#[test]
fn selection_input_cancellation_and_partial_output_close_the_provider() {
    use crate::testing::test_storage::counter as sample;

    fn native_sample(index: usize) -> crate::testing::samples::Sample {
        let mut point = sample(index);
        point.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram {
                schema: -53,
                count: 3.0,
                sum: 5.0,
                zero_count: 7.0,
                positive_buckets: Some(vec![1.0, 2.0]),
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
            let control = Control::default();
            let parameter = if operator == "limit_ratio" { "-1" } else { "8" };
            let source = format!("{operator}({parameter},counter_total)");
            let mut settings = EngineOptions::default();
            settings.parser.experimental_functions = true;
            let query = CompiledQuery::compile(source.as_bytes(), settings, &control).unwrap();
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
            assert!(sink.begun && !sink.committed);
            provider.assert_closed();
        }
    }
}

#[test]
fn raw_sample_walk_observes_deadline_mid_walk() {
    // One long walk without per-sample clock reads must still stop at an expired deadline.
    let control = Control {
        deadline: Some(std::time::Instant::now() + std::time::Duration::from_millis(2)),
        ..Control::default()
    };
    let provider = FixtureProvider::new(4_000_000, 1024, 1);
    let query = CompiledQuery::compile(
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
