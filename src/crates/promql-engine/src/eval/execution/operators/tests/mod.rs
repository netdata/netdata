// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;
mod reference;
use crate::testing::samples::{Sample, SampleValue};
use crate::{
    model::result::{OutputChunk, OwnedValue},
    model::value::STALE_NAN_BITS,
    testing::test_storage::FixtureProvider,
};
use std::sync::atomic::Ordering;

fn range(first: i64, last: i64, step: i64) -> QueryRequest {
    QueryRequest::Range {
        start_ms: first,
        end_ms: last,
        step_ms: step,
    }
}

fn collect(
    q: &CompiledQuery,
    p: &FixtureProvider,
    request: QueryRequest,
) -> (CollectedResult, QueryObservations) {
    let control = Control::default();
    let output = EngineAccounting::default().query();
    let mut sink = Collector::new(&output);
    let report = q.execute_reported(p, request, &control, &mut sink);
    report.result.unwrap();
    p.assert_closed();
    (sink.take().unwrap(), report.observations)
}

fn collect_with_account(
    q: &CompiledQuery,
    p: &FixtureProvider,
    request: QueryRequest,
) -> (
    CollectedResult,
    QueryObservations,
    crate::base::accounting::QueryAccounting,
) {
    let control = Control::default();
    let output = EngineAccounting::default().query();
    let mut sink = Collector::new(&output);
    let report = q.execute_request_reported_in(p, request.into(), &control, &mut sink, &output);
    report.result.unwrap();
    p.assert_closed();
    (sink.take().unwrap(), report.observations, output)
}

fn floats(series: &crate::model::result::ResultSeries) -> Vec<(i64, u64)> {
    series
        .points
        .iter()
        .map(|p| {
            let OwnedValue::Float(v) = p.value else {
                panic!("expected float")
            };
            (p.time_ms, v.to_bits())
        })
        .collect()
}

fn doubled_counter(index: usize) -> Sample {
    Sample {
        time_ms: (index as i64 + 1) * 1000,
        start_time_ms: 0,
        value: SampleValue::Float((index as f64 + 1.0) * 2.0),
    }
}

fn nan_counter(_: usize) -> Sample {
    Sample {
        time_ms: 1000,
        start_time_ms: 0,
        value: SampleValue::Float(f64::NAN),
    }
}

fn two_counter(_: usize) -> Sample {
    Sample {
        time_ms: 1000,
        start_time_ms: 0,
        value: SampleValue::Float(2.0),
    }
}

fn native_counter(index: usize) -> Sample {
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

// Enough levels for recursive destruction to overflow a test thread's default 2 MiB stack.
const DROP_DEPTH: usize = 100_000;

fn prepare_and_drop(query: &[u8]) {
    let control = Control::default();
    let engine = Engine::default();
    let compiled = engine
        .compile(query, EngineOptions::default(), &control)
        .unwrap();
    let account = compiled.execution_accounting();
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
    let plan = PreparedQuery::prepare(&compiled, &prepared, &control, &account).unwrap();
    drop(plan);
    drop(prepared);
    drop(compiled);
    drop(account);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn deeply_nested_binary_plan_drops_without_recursion() {
    let mut expression = "missing + (".repeat(DROP_DEPTH);
    expression.push_str("missing");
    expression.extend(std::iter::repeat_n(')', DROP_DEPTH));
    prepare_and_drop(expression.as_bytes());
}

#[test]
fn deeply_nested_subquery_plan_drops_without_recursion() {
    let mut expression = "last_over_time((".repeat(DROP_DEPTH);
    expression.push_str("missing");
    expression.push_str(&")[1s:1s])".repeat(DROP_DEPTH));
    prepare_and_drop(expression.as_bytes());
}

#[test]
fn nested_sourced_arguments_evaluate_without_recursion() {
    // Enough levels for recursion to overflow a test thread's default 2 MiB stack.
    const DEPTH: usize = 10_000;
    let control = Control::default();
    let engine = Engine::default();
    let provider = FixtureProvider::new(1, 1, 1);
    for prefix in ["clamp_max(counter_total, scalar(", "quantile(scalar("] {
        let suffix = if prefix.starts_with("quantile") {
            "), counter_total)"
        } else {
            "))"
        };
        let mut expression = prefix.repeat(DEPTH);
        expression.push_str("counter_total");
        expression.push_str(&suffix.repeat(DEPTH));
        let compiled = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, _) = compiled
            .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .unwrap();
        // The lone fixture member is 1. Clamping at 1 and taking its 1-quantile both yield 1.
        assert!(matches!(
            answer.series[0].points[0].value,
            OwnedValue::Float(1.0)
        ));
        provider.assert_closed();
    }
}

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
fn moving_windows_read_only_as_far_as_the_final_tick_requires() {
    fn exact(i: usize) -> Sample {
        Sample {
            time_ms: (i as i64 + 1) * 60_000,
            ..crate::testing::test_storage::counter(i)
        }
    }
    fn with_successor(i: usize) -> Sample {
        let mut sample = exact(i);
        if i == 9 {
            sample.time_ms = 570_000;
        } else if i == 10 {
            sample.time_ms = 610_000;
            sample.value = SampleValue::Float(999.);
        }
        sample
    }
    let control = Control::default();
    let engine = Engine::default();
    for expr in [
        "rate(counter_total[5m])",
        "max_over_time(counter_total[5m])",
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let cases: [(fn(usize) -> Sample, usize, i64, usize, bool); 5] = [
            (exact, 10, 600_000, 10, true),
            (with_successor, 11, 625_000, 11, true),
            (with_successor, 11, 625_000, 10, false),
            (with_successor, 10, 625_000, 10, false),
            (with_successor, 11, 605_000, 10, false),
        ];
        for (samples, count, end, fail_page, succeeds) in cases {
            let mut provider = FixtureProvider::new(count, 1, 1);
            provider.series[0].source.sample = samples;
            provider.series[0].source.fail_position = Some(fail_page);
            let report = query.collect_reported(&provider, range(300_000, end, 60_000), &control);
            if succeeds {
                let answer = report.result.unwrap();
                let last = answer.series[0].points.last().unwrap();
                assert_eq!(last.time_ms, 600_000);
                if expr.starts_with("max") {
                    assert!(matches!(last.value, OwnedValue::Float(10.0)));
                }
            } else {
                assert!(matches!(report.result, Err(ExecutionError::Evaluation(
                    EvaluationError::Storage(StorageError::Provider(ref message))
                )) if &message[..] == b"injected page failure"));
            }
            provider.assert_closed();
        }
    }
}

#[test]
fn moving_histogram_headers_use_the_original_buckets_for_reset_detection() {
    use crate::histogram::{FloatHistogram, Span};

    fn sample(index: usize) -> Sample {
        let buckets = if index == 0 { [4., 2.] } else { [2., 4.] };
        Sample {
            time_ms: [2000, 3000][index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: 6.,
                sum: [12., 18.][index],
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 2,
                    }]
                    .into(),
                ),
                positive_buckets: Some(buckets.to_vec().into()),
                ..Default::default()
            }),
        }
    }

    let engine = Engine::default();
    let control = Control::default();
    for (function, count, sum, avg) in [
        ("irate", 6_f64, 18_f64, 3_f64),
        ("idelta", 0_f64, 6_f64, f64::INFINITY),
    ] {
        for (header, expected) in [("count", count), ("sum", sum), ("avg", avg)] {
            let expression = format!("histogram_{header}({function}(counter_total[3s]))");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(2, 1, 1);
            provider.series[0].source.sample = sample;
            let (answer, work) = collect(&query, &provider, range(3000, 5000, 1000));
            let [row] = &answer.series[..] else {
                panic!("expected one productive series");
            };
            assert_eq!(
                floats(row),
                [(3000, expected.to_bits()), (4000, expected.to_bits())]
            );
            let stats = work.statistics.samples;
            assert_eq!(stats.total_queryable_samples, 55);
            // The samples at 2s and 3s each contribute one bucket-free header.
            assert_eq!(stats.samples_read, 22);
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_replay_keeps_the_forward_cursor_after_an_exact_stale_endpoint() {
    const TIMES: [i64; 6] = [7500, 8500, 8750, 9000, 9750, 10000];

    fn sample(index: usize) -> Sample {
        let sum = if matches!(index, 2 | 3) {
            f64::from_bits(STALE_NAN_BITS)
        } else {
            7.
        };
        Sample {
            time_ms: TIMES[index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 7.,
                zero_count: 7.,
                sum,
                ..Default::default()
            }),
        }
    }

    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"histogram_count(sum_over_time(counter_total[2s]))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(TIMES.len(), 1, 1);
    provider.series[0].source.sample = sample;
    // The point contract carries this through forward delivery: the assertion lives in the
    // delivered values below.
    let (answer, work) = collect(&query, &provider, range(9000, 10000, 1000));
    assert_eq!(
        floats(&answer.series[0]),
        [(9000, 14_f64.to_bits()), (10000, 21_f64.to_bits())]
    );
    drop(answer);
    work.assert_memory_released();
}

#[test]
fn moving_header_replay_keeps_the_first_members_inferred_reset() {
    use crate::histogram::{FloatHistogram, NOT_RESET, Span, UNKNOWN_RESET};

    fn sample(index: usize) -> Sample {
        let buckets = if index == 0 { [8.0, 2.0] } else { [2.0, 8.0] };
        Sample {
            time_ms: [6000, 7000, 8000][index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint: if index == 2 { NOT_RESET } else { UNKNOWN_RESET },
                count: 10.0,
                sum: 20.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 2,
                    }]
                    .into(),
                ),
                positive_buckets: Some(buckets.to_vec().into()),
                ..Default::default()
            }),
        }
    }

    let engine = Engine::default();
    let control = Control::default();
    for (function, count) in [("sum", 20.0_f64), ("avg", 10.0)] {
        let expression = format!("histogram_count({function}_over_time(counter_total[2s]))");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for first in [7000, 8000] {
            let mut provider = FixtureProvider::new(3, 1, 1);
            provider.series[0].source.sample = sample;
            let (answer, work) = collect(&query, &provider, range(first, 8000, 1000));
            let steps = if first == 7000 { 2 } else { 1 };
            assert_eq!(answer.series.len(), 1);
            let expected: Vec<_> = (0..steps)
                .map(|i| (first + i * 1000, count.to_bits()))
                .collect();
            assert_eq!(floats(&answer.series[0]), expected);
            let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
            if first == 7000 {
                assert!(matches!(
                    &notes[..],
                    [AnnotationKind::HistogramCounterResetCollision(_)]
                ));
            } else {
                assert!(notes.is_empty());
            }
            let stats = work.statistics.samples;
            assert_eq!(stats.total_queryable_samples, 22 * steps as u64);
            // At 7s the first window consumes two headers. At 8s one more is new.
            assert_eq!(stats.samples_read, 11 * (1 + steps as u64));
            assert_eq!(work.samples_fetched, 1 + steps as u64);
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
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn moving_sum_and_average_replay_only_the_histogram_suffix_after_a_float() {
    use crate::histogram::FloatHistogram;

    fn sample(index: usize) -> Sample {
        let amount = [1., 16., 4., 8., 32., 64.][index];
        let value = match index {
            0 | 2 | 3 => SampleValue::FloatHistogram(FloatHistogram {
                count: amount,
                zero_count: amount,
                sum: amount,
                ..Default::default()
            }),
            _ => SampleValue::Float(amount),
        };
        Sample {
            time_ms: 1000 * (index as i64 + 1),
            start_time_ms: 0,
            value,
        }
    }

    let engine = Engine::default();
    for (name, hist_value, float_value) in [("sum", 12_f64, 96_f64), ("avg", 6_f64, 48_f64)] {
        let expression = format!("{name}_over_time(counter_total[2s])");
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        for page_size in [1, 4] {
            let mut provider = FixtureProvider::new(6, page_size, 1);
            provider.series[0].source.sample = sample;
            let (answer, _) = collect(&query, &provider, range(2000, 6000, 1000));
            let [row] = &answer.series[..] else {
                panic!("expected one series")
            };
            let [histogram, float] = &row.points[..] else {
                panic!("expected two pure windows")
            };
            assert_eq!((histogram.time_ms, float.time_ms), (4000, 6000));
            let OwnedValue::Histogram(value) = &histogram.value else {
                panic!("expected histogram")
            };
            assert_eq!(value.as_ref().count.to_bits(), hist_value.to_bits());
            assert_eq!(value.as_ref().sum.to_bits(), hist_value.to_bits());
            assert!(
                matches!(float.value, OwnedValue::Float(v) if v.to_bits() == float_value.to_bits())
            );
            assert_eq!(
                answer
                    .annotations
                    .iter()
                    .map(|note| note.kind)
                    .collect::<Vec<_>>(),
                [AnnotationKind::MixedFloatsHistograms]
            );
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
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn float_windows_drain_before_histograms_beyond_a_gap() {
    fn sample(index: usize) -> Sample {
        let value = match index {
            0 | 1 => SampleValue::Float([2., 4.][index]),
            4 => SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            _ => {
                let count = [0., 0., 3., 5., 0., 7.][index];
                SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                    count,
                    sum: count,
                    zero_count: count,
                    ..Default::default()
                })
            }
        };
        Sample {
            time_ms: [500, 1400, 6700, 7100, 8250, 11500][index],
            start_time_ms: 0,
            value,
        }
    }

    let query = Engine::default()
        .compile(
            b"sum_over_time(counter_total[2s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    // No sample lands on a tick. The last float window ends at 3 s, before the next live sample.
    for page_size in [1, 4, 17] {
        let mut provider = FixtureProvider::new(6, page_size, 1);
        provider.series[0].source.sample = sample;
        let (answer, work) = collect(&query, &provider, range(2000, 12000, 1000));
        let [series] = &answer.series[..] else {
            panic!("expected one series");
        };
        let actual: Vec<_> = series
            .points
            .iter()
            .map(|point| {
                let (histogram, sum) = match &point.value {
                    OwnedValue::Float(value) => (false, *value),
                    OwnedValue::Histogram(value) => (true, value.as_ref().sum),
                };
                (point.time_ms, histogram, sum)
            })
            .collect();
        assert_eq!(
            actual,
            [
                (2000, false, 6.),
                (3000, false, 4.),
                (7000, true, 3.),
                (8000, true, 8.),
                (9000, true, 5.),
                (12000, true, 7.),
            ]
        );
        assert!(answer.annotations.is_empty());
        work.assert_memory_released();
    }
}

#[test]
fn moving_histogram_rates_apply_resets_after_subtraction_in_source_order() {
    use crate::histogram::{COUNTER_RESET, FloatHistogram, NOT_RESET, UNKNOWN_RESET};

    fn sample(index: usize) -> Sample {
        let count = [1e16, 1e16, 1., 3.][index];
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint: [UNKNOWN_RESET, NOT_RESET, COUNTER_RESET, COUNTER_RESET][index],
                count,
                zero_count: count,
                sum: count,
                ..Default::default()
            }),
        }
    }

    let engine = Engine::default();
    let control = Control::default();
    for (name, expected) in [
        ("increase", [6.666666666666666_f64, 8.]),
        ("rate", [1.6666666666666665_f64, 2.]),
        ("delta", [-1.3333333333333328e16_f64, -1.999999999999999e16]),
    ] {
        let expression = format!("{name}(counter_total[4s])");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page_size in [1, 17] {
            let mut provider = FixtureProvider::new(4, page_size, 1);
            provider.series[0].source.sample = sample;
            let (answer, _) = collect(&query, &provider, range(4000, 5000, 1000));
            let [series] = &answer.series[..] else {
                panic!("expected one series")
            };
            assert_eq!(series.points.len(), 2);
            for (point, want) in series.points.iter().zip(expected) {
                let OwnedValue::Histogram(histogram) = &point.value else {
                    panic!("expected histogram at {}", point.time_ms);
                };
                assert_eq!(histogram.as_ref().count.to_bits(), want.to_bits());
                assert_eq!(histogram.as_ref().sum.to_bits(), want.to_bits());
            }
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
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn moving_instant_rates_require_two_members_in_each_window_and_use_the_last_pair() {
    use crate::histogram::{COUNTER_RESET, FloatHistogram, NOT_RESET};

    fn sample(index: usize) -> Sample {
        let (time_ms, count, hint) = [
            (1000, 10., NOT_RESET),
            (2500, 3., COUNTER_RESET),
            (5500, 4., NOT_RESET),
            (6500, 5., NOT_RESET),
        ][index];
        Sample {
            time_ms,
            start_time_ms: 0,
            value: if index == 2 {
                SampleValue::Float(count)
            } else {
                SampleValue::FloatHistogram(FloatHistogram {
                    reset_hint: hint,
                    count,
                    zero_count: count,
                    sum: count,
                    ..Default::default()
                })
            },
        }
    }

    for (name, expected) in [("irate", 2_f64), ("idelta", -7_f64)] {
        let engine = Engine::default();
        let expr = format!("{name}(counter_total[3s])");
        let query = engine
            .compile(
                expr.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = sample;
        let (answer, _) = collect(&query, &provider, range(3000, 7000, 2000));
        let [row] = &answer.series[..] else {
            panic!("expected one productive series")
        };
        let [point] = &row.points[..] else {
            panic!("only the first tick has a like-typed pair")
        };
        let OwnedValue::Histogram(value) = &point.value else {
            panic!("expected histogram")
        };
        assert_eq!(point.time_ms, 3000);
        assert_eq!(value.as_ref().count.to_bits(), expected.to_bits());
        assert_eq!(value.as_ref().sum.to_bits(), expected.to_bits());
        let notes: Vec<_> = answer.annotations.iter().map(|n| n.kind).collect();
        assert!(notes.contains(&AnnotationKind::MixedFloatsHistograms));
        assert_eq!(
            notes.contains(&AnnotationKind::NativeHistogramNotGauge),
            name == "idelta"
        );
        assert_eq!(notes.len(), if name == "irate" { 1 } else { 2 });
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        drop((answer, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn moving_float_and_scalar_maps_preserve_the_source_start_rate() {
    fn singleton(_: usize) -> Sample {
        Sample {
            time_ms: 1800,
            start_time_ms: 1000,
            value: SampleValue::Float(6.0),
        }
    }

    let engine = Engine::default();
    let control = Control::default();
    for start_timestamps in [false, true] {
        for delayed_name_removal in [false, true] {
            let query = engine
                .compile(
                    b"round(rate(counter_total[3s]) * 25 * 60) == 3000",
                    EngineOptions {
                        start_timestamps,
                        delayed_name_removal,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(1, 1, 1);
            provider.series[0].source.sample = singleton;
            let (answer, cost) = collect(&query, &provider, range(2000, 5000, 1000));
            let actual: Vec<_> = answer.series.iter().flat_map(floats).collect();
            let expected: Vec<_> = if start_timestamps {
                [2000, 3000]
                    .map(|time| (time, 3000.0_f64.to_bits()))
                    .to_vec()
            } else {
                Vec::new()
            };
            assert_eq!(actual, expected);
            assert!(answer.annotations.is_empty());
            assert_eq!(cost.statistics.samples.total_queryable_samples, 3);
            drop((answer, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn moving_rate_uses_a_single_source_start_only_inside_the_window() {
    fn singleton(_: usize) -> Sample {
        Sample {
            time_ms: 1800,
            start_time_ms: 1000,
            value: SampleValue::Float(6.),
        }
    }

    fn histogram(index: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 6.,
                sum: 12.,
                zero_count: 6.,
                ..Default::default()
            }),
            ..singleton(index)
        }
    }

    let engine = Engine::default();
    let query = engine
        .compile(
            b"rate(counter_total[3s])",
            EngineOptions {
                start_timestamps: true,
                ..Default::default()
            },
            &Control::default(),
        )
        .unwrap();
    for typed in [false, true] {
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.sample = if typed { histogram } else { singleton };
        let (answer, _) = collect(&query, &provider, range(2000, 5000, 1000));
        let points = &answer.series[0].points;
        assert_eq!(
            points.iter().map(|p| p.time_ms).collect::<Vec<_>>(),
            [2000, 3000]
        );
        for point in points.iter() {
            match &point.value {
                OwnedValue::Float(value) if !typed => assert_eq!(*value, 2.),
                OwnedValue::Histogram(value) if typed => {
                    assert_eq!(value.as_ref().count, 2.);
                    assert_eq!(value.as_ref().sum, 4.);
                }
                _ => panic!("unexpected rate output"),
            }
        }
        assert!(answer.annotations.iter().next().is_none());
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn moving_histogram_resets_use_the_hint_and_the_enabled_start_timestamp() {
    use crate::histogram::{COUNTER_RESET, FloatHistogram, NOT_RESET};

    fn histogram(index: usize) -> Sample {
        let (time_ms, start_time_ms, reset_hint) = [
            (1000, 200, NOT_RESET),
            (2000, 500, COUNTER_RESET),
            (3000, 2500, NOT_RESET),
        ][index];
        Sample {
            time_ms,
            start_time_ms,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint,
                count: 4.,
                zero_count: 4.,
                ..Default::default()
            }),
        }
    }

    for (starts, expected) in [(false, [1., 1., 0., 0.]), (true, [1., 2., 1., 0.])] {
        let control = Control::default();
        let engine = Engine::default();
        let query = engine
            .compile(
                b"resets(counter_total[3s])",
                EngineOptions {
                    start_timestamps: starts,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(3, 1, 1);
        provider.series[0].source.sample = histogram;
        let (result, _) = collect(&query, &provider, range(2000, 5000, 1000));
        assert_eq!(
            floats(&result.series[0]),
            [2000, 3000, 4000, 5000]
                .into_iter()
                .zip(expected.map(f64::to_bits))
                .collect::<Vec<_>>(),
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        drop((result, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn a_completed_moving_tick_keeps_its_memberships_when_the_next_read_fails() {
    let control = Control::default();
    let engine = Engine::default();
    for expr in [
        "changes(counter_total[2s])",
        "count_over_time(counter_total[2s])",
        "deriv(counter_total[2s])",
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(3, 1, 1);
        provider.series[0].source.fail_position = Some(3);
        let output = EngineAccounting::default().query();
        let mut sink = Collector::new(&output);
        let report =
            query.execute_reported(&provider, range(2000, 4000, 1000), &control, &mut sink);
        assert!(matches!(report.result, Err(ExecutionError::Evaluation(
            EvaluationError::Storage(StorageError::Provider(ref message))
        )) if message.as_ref() == b"injected page failure"));
        let stats = report.observations.statistics.samples;
        // The windows ending at 2s and 3s each contain two points.
        assert_eq!(
            (stats.total_queryable_samples, stats.samples_read),
            (4, 3),
            "{expr}"
        );
        assert!(sink.take().is_none());
        provider.assert_closed();
        drop((report, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn a_stored_window_counts_completed_members_and_stages_only_productive_values() {
    fn mixed(i: usize) -> Sample {
        let value = match i {
            0 => SampleValue::Float(99.), // Excluded left endpoint.
            1 => SampleValue::Float(9.),
            2 => SampleValue::FloatHistogram(Default::default()),
            _ => SampleValue::Float(7.),
        };
        Sample {
            value,
            ..crate::testing::test_storage::counter(i)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    for (fixed, request, ticks) in [
        (false, QueryRequest::Instant { time_ms: 4000 }, 1),
        (true, range(6000, 9000, 1000), 4),
    ] {
        let source = if fixed {
            "max_over_time(counter_total[3s] @ 4)"
        } else {
            "max_over_time(counter_total[3s])"
        };
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for fail_second in [false, true] {
            let mut provider = FixtureProvider::new(4, 1, 2);
            provider.series[0].source.sample = mixed;
            provider.series[1].source.fail_page = fail_second.then_some(0);
            let account = EngineAccounting::default().query();
            let report =
                query.collect_request_reported_in(&provider, request.into(), &control, &account);
            let counts = &provider.series[0].source.counters;
            assert_eq!(counts.opened.load(Ordering::Relaxed), 2);
            assert_eq!(counts.peak.load(Ordering::Relaxed), 1);
            let samples = report.observations.statistics.samples;
            if fail_second {
                assert!(report.result.is_err());
                assert!(report.annotations.is_empty());
                assert_eq!(report.observations.output_samples, 0);
                let complete = if fixed { 0 } else { 13 };
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    (complete, complete)
                );
            } else {
                let answer = report.result.as_ref().unwrap();
                assert_eq!(answer.series.len(), 2);
                for (series, value) in answer.series.iter().zip([9.0_f64, 4.0]) {
                    assert_eq!(series.points.len(), ticks);
                    for p in &series.points {
                        assert!(
                            matches!(p.value, OwnedValue::Float(f) if f.to_bits() == value.to_bits())
                        );
                    }
                }
                assert_eq!(
                    answer.annotations.iter().next().unwrap().kind,
                    AnnotationKind::HistogramIgnoredInMixedRange
                );
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    (16 * ticks as u64, 16)
                );
            }
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn computed_clock_maps_preserve_the_fixed_child_and_the_request_ticks() {
    let engine = Engine::default();
    let mut options = EngineOptions {
        start_timestamps: true,
        ..EngineOptions::default()
    };
    options.parser.experimental_functions = true;
    let ticks = [(1500, 1.5_f64), (2500, 2.5), (3500, 3.5)];
    for (expression, productive) in [
        ("timestamp(last_over_time(counter_total[2s] @ 3))", true),
        (
            "timestamp(last_over_time(counter_total[2s] @ 3) > 100)",
            false,
        ),
        (
            "start_timestamp(last_over_time(counter_total[2s] @ 3))",
            false,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options, &Control::default())
            .unwrap();
        let provider = FixtureProvider::new(5, 1, 1);
        let (answer, cost) = collect(&query, &provider, range(1500, 3500, 1000));
        assert!(answer.annotations.is_empty(), "{expression}");
        if productive {
            assert_eq!(answer.series.len(), 1);
            assert_eq!(
                floats(&answer.series[0]),
                ticks.map(|(t, v)| (t, v.to_bits()))
            );
        } else {
            assert!(answer.series.is_empty(), "{expression}");
        }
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
            1,
            "{expression}"
        );
        drop(answer);
        cost.assert_memory_released();
    }
}

#[test]
fn a_fixed_prediction_fits_at_each_request_tick_on_one_reader() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [(6100, 0.1), (7177, 0.2), (8000, 0.4)][index];
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }

    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"predict_linear(counter_total[2s] @ 8, 300.5)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(3, 1, 1);
    provider.series[0].source.sample = sample;
    let account = EngineAccounting::default().query();
    let report = query.collect_request_reported_in(
        &provider,
        range(8192, 11000, 1237).into(),
        &control,
        &account,
    );
    let answer = report.result.as_ref().unwrap();
    assert_eq!(answer.series.len(), 1);
    assert_eq!(
        floats(&answer.series[0]),
        [
            (8192, 0x4047_6f40_c04e_a67e),
            (9429, 0x4047_87bc_7493_13a7),
            (10666, 0x4047_a038_28d7_80db),
        ]
    );
    let stats = report.observations.statistics.samples;
    assert_eq!((stats.total_queryable_samples, stats.samples_read), (9, 3));
    assert_eq!(
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed),
        1
    );
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();

    let prediction = "predict_linear(counter_total[2s] @ 8, 300.5)";
    for (expression, expected) in [
        (
            format!("timestamp({prediction} < 47)"),
            vec![(8192, 8.192_f64.to_bits())],
        ),
        (
            format!("absent({prediction} < 47)"),
            vec![(9429, 1.0_f64.to_bits()), (10666, 1.0_f64.to_bits())],
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(3, 1, 1);
        provider.series[0].source.sample = sample;
        let (answer, cost) = collect(&query, &provider, range(8192, 11000, 1237));
        assert!(answer.annotations.is_empty(), "{expression}");
        assert_eq!(answer.series.len(), 1, "{expression}");
        assert_eq!(floats(&answer.series[0]), expected, "{expression}");
        let samples = cost.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (9, 3)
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
fn a_fixed_histogram_sum_replays_one_handle_and_publishes_once_per_tick() {
    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"sum_over_time(counter_total[3s] @ 4)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(4, 1, 2);
    provider.series[0].source.sample = |i| Sample {
        value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
            count: 1.0,
            sum: (i + 1) as f64,
            ..Default::default()
        }),
        ..crate::testing::test_storage::counter(i)
    };
    let account = EngineAccounting::default().query();
    let report = query.collect_request_reported_in(
        &provider,
        range(6000, 9000, 1000).into(),
        &control,
        &account,
    );
    let answer = report.result.as_ref().unwrap();
    assert_eq!(answer.series.len(), 2);
    for (tick, (h, f)) in answer.series[0]
        .points
        .iter()
        .zip(&answer.series[1].points)
        .enumerate()
    {
        assert_eq!(
            (h.time_ms, f.time_ms),
            (6000 + 1000 * tick as i64, h.time_ms)
        );
        let OwnedValue::Histogram(value) = &h.value else {
            panic!("expected histogram sum")
        };
        assert_eq!((value.as_ref().count, value.as_ref().sum), (3.0, 9.0));
        assert!(matches!(f.value, OwnedValue::Float(9.0)));
    }
    assert_eq!(answer.series[0].points.len(), 4);
    assert_eq!(answer.series[1].points.len(), 4);
    let counts = &provider.series[0].source.counters;
    assert_eq!(counts.opened.load(Ordering::Relaxed), 2);
    assert_eq!(counts.peak.load(Ordering::Relaxed), 1);
    let stats = report.observations.statistics.samples;
    assert_eq!(stats.total_queryable_samples, stats.samples_read * 4);
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();
}

#[test]
fn histogram_count_over_rate_preserves_bucket_resets_before_projection() {
    use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};

    fn sample<const RESET: bool>(index: usize) -> Sample {
        let (time_ms, buckets, sum) = [
            (500, [30., 40.], 190.),
            (1000, [15., 20.], 95.), // Excluded left endpoint.
            (2000, [1., 2.], 9.),
            (2250, [0.1, 0.2], f64::from_bits(STALE_NAN_BITS)),
            (3000, if RESET { [0.5, 4.5] } else { [1.5, 3.5] }, 14.),
            (4000, [3., 6.], 27.),
        ][index];
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                schema: CUSTOM_BUCKETS_SCHEMA,
                count: buckets.iter().sum(),
                sum,
                positive_spans: Some(
                    vec![Span {
                        offset: 1,
                        length: 2,
                    }]
                    .into(),
                ),
                positive_buckets: Some(buckets.to_vec().into()),
                custom_values: Some(vec![0., 2., 6.].into()),
                ..Default::default()
            }),
        }
    }

    let control = Control::default();
    for (expression, request, ticks) in [
        (
            "abs(histogram_count(rate(counter_total[3s])))",
            QueryRequest::Instant { time_ms: 4000 },
            1,
        ),
        (
            "abs(histogram_count(rate(counter_total[3s] @ 4)))",
            range(6000, 9000, 1000),
            4,
        ),
    ] {
        let query = Engine::default()
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(6, 1, 2);
        provider.series[0].source.sample = sample::<true>;
        provider.series[1].source.sample = sample::<false>;
        let (answer, work) = collect(&query, &provider, request);
        assert_eq!(answer.series.len(), 2);
        for (row, expected) in answer.series.iter().zip([4.0_f64, 3.0]) {
            assert_eq!(row.points.len(), ticks);
            assert!(
                floats(row)
                    .iter()
                    .all(|&(_, bits)| bits == expected.to_bits())
            );
        }
        assert_eq!(work.statistics.samples.samples_read, 66);
        assert_eq!(
            work.statistics.samples.total_queryable_samples,
            66 * ticks as u64
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .peak
                .load(Ordering::Relaxed),
            1
        );
    }
}

fn assert_overlapping_window_rows(
    query: &CompiledQuery,
    provider: &FixtureProvider,
    request: QueryRequest,
    provisional: usize,
) {
    let mut sink = Transaction::default();
    let report = query.execute_reported(provider, request, &Control::default(), &mut sink);
    assert!(matches!(
        report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
            "vector cannot contain metrics with the same labelset"
        )))
    ));
    assert_eq!(
        (sink.begins, sink.points, sink.commits, sink.aborts),
        (1, provisional, 0, 1)
    );
    assert!(report.annotations.is_empty());
    provider.assert_closed();
    report.observations.assert_memory_released();
}

#[test]
fn moving_windows_check_productive_output_labels_across_metric_names() {
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [false, true] {
        let query = engine
            .compile(
                br#"sum_over_time({job="worker"}[2s])"#,
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        for colliding in [false, true] {
            let mut provider = FixtureProvider::new(4, 1, 2);
            provider.filter_selectors = true;
            provider.series[0].labels[0].1 = b"a".to_vec();
            provider.series[1].labels[0].1 = b"b".to_vec();
            if colliding {
                provider.series[1].labels[1].1 = b"0".to_vec();
            }
            let request = range(2000, 4000, 1000);
            if colliding {
                // At 2, 3 and 4s the first member sums to 3, 5 and 7. Immediate
                // mode rejects the matrix (engine.go:2512-2515). Delayed cleanup
                // runs after the body (1249-1252), so those three points have
                // reached the sink. Abort discards them (netdata-promql.h:648-652).
                let provisional = if delayed { 3 } else { 0 };
                assert_overlapping_window_rows(&query, &provider, request, provisional);
            } else {
                let (answer, cost) = collect(&query, &provider, request);
                assert!(answer.annotations.is_empty());
                assert_eq!(answer.series.len(), 2);
                for (ordinal, row) in answer.series.iter().enumerate() {
                    let instance = ordinal.to_string();
                    let labels: Vec<_> = row
                        .labels
                        .0
                        .iter()
                        .map(|label| (&label.name[..], &label.value[..]))
                        .collect();
                    assert_eq!(
                        labels,
                        [
                            (b"instance".as_slice(), instance.as_bytes()),
                            (b"job", b"worker")
                        ]
                    );
                    assert_eq!(
                        floats(row),
                        [(2000, 3.0_f64), (3000, 5.), (4000, 7.)]
                            .map(|(time, value)| (time, value.to_bits()))
                    );
                }
                let samples = cost.statistics.samples;
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    (12, 8)
                );
                drop(answer);
                cost.assert_memory_released();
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
fn prepared_range_supplies_the_provider_bounds_and_the_moving_window() {
    struct ObservedBounds {
        data: FixtureProvider,
        bounds: std::cell::Cell<Option<TimeBounds>>,
    }
    impl Provider for ObservedBounds {
        type Query<'a> = <FixtureProvider as Provider>::Query<'a>;
        fn open(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Query<'_>, StorageError> {
            self.bounds.set(Some(bounds));
            self.data.open(bounds, control)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"count_over_time(counter_total[step()*3])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = ObservedBounds {
        data: FixtureProvider::new(10, 1, 1),
        bounds: Default::default(),
    };
    let report = query.collect_reported(&provider, range(6000, 10000, 2000), &control);
    let answer = report.result.unwrap();
    let bounds = provider.bounds.get().unwrap();
    assert_eq!((bounds.start_ms, bounds.end_ms), (1, 10000));
    assert_eq!(
        floats(&answer.series[0]),
        [6000, 8000, 10000].map(|time| (time, 6.0_f64.to_bits()))
    );
    assert_eq!(
        report
            .observations
            .statistics
            .samples
            .total_queryable_samples,
        18
    );
    assert_eq!(report.observations.statistics.samples.samples_read, 10);
    provider.data.assert_closed();
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_absence_uses_productive_values_and_keeps_child_memberships() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, missing, memberships) in [
        (
            "absent(counter_total{job=\"worker\"} > 2)",
            &[1000, 2000][..],
            4,
        ),
        ("absent(rate(counter_total[2s]))", &[1000][..], 7),
        (
            "absent(last_over_time(counter_total[1s]) > 2)",
            &[1000, 2000][..],
            4,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(4, 1, 1);
        let (answer, cost) = collect(&query, &provider, range(1000, 4000, 1000));
        assert_eq!(answer.series.len(), 1, "{expression}");
        let row = &answer.series[0];
        assert!(row.labels.0.is_empty(), "{expression}");
        let expected: Vec<_> = missing
            .iter()
            .map(|&time| (time, 1.0_f64.to_bits()))
            .collect();
        assert_eq!(floats(row), expected, "{expression}");
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, memberships,
            "{expression}"
        );
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn instant_absence_publishes_without_a_tick_major_range() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        "absent(nonexistent)",
        "absent(rate(nonexistent[2s]))",
        "absent_over_time(nonexistent[1s])",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(1, 1, 1);
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 5000 });
        assert_eq!(answer.series.len(), 1, "{expression}");
        assert!(answer.series[0].labels.0.is_empty(), "{expression}");
        assert_eq!(
            floats(&answer.series[0]),
            [(5000, 1.0_f64.to_bits())],
            "{expression}"
        );
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn absence_finishes_every_series_before_publishing_a_gap() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        b"absent(counter_total)".as_slice(),
        b"absent_over_time(counter_total[1s])",
        b"absent(counter_total > 0)",
        b"absent(last_over_time(counter_total[1s]) > 0)",
    ] {
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        let request = range(1000, 4000, 1000);
        let (answer, _) = collect(&query, &provider, request);
        assert!(answer.series.is_empty());
        drop(answer);
        provider.series[1].source.fail_page = Some(2);
        let output = EngineAccounting::default().query();
        let mut sink = Collector::new(&output);
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        assert!(matches!(report.result, Err(ExecutionError::Evaluation(
            EvaluationError::Storage(StorageError::Provider(ref error))
        )) if &error[..] == b"injected page failure"));
        assert!(sink.take().is_none());
        assert_eq!(report.observations.output_samples, 0);
        provider.assert_closed();
        drop((report, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn histogram_distribution_maps_compose_and_warn_on_empty_input() {
    use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};

    fn histogram(index: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(FloatHistogram {
                schema: CUSTOM_BUCKETS_SCHEMA,
                count: 4.0,
                sum: 12.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 1,
                        length: 1,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![4.0].into()),
                custom_values: Some(vec![0.0, 4.0].into()),
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    let engine = Engine::default();
    for (expression, expected) in [
        ("abs(histogram_quantile(0.5, counter_total))", 2.0_f64),
        (
            "histogram_fraction(0, 2, last_over_time(counter_total[3s]))",
            0.5,
        ),
        ("histogram_count(-last_over_time(counter_total[3s]))", -4.0),
        ("histogram_sum(last_over_time(counter_total[3s]) * 2)", 24.0),
        (
            "abs(histogram_count(last_over_time(counter_total[3s])))",
            4.0,
        ),
        (
            "abs(histogram_stdvar(last_over_time(counter_total[3s])))",
            1.0,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = histogram;
        let (answer, work) = collect(&query, &provider, range(2000, 4000, 1000));
        assert_eq!(
            floats(&answer.series[0]),
            [2000, 3000, 4000].map(|t| (t, expected.to_bits()))
        );
        assert!(answer.annotations.is_empty());
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        work.assert_memory_released();
    }

    let expression = b"histogram_fraction(0, 2, last_over_time(counter_total[3s]))";
    let ticks = range(2000, 4000, 1000);
    for delayed in [false, true] {
        let options = EngineOptions {
            start_timestamps: true,
            delayed_name_removal: delayed,
            ..EngineOptions::default()
        };
        let query = engine.compile(expression, options, &control).unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        provider.series[0].source.sample = histogram;
        let (answer, work) = collect(&query, &provider, ticks);
        let [row] = &answer.series[..] else {
            panic!("expected the member with histogram samples");
        };
        assert_eq!(
            floats(row),
            [2000, 3000, 4000].map(|t| (t, 0.5_f64.to_bits()))
        );
        assert_eq!(answer.annotations.len(), 1);
        let note = answer.annotations.get(0).expect("missing bucket label");
        assert_eq!(note.kind, AnnotationKind::BadBucketLabel);
        reference::check(&query, None, &answer, &work);
        drop((answer, query));
        engine.accounting.snapshot().assert_memory_released();
    }

    let query = engine
        .compile(
            b"histogram_quantile(2, missing)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(0, 1, 0);
    let (answer, work) = collect(&query, &provider, range(2000, 4000, 1000));
    assert!(answer.series.is_empty());
    assert_eq!(
        answer
            .annotations
            .iter()
            .map(|note| note.kind)
            .collect::<Vec<_>>(),
        [AnnotationKind::InvalidQuantile]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 0);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn terminal_window_profiles_keep_catalog_and_sample_error_order() {
    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"max_over_time(counter_total[3s])",
            EngineOptions {
                start_timestamps: true,
                delayed_name_removal: true,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    for request in [
        QueryRequest::Instant { time_ms: 4000 },
        range(3000, 5000, 1000),
    ] {
        for malformed_labels in [false, true] {
            let mut provider = FixtureProvider::new(5, 1, 2);
            if malformed_labels {
                provider.series[0].labels[0].0.clear();
            }
            provider.series[1].source.fail_page = Some(0);
            let account = EngineAccounting::default().query();
            let report =
                query.collect_request_reported_in(&provider, request.into(), &control, &account);
            let err = report.result.as_ref().unwrap_err();
            let opened = provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed);
            if malformed_labels {
                assert!(
                    matches!(
                        err,
                        ExecutionError::Evaluation(EvaluationError::Storage(
                            StorageError::Invalid("empty label name")
                        ))
                    ),
                    "{err:?}"
                );
                assert_eq!(opened, 0);
            } else {
                assert!(
                    matches!(err, ExecutionError::Evaluation(
                    EvaluationError::Storage(StorageError::Provider(message))
                ) if &message[..] == b"injected page failure"),
                    "{err:?}"
                );
                assert_eq!(opened, 2);
            }
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn rejected_range_modifier_precedes_storage_expansion() {
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    let query = Engine::default()
        .compile(
            b"predict_linear(counter_total[3s] smoothed, 4)",
            options,
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(4, 1, 1);
    provider.series[0].source.fail_page = Some(0);
    let account = EngineAccounting::default().query();
    let report = query.collect_request_reported_in(
        &provider,
        range(3000, 5000, 1000).into(),
        &control,
        &account,
    );
    assert!(
        matches!(&report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
            if &message[..] == b"smoothed modifier can only be used with: delta, increase, rate - not with predict_linear"),
        "{:?}",
        report.result.as_ref().err()
    );
    let samples = report.observations.statistics.samples;
    assert_eq!(
        (samples.samples_read, samples.total_queryable_samples),
        (0, 0)
    );
    assert_eq!(report.observations.output_samples, 0);
    assert_eq!(provider.counts.selections_opened.load(Ordering::Relaxed), 1);
    assert_eq!(provider.counts.series_opened.load(Ordering::Relaxed), 0);
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();
}

#[test]
fn fractional_offsets_keep_physical_membership_and_rate_extrapolation_distinct() {
    fn dense(index: usize) -> Sample {
        Sample {
            time_ms: 998 + index as i64,
            start_time_ms: 0,
            value: SampleValue::Float([5., 20., 23., 7., 11., 30.][index]),
        }
    }
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(6, 1, 1);
    provider.series[0].source.sample = dense;
    // At 1000ms the two physical members are 20 and 23. Go truncates a rate's
    // combined duration and offset for extrapolation, separately from membership.
    for (expression, values) in [
        ("sum(counter_total offset -0.0015)", [7., 11., 30.]),
        (
            "min_over_time(counter_total[0.0025] offset 0.0005)",
            [20., 7., 7.],
        ),
        (
            "delta(counter_total[0.0025] offset 0.0005)",
            [4.5, -24., 6.],
        ),
        (
            "delta(counter_total[0.00225] offset -0.00075)",
            [3., -16., 4.],
        ),
        ("absent_over_time(counter_total[0.0005])", [1., 1., 1.]),
    ] {
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        for (request, count) in [
            (QueryRequest::Instant { time_ms: 1000 }, 1),
            (range(1000, 1002, 1), 3),
        ] {
            let (answer, _) = collect(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{expression}");
            let expected: Vec<_> = values
                .into_iter()
                .take(count)
                .enumerate()
                .map(|(i, v): (usize, f64)| (1000 + i as i64, v.to_bits()))
                .collect();
            assert_eq!(floats(&answer.series[0]), expected, "{expression}");
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn fractional_anchored_and_smoothed_calls_share_physical_membership_and_arithmetic_clocks() {
    fn dense(index: usize) -> Sample {
        Sample {
            time_ms: 996 + index as i64,
            start_time_ms: 0,
            value: SampleValue::Float([4., 90., 5., 20., 23., 7., 11., 30.][index]),
        }
    }

    let engine = Engine::default();
    let mut provider = FixtureProvider::new(8, 1, 1);
    provider.series[0].source.sample = dense;
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    options.lookback_ms = 2;

    // At 1000 ms, 2.5 ms range + 0.5 ms offset puts the arithmetic start at 997.
    // The widened matrix admits 997 (value 90), so delta is 23 - 90 and three pairs change.
    for (function, modifier, expected) in [
        ("delta", "anchored", [-67.0f64, 2.0, -9.0]),
        ("delta", "smoothed", [-67.0f64, 2.0, -9.0]),
        ("changes", "anchored", [3.0f64; 3]),
    ] {
        for fixed in [false, true] {
            let at = if fixed { " @ 1" } else { "" };
            let expression =
                format!("{function}(counter_total[0.0025] {modifier} offset 0.0005{at})");
            let query = engine
                .compile(expression.as_bytes(), options, &Control::default())
                .unwrap();
            let (answer, _) = collect(&query, &provider, range(1000, 1002, 1));
            let expected = if fixed { [expected[0]; 3] } else { expected };
            assert_eq!(answer.series.len(), 1);
            let points: Vec<_> = expected
                .into_iter()
                .enumerate()
                .map(|(i, value)| (1000 + i as i64, value.to_bits()))
                .collect();
            assert_eq!(floats(&answer.series[0]), points, "{expression}");
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn moving_matrix_counts_its_first_live_point_once_across_overlapping_windows() {
    fn sparse(index: usize) -> Sample {
        Sample {
            time_ms: [999, 1001, 1002][index],
            start_time_ms: 0,
            value: SampleValue::Float(index as f64),
        }
    }

    let engine = Engine::default();
    let mut provider = FixtureProvider::new(3, 1, 1);
    provider.series[0].source.sample = sparse;
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    options.lookback_ms = 2;
    let query = engine
        .compile(
            b"delta(counter_total[0.0025] anchored offset 0.0005)",
            options,
            &Control::default(),
        )
        .unwrap();
    let (_, observations) = collect(&query, &provider, range(1000, 1002, 1));
    // The widened windows contain {999}, {999, 1001}, then all three points.
    let samples = observations.statistics.samples;
    assert_eq!(
        (samples.total_queryable_samples, samples.samples_read),
        (6, 3)
    );
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn smoothing_factor_errors_follow_member_order_across_ticks() {
    fn late(i: usize) -> Sample {
        let mut sample = doubled_counter(i);
        if i != 5 {
            sample.value = SampleValue::Float(f64::from_bits(STALE_NAN_BITS));
        }
        sample
    }
    fn early(i: usize) -> Sample {
        let mut sample = doubled_counter(i);
        if i != 3 {
            sample.value = SampleValue::Float(f64::from_bits(STALE_NAN_BITS));
        }
        sample
    }
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    let query = Engine::default()
        .compile(
            b"double_exponential_smoothing(counter_total[1s], time(), .5)",
            options,
            &control,
        )
        .unwrap();
    // Go reaches the first series' nonempty window before testing any factor for series two.
    for (first, second, suffix) in [
        (
            late as fn(usize) -> Sample,
            early as fn(usize) -> Sample,
            &b"6.000000"[..],
        ),
        (early, late, &b"4.000000"[..]),
    ] {
        let mut provider = FixtureProvider::new(6, 1, 2);
        provider.series[0].source.sample = first;
        provider.series[1].source.sample = second;
        let account = EngineAccounting::default().query();
        let report = query.collect_request_reported_in(
            &provider,
            range(4000, 6000, 1000).into(),
            &control,
            &account,
        );
        assert!(
            matches!(&report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
            if message.starts_with(b"invalid smoothing factor") && message.ends_with(suffix)),
            "{:?}",
            report.result.as_ref().err()
        );
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            0
        );
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn smoothing_fault_priority_follows_matrix_and_scalar_argument_phases() {
    fn half(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 2) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(0.5),
        }
    }
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    for (matrix, computed, body_reads) in [
        ("m[2s]", false, 3),
        ("m[2s] @ 2", false, 2),
        ("m[2s:1s]", true, 4),
    ] {
        let query = Engine::default()
            .compile(
                format!("double_exponential_smoothing({matrix}, scalar(sf), .5)").as_bytes(),
                options,
                &control,
            )
            .unwrap();
        for page in [1, 17] {
            for (setup, factor_fails) in [
                ("ok", true),
                ("open", true),
                ("expand", true),
                ("open", false),
                ("expand", false),
            ] {
                let mut provider = FixtureProvider::new(4, page, 2);
                provider.filter_selectors = true;
                provider.series[0].labels[0].1 = b"m".to_vec();
                provider.series[0].source.fail_open = setup == "open";
                provider.series[0].source.failure_message = Some(b"matrix open");
                if setup == "expand" {
                    provider.series[0].labels.insert(0, (vec![], vec![]));
                }
                provider.series[1].labels[0].1 = b"sf".to_vec();
                let sf = &mut provider.series[1].source;
                sf.sample = half;
                sf.count = if factor_fails { 2 } else { 3 };
                sf.fail_position = factor_fails.then(|| sf.count.div_ceil(page));
                sf.failure_message = Some(b"factor EOF");
                let mut sink = Transaction::default();
                let account = EngineAccounting::default().query();
                let report = query.execute_request_reported_in(
                    &provider,
                    range(2000, 4000, 1000).into(),
                    &control,
                    &mut sink,
                    &account,
                );
                let matrix_wins = setup != "ok" && (computed || !factor_fails);
                let error = report.result.as_ref().unwrap_err();
                if matrix_wins && setup == "expand" {
                    assert!(
                        matches!(
                            error,
                            ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Invalid("empty label name")
                            ))
                        ),
                        "{matrix} {error:?}"
                    );
                } else {
                    let text = if matrix_wins {
                        &b"matrix open"[..]
                    } else {
                        &b"factor EOF"[..]
                    };
                    assert!(
                        matches!(error, ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message))) if &message[..] == text),
                        "{matrix} {setup} {factor_fails} {page} {error:?}"
                    );
                }
                // sf contributes one point per completed tick. A failed raw function charges
                // those factors first. A failed subquery producer precedes both factors.
                let credits = if computed && matrix_wins {
                    0
                } else if factor_fails {
                    2
                } else {
                    3
                };
                let reads = credits + if setup == "ok" { body_reads } else { 0 };
                let samples = report.observations.statistics.samples;
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    (credits, reads),
                    "{matrix} {setup} {factor_fails} {page}"
                );
                assert_eq!((sink.commits, sink.aborts), (0, 1));
                provider.assert_closed();
                drop(report);
                account.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn parenthesized_matrix_arguments_fail_in_source_order() {
    // In a parameter, Go keeps `(m[2s])` and `((m+1)[2s:1s])` parenthesized: the call has no
    // matrix argument and evaluates its arguments left to right (engine.go 2184-2235). The
    // oracle gives these errors with faults on both selectors.
    fn half(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(0.5),
        }
    }
    const RANGE_MATRIX: &str = "cannot do range evaluation of matrix selector";
    const EXPANSION: &str = "empty label name";
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    let pl = "predict_linear((m[2s]), scalar(q))";
    let des = "double_exponential_smoothing((m[2s]), scalar(q), .5)";
    let qot_sub = "quantile_over_time(scalar(q), ((m+1)[2s:1s]))";
    // (call, range request, matrix failure: cursor open or expansion, scalar fails, error).
    let rows = [
        (pl, false, "open", true, "matrix fault"),
        (pl, false, "expand", true, EXPANSION),
        (pl, true, "open", true, RANGE_MATRIX),
        (pl, true, "", true, RANGE_MATRIX),
        (des, false, "open", true, "matrix fault"),
        // Smoothing defers a failed expansion for its parameters; the matrix still runs first.
        (des, false, "expand", true, EXPANSION),
        (des, true, "", true, RANGE_MATRIX),
        (qot_sub, false, "open", true, "scalar fault"),
        (qot_sub, true, "open", true, "scalar fault"),
        // Unchanged: quantile_over_time's matrix is its last argument; a subquery
        // argument of predict_linear is evaluated first either way.
        (
            "quantile_over_time(scalar(q), (m[2s]))",
            false,
            "open",
            true,
            "scalar fault",
        ),
        (
            "predict_linear(((m+1)[2s:1s]), scalar(q))",
            false,
            "open",
            true,
            "matrix fault",
        ),
        // Outside a parameter Go unwraps the parentheses: a real matrix waits for the scalar.
        (pl, false, "open", true, "scalar fault"),
    ];
    for (row, &(call, ranged, matrix, scalar_fails, expected)) in rows.iter().enumerate() {
        let text = if row + 1 == rows.len() {
            format!("sum({call})")
        } else {
            format!("quantile(scalar({call}), n)")
        };
        let query = Engine::default()
            .compile(text.as_bytes(), options, &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.filter_selectors = true;
            provider.series[0].labels[0].1 = b"m".to_vec();
            provider.series[0].source.fail_open = matrix == "open";
            provider.series[0].source.failure_message = Some(b"matrix fault");
            if matrix == "expand" {
                provider.series[0].labels.insert(0, (vec![], vec![]));
            }
            provider.series[1].labels[0].1 = b"q".to_vec();
            provider.series[1].source.sample = half;
            provider.series[1].source.fail_open = scalar_fails;
            provider.series[1].source.failure_message = Some(b"scalar fault");
            provider.series[2].labels[0].1 = b"n".to_vec();
            let mut sink = Transaction::default();
            let account = EngineAccounting::default().query();
            let request = if ranged {
                range(2000, 4000, 1000).into()
            } else {
                QueryRequest::Instant { time_ms: 4000 }.into()
            };
            let report = query
                .execute_request_reported_in(&provider, request, &control, &mut sink, &account);
            let error = report.result.as_ref().unwrap_err();
            let found = match error {
                ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(
                    message,
                ))) => &message[..],
                ExecutionError::Evaluation(EvaluationError::Runtime(message)) => &message[..],
                ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Invalid(
                    message,
                ))) => message.as_bytes(),
                other => panic!("{text} page {page}: {other:?}"),
            };
            assert_eq!(found, expected.as_bytes(), "{text} {ranged} page {page}");
            assert_eq!((sink.commits, sink.aborts), (0, 1));
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn smoothing_computed_matrix_order_and_late_producer_error() {
    fn sparse_a(index: usize) -> Sample {
        Sample {
            time_ms: [3000, 5000][index],
            start_time_ms: 0,
            value: SampleValue::Float(1.),
        }
    }
    fn sparse_b(_: usize) -> Sample {
        Sample {
            time_ms: 2000,
            start_time_ms: 0,
            value: SampleValue::Float(1.),
        }
    }
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    options.lookback_ms = 1000;
    for (matrix, expected_ordinals) in [("m[1s:1s]", [5, 2]), ("(abs(m))[1s:1s]", [2, 2])] {
        let query = Engine::default().compile(format!(
            "double_exponential_smoothing({matrix}, time() * (time() != bool 3) + .5 * (time() == bool 3), .5)"
        ).as_bytes(), options, &control).unwrap();
        for (reverse, first_invalid) in expected_ordinals.into_iter().enumerate() {
            let mut provider = FixtureProvider::new(1, 1, 2);
            for member in &mut provider.series {
                member.labels[0].1 = b"m".to_vec();
            }
            provider.series[reverse].source.sample = sparse_a;
            provider.series[reverse].source.count = 2;
            provider.series[1 - reverse].source.sample = sparse_b;
            let account = EngineAccounting::default().query();
            let report = query.collect_request_reported_in(
                &provider,
                range(2000, 5000, 1000).into(),
                &control,
                &account,
            );
            let ending = format!("{first_invalid}.000000");
            assert!(
                matches!(&report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) if message.ends_with(ending.as_bytes())),
                "{matrix} {reverse} {:?}",
                report.result.as_ref().err()
            );
            // Only m0's valid singleton at 3s precedes its 5s error; b fails on its first point.
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                u64::from(first_invalid == 5)
            );
            provider.assert_closed();
        }
    }

    options.lookback_ms = 300000;
    let query = Engine::default()
        .compile(
            b"double_exponential_smoothing(m[2s:1s],scalar(sf),.5)",
            options,
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(3, 1, 2);
    provider.filter_selectors = true;
    provider.series[0].labels[0].1 = b"m".to_vec();
    provider.series[0].source.fail_position = Some(3);
    provider.series[0].source.failure_message = Some(b"matrix EOF");
    provider.series[1].labels[0].1 = b"sf".to_vec();
    provider.series[1].source.count = 1;
    provider.series[1].source.sample = |_| Sample {
        time_ms: 2000,
        start_time_ms: 0,
        value: SampleValue::Float(0.5),
    };
    provider.series[1].source.fail_position = Some(1);
    let account = EngineAccounting::default().query();
    let mut sink = Transaction::default();
    let report = query.execute_request_reported_in(
        &provider,
        range(2000, 4000, 1000).into(),
        &control,
        &mut sink,
        &account,
    );
    assert!(
        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message))))
        if &message[..] == b"matrix EOF"),
        "{:?}",
        report.result.as_ref().err()
    );
    // Go does not credit the failed subquery producer or its lower-priority arguments.
    let samples = report.observations.statistics.samples;
    assert_eq!(
        (samples.total_queryable_samples, samples.samples_read),
        (0, 4)
    );
    assert_eq!((sink.commits, sink.aborts), (0, 1));
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();
}

#[test]
fn smoothing_fixed_matrix_and_terminal_argument_precedence() {
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    for (expression, error, credits) in [
        (
            "sum(double_exponential_smoothing(m[3s] @ 3, time()/4, .5))",
            "invalid smoothing factor. Expected: 0 < sf < 1, got: 1.000000",
            6,
        ),
        (
            "double_exponential_smoothing((topk(time()/0, m))[2s:1s], 1 >/ 1, .5)",
            "Scalar value +Inf overflows int64",
            0,
        ),
        (
            "double_exponential_smoothing((topk(1, m))[2s:1s], 1 >/ 1, .5)",
            "operator \">/\" not allowed for Scalar operations",
            0,
        ),
    ] {
        let q = Engine::default()
            .compile(expression.as_bytes(), options, &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].labels[0].1 = b"m".to_vec();
        let account = EngineAccounting::default().query();
        let mut sink = Transaction::default();
        let report = q.execute_request_reported_in(
            &provider,
            range(2000, 4000, 1000).into(),
            &control,
            &mut sink,
            &account,
        );
        assert!(
            matches!(&report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) if &message[..] == error.as_bytes()),
            "{expression} {:?}",
            report.result.as_ref().err()
        );
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            credits,
            "{expression}"
        );
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn failed_single_window_arithmetic_keeps_reads_and_stops_before_the_next_member() {
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    let query = Engine::default()
        .compile(
            b"double_exponential_smoothing(counter_total[3s], 0, 0.5)",
            options,
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(4, 1, 2);
    provider.series[1].source.fail_page = Some(0);
    let request = QueryRequest::Instant { time_ms: 4000 };
    let account = EngineAccounting::default().query();
    let report = query.collect_request_reported_in(&provider, request.into(), &control, &account);
    assert!(matches!(&report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
        if message.starts_with(b"invalid smoothing factor")));
    let stats = report.observations.statistics.samples;
    assert_eq!((stats.samples_read, stats.total_queryable_samples), (3, 0));
    assert_eq!(report.observations.output_samples, 0);
    assert_eq!(
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed),
        1
    );
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();
}

/// One window of eight points read at its end: the fourth float is a stale marker.
fn single_window_float(index: usize) -> Sample {
    Sample {
        value: SampleValue::Float(if index == 3 {
            f64::from_bits(STALE_NAN_BITS)
        } else {
            [1., 3., 2., 0., 5., 4., 6., 9.][index]
        }),
        ..crate::testing::test_storage::counter(index)
    }
}

/// A native histogram of two populated buckets; `sum` stale marks the whole sample stale.
fn single_window_native(index: usize, sum: f64) -> Sample {
    use crate::histogram::{FloatHistogram, Span};
    Sample {
        value: SampleValue::FloatHistogram(FloatHistogram {
            count: 3.0 * (index + 1) as f64,
            sum,
            positive_spans: Some(
                vec![Span {
                    offset: 0,
                    length: 2,
                }]
                .into(),
            ),
            positive_buckets: Some(vec![(index + 1) as f64, 2.0 * (index + 1) as f64].into()),
            ..Default::default()
        }),
        ..crate::testing::test_storage::counter(index)
    }
}

#[test]
fn single_windows_credit_each_live_member_once() {
    // The product figure that the kernel tests through `testing::live_window` do not pin.
    fn native(index: usize) -> Sample {
        single_window_native(index, (index + 1) as f64)
    }
    fn mixed(index: usize) -> Sample {
        if index % 2 == 0 {
            single_window_float(index)
        } else {
            native(index)
        }
    }
    fn stale_histograms(index: usize) -> Sample {
        if index == 0 {
            single_window_float(index)
        } else {
            single_window_native(index, f64::from_bits(STALE_NAN_BITS))
        }
    }
    // Floats weigh 1 and these histograms 12 each (`statistics::weight`, as Prometheus counts a
    // histogram's buckets and fields); stale samples are not read. Floats: 8 - 1 stale = 7.
    // Native: 8 x 12 = 96. Mixed: 4 floats + 4 x 12 = 52. Stale histograms: the one float.
    type Data = (fn(usize) -> Sample, u64);
    let float: Data = (single_window_float, 7);
    let native: Data = (native, 96);
    let mixed: Data = (mixed, 52);
    let stale: Data = (stale_histograms, 1);
    let control = Control::default();
    let options = EngineOptions {
        parser: crate::frontend::ast::ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let floats = [
        "sum_over_time",
        "avg_over_time",
        "count_over_time",
        "present_over_time",
        "min_over_time",
        "max_over_time",
        "last_over_time",
        "first_over_time",
        "stdvar_over_time",
        "stddev_over_time",
        "changes",
        "resets",
        "rate",
        "increase",
        "delta",
        "irate",
        "idelta",
        "deriv",
        "mad_over_time",
    ]
    .map(|function| (format!("{function}(counter_total[8s])"), float))
    .into_iter()
    .chain([
        ("predict_linear(counter_total[8s], 1)".to_owned(), float),
        (
            "quantile_over_time(0.5, counter_total[8s])".to_owned(),
            float,
        ),
    ]);
    let histograms = [
        "sum_over_time",
        "avg_over_time",
        "count_over_time",
        "last_over_time",
        "rate",
        "increase",
    ]
    .into_iter()
    .flat_map(|function| {
        [native, mixed, stale].map(|data| (format!("{function}(counter_total[8s])"), data))
    });
    for (expression, (sample, read)) in floats.chain(histograms) {
        let query = Engine::default()
            .compile(expression.as_bytes(), options, &control)
            .unwrap();
        // Page 3 leaves a partial last page.
        for page in [1, 3, 17, 1024] {
            let mut provider = FixtureProvider::new(8, page, 1);
            provider.series[0].source.sample = sample;
            let account = EngineAccounting::default().query();
            let report = query.collect_request_reported_in(
                &provider,
                QueryRequest::Instant { time_ms: 8000 }.into(),
                &control,
                &account,
            );
            report.result.as_ref().unwrap();
            assert_eq!(
                report.observations.statistics.samples.samples_read, read,
                "{expression} page={page}"
            );
            // One cursor reads every page and serves every replay pass of the kernel.
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1,
                "{expression} page={page}"
            );
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn single_window_provider_failure_credits_no_read_of_the_failed_window() {
    let control = Control::default();
    for expression in [
        "first_over_time(counter_total[8s])",
        "changes(counter_total[8s])",
        "min_over_time(counter_total[8s])",
        "deriv(counter_total[8s])",
    ] {
        let query = Engine::default()
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        // The page that holds the fifth point fails.
        for (page, fail_position) in [(1, 4), (3, 1), (17, 0)] {
            let mut provider = FixtureProvider::new(8, page, 1);
            provider.series[0].source.sample = single_window_float;
            provider.series[0].source.fail_position = Some(fail_position);
            let account = EngineAccounting::default().query();
            let report = query.collect_request_reported_in(
                &provider,
                QueryRequest::Instant { time_ms: 8000 }.into(),
                &control,
                &account,
            );
            assert!(
                matches!(&report.result, Err(ExecutionError::Evaluation(
                    EvaluationError::Storage(StorageError::Provider(message))
                )) if message.as_ref() == b"injected page failure"),
                "{expression} page={page}"
            );
            // A stored window counts its units while it reads and credits them only after the read
            // returned (`stored_window` `reduce_stored`); the provider error returns first. Prometheus
            // reports the same for this read failing at the fifth point: 0 queryable, 0 read.
            let samples = report.observations.statistics.samples;
            assert_eq!(
                (samples.total_queryable_samples, samples.samples_read),
                (0, 0),
                "{expression} page={page}"
            );
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn median_counts_overlap_once_per_window_and_opens_one_cursor_per_series() {
    let control = Control::default();
    let compiled = Engine::default()
        .compile(
            b"quantile_over_time(0.5,counter_total[4s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    for (step, units) in [(4000, 12), (2000, 20)] {
        let mut provider = FixtureProvider::new(12, 3, 1);
        provider.series[0].source.sample = |i| Sample {
            time_ms: (i as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(i as f64 + 1.),
        };
        let (actual, stats) = collect(&compiled, &provider, range(4000, 12000, step));
        assert_eq!(
            floats(&actual.series[0]),
            (4000..=12000)
                .step_by(step as usize)
                .map(|t| (t, (t as f64 / 1000. - 1.5).to_bits()))
                .collect::<Vec<_>>()
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        assert_eq!(stats.statistics.samples.total_queryable_samples, units);
        assert_eq!(stats.statistics.samples.samples_read, 12);
        stats.assert_memory_released();
    }
}

#[test]
fn moving_literal_filters_keep_source_ticks_memberships_and_rate_info() {
    let engine = Engine::default();
    let control = Control::default();
    let request = range(3000, 5000, 1000);
    for (expression, rows, expected, units, info) in [
        ("m > 3", 2, vec![(4000, 4.0), (5000, 5.0)], 6, false),
        ("rate(m[2s]) > 2", 0, vec![], 12, true),
        (
            "sum by(job)(100 * rate(m[2s]))",
            1,
            vec![(3000, 200.0), (4000, 200.0), (5000, 200.0)],
            12,
            true,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(5, 1, 2);
        for row in &mut provider.series {
            row.labels[0].1 = b"m".to_vec();
        }
        let account = EngineAccounting::default().query();
        let report =
            query.collect_request_reported_in(&provider, request.into(), &control, &account);
        let answer = report.result.as_ref().unwrap();
        assert_eq!(answer.series.len(), rows);
        for series in &answer.series {
            assert_eq!(
                floats(series),
                expected
                    .iter()
                    .map(|&(t, v): &(i64, f64)| (t, v.to_bits()))
                    .collect::<Vec<_>>()
            );
        }
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            units
        );
        let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
        let expected_notes = if info {
            vec![AnnotationKind::PossibleNonCounter]
        } else {
            vec![]
        };
        assert_eq!(notes, expected_notes);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            2
        );
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn parsed_range_folds_and_maps_account_memberships() {
    let engine = Engine::default();
    let control = Control::default();
    let request = range(600_000, 1_200_000, 15_000);
    let mut fetched: Vec<u64> = Vec::new();
    for (expression, avg) in [
        ("abs(rate(counter_total[5m]))", false),
        ("abs((avg_over_time(counter_total[5m])))", true),
    ] {
        fetched.clear();
        let q = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page_size in [1, 17, 1024] {
            let p = FixtureProvider::new(1_210, page_size, 2);
            let (answer, stats) = collect(&q, &p, request);
            assert_eq!(answer.series.len(), 2);
            assert!(answer.annotations.is_empty());
            assert_eq!(
                (
                    answer.header.start_ms,
                    answer.header.end_ms,
                    answer.header.step_ms
                ),
                (600_000, 1_200_000, 15_000)
            );
            for (index, row) in answer.series.iter().enumerate() {
                let id = index.to_string();
                let labels: Vec<_> = row
                    .labels
                    .0
                    .iter()
                    .map(|l| (&l.name[..], &l.value[..]))
                    .collect();
                assert_eq!(
                    labels,
                    [(b"instance".as_slice(), id.as_bytes()), (b"job", b"worker")]
                );
                let expected: Vec<_> = (600..=1200)
                    .step_by(15)
                    .map(|t| (t * 1000, if avg { t as f64 - 149.5 } else { 1. }.to_bits()))
                    .collect();
                assert_eq!(floats(row), expected);
            }
            let counts = &p.series[0].source.counters;
            assert_eq!(counts.opened.load(Ordering::Relaxed), 2);
            // Delivered points are counted once and must not depend on the provider page size.
            fetched.push(stats.samples_fetched);
            assert_eq!(stats.statistics.samples.total_queryable_samples, 24_600);
            // Each of the 41 ticks admits 300 points from each of the two sources.
            // At a 15s step, a point can be in 20 live rate windows.
            assert_eq!(p.counts.folds.load(Ordering::Relaxed), 24_600);
            assert_eq!(p.counts.max_windows.load(Ordering::Relaxed), 20);
            stats.assert_memory_released();
        }
        assert!(
            fetched.windows(2).all(|pair| pair[0] == pair[1]),
            "{fetched:?}"
        );
    }
}

#[test]
fn overlapping_increase_expires_each_reset_at_its_left_edge() {
    fn sample(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float([5.0, 1.0, 4.0, 1.0, 3.0, 5.0, 8.0, 1.0][index]),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let query = Engine::default()
        .compile(
            b"increase(counter_total[3s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(8, page_size, 1);
        provider.series[0].source.sample = sample;
        let (answer, stats) = collect(&query, &provider, range(4000, 8000, 2000));
        // The three windows are [1,4,1], [1,3,5], [5,8,1]. Their unscaled
        // differences are all 4. The first two windows start at 1 and
        // therefore use a 0.5s zero crossing. The last uses the full 1s left gap.
        assert_eq!(
            floats(&answer.series[0]),
            [
                (4000, 5.0_f64.to_bits()),
                (6000, 5.0_f64.to_bits()),
                (8000, 6.0_f64.to_bits())
            ]
        );
        assert_eq!(stats.statistics.samples.total_queryable_samples, 9);
        assert_eq!(stats.statistics.samples.samples_read, 7);
        assert_eq!(stats.samples_fetched, 7);
        drop(answer);
        stats.assert_memory_released();
    }
}

#[test]
fn wider_steps_reduce_average_fold_work_on_the_same_source_span() {
    let q = Engine::default()
        .compile(
            b"avg_over_time(counter_total[5m])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let p = FixtureProvider::new(1_210, 17, 2);
    let (answer, stats) = collect(&q, &p, range(600_000, 1_200_000, 60_000));
    assert_eq!(answer.series[0].points.len(), 11);
    assert_eq!(p.counts.folds.load(Ordering::Relaxed), 6600);
    assert_eq!(p.counts.max_windows.load(Ordering::Relaxed), 5);
    // The union of the 11 windows is (300s, 1200s] for each source.
    assert_eq!(stats.samples_fetched, 1800);
    drop(answer);
    stats.assert_memory_released();
}

#[test]
fn disjoint_instant_rate_releases_raw_history_during_acquisition() {
    let query = Engine::default()
        .compile(
            b"irate(counter_total[32s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for page_size in [1, 17, 1024] {
        let provider = FixtureProvider::new(64, page_size, 1);
        let (answer, stats) = collect(&query, &provider, range(32000, 64000, 32000));
        // The last two samples differ by one over one second in both disjoint windows.
        assert_eq!(
            floats(&answer.series[0]),
            [(32000, 1.0_f64.to_bits()), (64000, 1.0_f64.to_bits())]
        );
        assert_eq!(stats.statistics.samples.total_queryable_samples, 64);
        assert_eq!(stats.statistics.samples.samples_read, 64);
        assert_eq!(stats.samples_fetched, 64);
        drop(answer);
        stats.assert_memory_released();

        // Read the series' pinning cursor directly for the physical lifetime witness.
        let control = Control::default();
        let account = EngineAccounting::default().query();
        let source = &provider.series[0].source;
        let bounds = TimeBounds {
            start_ms: 1,
            end_ms: 64000,
        };
        let mut reader =
            crate::eval::series::open_cursor(source, bounds, &control, &account).unwrap();
        let mut row = crate::eval::series::Row::new(&control, &account);
        let scan = MovingScan {
            ticks: TimeBounds {
                start_ms: 32000,
                end_ms: 64000,
            },
            schedule: WindowSchedule {
                step_ms: 32000,
                width: 32000,
                range_ns: 32_000_000_000,
                max_windows: 1,
            },
            statistics_only: false,
        };
        let mut work = WindowWork::default();
        for tick in [32000, 64000] {
            scan.advance_disjoint_window(
                WindowOperator::Instant {
                    counter: true,
                    start_timestamps: false,
                },
                &mut reader,
                tick,
                None,
                &mut row,
                &mut work,
            )
            .unwrap()
            .expect("forward reduction");
            assert_eq!(reader.keep_from(), Some(tick + 1));
        }
        assert_eq!(source.counters.peak_pinned_pages.load(Ordering::Relaxed), 1);
        reader.close(&row).unwrap();
        drop((reader, row));
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn disjoint_delta_and_regression_fetch_each_input_once() {
    // Samples equal their time in seconds. Delta extrapolates the 31s endpoint
    // difference to 32s. The slope is one, with a one-second prediction horizon.
    for (expression, values) in [
        ("delta(counter_total[32s])", [32.0_f64; 2]),
        ("deriv(counter_total[32s])", [1.0; 2]),
        ("predict_linear(counter_total[32s], 1)", [33.0, 65.0]),
    ] {
        let query = Engine::default()
            .compile(
                expression.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        for page_size in [1, 17, 1024] {
            let provider = FixtureProvider::new(64, page_size, 1);
            let (answer, stats) = collect(&query, &provider, range(32000, 64000, 32000));
            assert_eq!(
                floats(&answer.series[0]),
                [(32000, values[0].to_bits()), (64000, values[1].to_bits())],
                "{expression}"
            );
            assert_eq!(stats.statistics.samples.total_queryable_samples, 64);
            assert_eq!(stats.samples_fetched, 64, "{expression}");
            drop(answer);
            stats.assert_memory_released();
        }
    }
}

#[test]
fn overlapping_regressions_use_the_request_clock_with_a_source_offset() {
    let query = Engine::default()
        .compile(
            b"predict_linear(counter_total[3s] offset 1s, time())",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let provider = FixtureProvider::new(8, 17, 1);
    let (answer, stats) = collect(&query, &provider, range(5000, 9000, 2000));
    // At request tick T, the last source time is T-1s. The source value equals
    // its time, so the slope is 1, the intercept is T, and the horizon is T.
    assert_eq!(
        floats(&answer.series[0]),
        [
            (5000, 10.0_f64.to_bits()),
            (7000, 14.0_f64.to_bits()),
            (9000, 18.0_f64.to_bits())
        ]
    );
    assert_eq!(stats.statistics.samples.total_queryable_samples, 9);
    drop(answer);
    stats.assert_memory_released();
}

#[test]
fn windows_expire_counts_pairs_and_first_operands_across_gaps() {
    fn sample(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(
                [
                    1.0,
                    2.0,
                    f64::from_bits(STALE_NAN_BITS),
                    4.0,
                    5.0,
                    f64::from_bits(STALE_NAN_BITS),
                    2.0,
                    3.0,
                ][index],
            ),
        }
    }

    // At 6s, (2s, 6s] holds only 4s and 5s. Go functions.go:545–549,
    // 588–625 caps the 2s left gap at 0.5s and keeps the 1s right gap.
    // The unit slope gives 2.5 over the window and 2.5 / 4 per second.
    // The others span 3s plus a 1s left gap. At 7s and 8s the fall 5 -> 2
    // adds a reset correction of 5 to the raw difference of -2.
    for (name, values) in [
        ("irate", [1.0_f64; 5]),
        ("idelta", [2.0, 1.0, 1.0, -3.0, 1.0]),
        ("count_over_time", [3.0, 3.0, 2.0, 3.0, 3.0]),
        ("present_over_time", [1.0; 5]),
        // The markers at 3s and 6s cannot open or end a live interval.
        ("first_over_time", [1.0, 2.0, 4.0, 4.0, 5.0]),
        ("last_over_time", [4.0, 5.0, 5.0, 2.0, 3.0]),
        ("changes", [2.0, 2.0, 1.0, 2.0, 2.0]),
        ("resets", [0.0, 0.0, 0.0, 1.0, 1.0]),
        ("delta", [4.0, 4.0, 2.5, -8.0 / 3.0, -8.0 / 3.0]),
        ("increase", [4.0, 4.0, 2.5, 4.0, 4.0]),
        ("rate", [1.0, 1.0, 0.625, 1.0, 1.0]),
    ] {
        let query = Engine::default()
            .compile(
                format!("{name}(counter_total[4s])").as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        for page_size in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(8, page_size, 1);
            provider.series[0].source.sample = sample;
            let (answer, stats) = collect(&query, &provider, range(4000, 8000, 1000));
            let expected = values.map(f64::to_bits);
            assert_eq!(
                floats(&answer.series[0])
                    .iter()
                    .map(|point| point.1)
                    .collect::<Vec<_>>(),
                expected,
                "{name}"
            );
            // The five windows have 3, 3, 2, 3 and 3 live members. All eight
            // stored positions are visited once. The two stale markers add no credits.
            assert_eq!(stats.statistics.samples.total_queryable_samples, 14);
            assert_eq!(stats.statistics.samples.samples_read, 6);
            assert_eq!(stats.samples_fetched, 8);
            drop(answer);
            stats.assert_memory_released();
        }
    }

    // Three identical members contribute 1 each at 4s and 8s. The
    // overlapping schedule also sees 3 * 0.625 at 6s and two more
    // logical participations per member, with the same physical reads.
    let query = Engine::default()
        .compile(
            b"sum(rate(counter_total[4s]))",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for (step, units) in [(4000, 6), (2000, 8)] {
        let mut provider = FixtureProvider::new(8, 1, 3);
        for series in &mut provider.series {
            series.source.sample = sample;
        }
        let (answer, stats) = collect(&query, &provider, range(4000, 8000, step));
        let mut expected = vec![(4000, 3.0_f64.to_bits()), (8000, 3.0_f64.to_bits())];
        if step == 2000 {
            expected.insert(1, (6000, 1.875_f64.to_bits()));
        }
        assert_eq!(answer.series.len(), 1);
        assert_eq!(floats(&answer.series[0]), expected);
        assert_eq!(stats.statistics.samples.total_queryable_samples, 3 * units);
        assert_eq!(stats.statistics.samples.samples_read, 3 * 6);
        assert_eq!(stats.samples_fetched, 3 * 8);
        drop(answer);
        stats.assert_memory_released();
    }
}

#[test]
fn disjoint_numerical_windows_keep_live_nan_mixed_and_overflow_rules() {
    fn sample(index: usize) -> Sample {
        let value = match index {
            0 => SampleValue::Float(3.0),
            1 | 4 | 11 => SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            2 => SampleValue::Float(7.0),
            3 => SampleValue::FloatHistogram(Default::default()),
            5 => SampleValue::Float(4.0),
            6 => SampleValue::Float(f64::NAN),
            7 | 8 => SampleValue::Float(1.0),
            _ => SampleValue::Float(f64::MAX),
        };
        Sample {
            value,
            ..crate::testing::test_storage::counter(index)
        }
    }

    for (name, first, last) in [
        ("sum", 10.0, f64::INFINITY),
        ("avg", 5.0, f64::MAX),
        ("stdvar", 4.0, 0.0),
        ("stddev", 2.0, 0.0),
    ] {
        let query = Engine::default()
            .compile(
                format!("{name}_over_time(counter_total[3s])").as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let mut provider = FixtureProvider::new(12, 1, 1);
        provider.series[0].source.sample = sample;
        let (answer, stats, account) =
            collect_with_account(&query, &provider, range(3000, 12000, 3000));
        // (3, 7) have population variance 4. Only variance and deviation keep
        // the singleton float in the mixed window. The last mean avoids MAX + MAX.
        let mut points = floats(&answer.series[0]).into_iter();
        assert_eq!(points.next(), Some((3000, f64::to_bits(first))), "{name}");
        let note = if matches!(name, "stdvar" | "stddev") {
            assert_eq!(points.next(), Some((6000, 0.0_f64.to_bits())));
            AnnotationKind::HistogramIgnoredInMixedRange
        } else {
            AnnotationKind::MixedFloatsHistograms
        };
        assert_eq!(
            answer
                .annotations
                .iter()
                .map(|note| note.kind)
                .collect::<Vec<_>>(),
            [note]
        );
        let (time, bits) = points.next().unwrap();
        assert_eq!(time, 9000);
        assert!(f64::from_bits(bits).is_nan());
        assert_eq!(points.next(), Some((12000, last.to_bits())), "{name}");
        assert_eq!(points.next(), None);
        // Eight live floats plus one empty histogram weighing eleven units.
        let samples = stats.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (19, 19)
        );
        assert_eq!(stats.samples_fetched, 12);
        // The delivery snapshot still includes the mixed-window annotation.
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn disjoint_float_average_reads_gap_points_without_folding_or_replaying_them() {
    let query = Engine::default()
        .compile(
            b"avg_over_time(counter_total[2s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for page_size in [1, 17] {
        let provider = FixtureProvider::new(8, page_size, 1);
        let (answer, stats) = collect(&query, &provider, range(2000, 8000, 3000));
        // The open-left windows contain (1, 2), (4, 5), and (7, 8). The scan still
        // reaches 3 and 6 across the gaps, but they neither participate nor get replayed.
        assert_eq!(
            floats(&answer.series[0]),
            [
                (2000, 1.5_f64.to_bits()),
                (5000, 4.5_f64.to_bits()),
                (8000, 7.5_f64.to_bits()),
            ]
        );
        assert_eq!(stats.statistics.samples.total_queryable_samples, 6);
        assert_eq!(stats.statistics.samples.samples_read, 6);
        assert_eq!(stats.samples_fetched, 8);
        drop(answer);
        stats.assert_memory_released();
    }
}

#[test]
fn overlapping_executions_of_one_compiled_query_keep_their_own_driver_and_grid() {
    use std::{sync::mpsc, time::Duration};
    struct Paused<'a> {
        source: &'a FixtureProvider,
        entered: mpsc::SyncSender<()>,
        resume: mpsc::Receiver<()>,
    }
    impl Provider for Paused<'_> {
        type Query<'a>
            = crate::testing::test_storage::FixtureQuery<'a>
        where
            Self: 'a;
        fn open(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Query<'_>, StorageError> {
            self.entered.send(()).unwrap();
            self.resume.recv_timeout(Duration::from_secs(30)).unwrap();
            self.source.open(bounds, control)
        }
    }
    let engine = Engine::default();
    let q = engine
        .compile(
            b"avg_over_time(counter_total[4s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let source = FixtureProvider::new(12, 1, 1);
    let (entered, waiting) = mpsc::sync_channel(1);
    let (resume, paused) = mpsc::sync_channel(1);
    let private = std::thread::scope(|scope| {
        let query = &q;
        let p = Paused {
            source: &source,
            entered,
            resume: paused,
        };
        let pending = scope.spawn(move || {
            query
                .collect_reported(&p, range(4000, 6000, 1000), &Control::default())
                .result
                .unwrap()
        });
        waiting.recv_timeout(Duration::from_secs(30)).unwrap();
        let current = q
            .collect_reported(&source, range(8000, 8000, 1000), &Control::default())
            .result
            .unwrap();
        resume.send(()).unwrap();
        assert_eq!(floats(&current.series[0]), [(8000, 6.5_f64.to_bits())]);
        pending.join().unwrap()
    });
    assert_eq!(
        floats(&private.series[0]),
        [
            (4000, 2.5_f64.to_bits()),
            (5000, 3.5_f64.to_bits()),
            (6000, 4.5_f64.to_bits())
        ]
    );
    assert_eq!(engine.accounting.snapshot().peak_executions, 2);
    source.assert_closed();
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

fn sparse_counter(i: usize) -> Sample {
    Sample {
        time_ms: [0, 1000, 2000, 2500, 3000, 4000, 8500][i],
        start_time_ms: 0,
        value: SampleValue::Float(
            [
                99.,
                18_014_398_509_481_984.,
                0.,
                f64::from_bits(STALE_NAN_BITS),
                1.,
                0.,
                4.,
            ][i],
        ),
    }
}

#[test]
fn parsed_rate_preserves_reset_order_gaps_and_non_counter_info() {
    let engine = Engine::default();
    let control = Control::default();
    let q = engine
        .compile(b"abs(rate(m[4s]))", EngineOptions::default(), &control)
        .unwrap();
    let request = range(4000, 12_000, 2000);
    let provider = |size| {
        let mut p = FixtureProvider::new(7, size, 1);
        p.series[0].labels[0].1 = b"m".to_vec();
        p.series[0].source.sample = sparse_counter;
        p
    };
    for size in [1, 17, 1024] {
        let (answer, stats) = collect(&q, &provider(size), request);
        let points = floats(&answer.series[0]);
        assert_eq!(points[0], (4000, (1.0f64 / 3.0).to_bits()));
        assert!(points.iter().all(|(t, _)| *t < 8000));
        reference::check(&q, None, &answer, &stats);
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
fn dynamic_histogram_quantile_keeps_distinct_empty_roster_warnings() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"histogram_quantile(time(), missing @ 3)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let request = range(2000, 4000, 1000);
    let (actual, observed) = collect(&query, &FixtureProvider::new(0, 1, 0), request);
    assert!(actual.series.is_empty());
    assert_eq!(actual.annotations.len(), 3);
    reference::check(&query, None, &actual, &observed);
    assert_eq!(observed.statistics.samples.total_queryable_samples, 0);
    drop((actual, query, observed));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn nested_subqueries_use_each_producers_aligned_grid() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, expected) in [
        (
            "sum_over_time(sum_over_time(counter_total[2s:1s])[2s:1s])",
            8.,
        ),
        (
            "sum_over_time(sum_over_time((counter_total + counter_total)[2s:1s])[2s:1s])",
            16.,
        ),
        (
            "sum_over_time(sum_over_time((counter_total + counter_total + counter_total)[2s:1s])[2s:1s])",
            24.,
        ),
        (
            "sum_over_time(sum_over_time(counter_total[2s:1s] @ 2)[2s:1s])",
            6.,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(4, 1, 1);
        let (answer, cost) = collect(&query, &provider, QueryRequest::Instant { time_ms: 3000 });
        // The outer window counts two sums, regardless of how many binary operands produced them.
        assert_eq!(
            floats(&answer.series[0]),
            [(3000, f64::to_bits(expected))],
            "{expression}"
        );
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, 2,
            "{expression}"
        );
        assert!(answer.annotations.is_empty());
        drop((answer, query));
        cost.assert_memory_released();
    }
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
fn mapped_computed_windows_expose_the_name_until_delayed_cleanup() {
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [true, false] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..Default::default()
        };
        for (expr, copied) in [
            ("-sum_over_time(counter_total[2s:1s])", false),
            (
                r#"label_replace(-last_over_time(counter_total[2s:1s]), "src", "$1", "__name__", "(.+)")"#,
                delayed,
            ),
        ] {
            let query = engine.compile(expr.as_bytes(), options, &control).unwrap();
            let (answer, _) = collect(
                &query,
                &FixtureProvider::new(3, 1, 1),
                range(2000, 3000, 1000),
            );
            let [series] = &answer.series[..] else {
                panic!("one productive window")
            };
            assert!(
                !series
                    .labels
                    .0
                    .iter()
                    .any(|label| &*label.name == b"__name__"),
                "{expr}"
            );
            assert_eq!(
                series
                    .labels
                    .0
                    .iter()
                    .find(|label| &*label.name == b"src")
                    .map(|l| &l.value[..]),
                copied.then_some(&b"counter_total"[..]),
                "{expr}"
            );
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn direct_timestamp_inside_a_fixed_subquery_uses_the_selector_reference() {
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum_over_time(timestamp(timestamp(counter_total @ 999))[10s:1s] @ 10)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = |_| Sample {
        time_ms: 999_000,
        start_time_ms: 0,
        value: SampleValue::Float(1.0),
    };
    let (answer, cost) = collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    // The inner timestamp reads the point at 999s once. The outer timestamp stamps ticks 1s through 10s.
    assert_eq!(floats(&answer.series[0]), [(1000, 55.0_f64.to_bits())]);
    let stats = cost.statistics.samples;
    assert_eq!((stats.total_queryable_samples, stats.samples_read), (10, 1));
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_ranges_consume_stored_window_values_and_empty_windows() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, value, units) in [
        (
            "present_over_time(last_over_time(counter_total[1s])[2s:1s])",
            Some(1.),
            2,
        ),
        (
            "avg_over_time(last_over_time(counter_total[1s])[2s:1s])",
            Some(2.5),
            2,
        ),
        ("absent_over_time(rate(missing[2s])[2s:1s])", Some(1.), 0),
        ("present_over_time(rate(missing[2s])[2s:1s])", None, 0),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.filter_selectors = true;
        let (answer, cost) = collect(&query, &provider, QueryRequest::Instant { time_ms: 3000 });
        // The inner last returns 2 at 2s and 3 at 3s. The missing rate produces no inner members.
        if let Some(value) = value {
            assert_eq!(answer.series.len(), 1, "{expression}");
            assert_eq!(
                floats(&answer.series[0]),
                [(3000, f64::to_bits(value))],
                "{expression}"
            );
        } else {
            assert!(answer.series.is_empty(), "{expression}");
        }
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, units,
            "{expression}"
        );
        drop((answer, query));
        cost.assert_memory_released();
    }
}

#[test]
fn an_empty_aligned_subquery_opens_its_input_without_reading_a_point() {
    let control = Control::default();
    let engine = Engine::default();
    // At 12m the open interval (11m,12m] contains no multiple of five minutes.
    for expression in [
        "min_over_time((topk(1, counter_total))[1m:5m])",
        "counter_total[1m:5m]",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.fail_page = Some(0);
        let (answer, cost) = collect(
            &query,
            &provider,
            QueryRequest::Instant { time_ms: 720_000 },
        );
        assert!(answer.series.is_empty(), "{expression}");
        assert_eq!(cost.statistics.samples.total_queryable_samples, 0);
        assert_eq!(cost.samples_fetched, 0);
        assert!(provider.counts.selections_opened.load(Ordering::Relaxed) > 0);
        drop((answer, query));
        cost.assert_memory_released();
    }
}

#[test]
fn a_subquery_without_a_step_evaluates_and_refuses_nothing_below_it() {
    // At 3s and 4s the windows (2s,3s] and (3s,4s] hold no multiple of five seconds. Go returns
    // an empty matrix before it looks at the expression (engine.go:2116), so an input that
    // cannot be opened, would warn, fail or be refused shows nothing. Expected answers:
    // Prometheus v0.315.0 through the conformance oracle.
    let control = Control::default();
    let engine = Engine::default();
    let options = EngineOptions {
        parser: crate::frontend::ast::ParserOptions {
            experimental_functions: true,
            extended_range_selectors: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let one = 1f64.to_bits();
    for page in [1, 17, 1024] {
        for input in [
            "counter_total",
            "counter_total @ start()",
            "counter_total smoothed",
            "timestamp(counter_total)",
            "last_over_time(counter_total[1s])",
            "last_over_time(counter_total[1s] @ 5)",
            "last_over_time(counter_total[1s] anchored)",
            "rate(counter_total[1s] smoothed)",
            "sort(counter_total)",
            "quantile(2, counter_total)",
            "sum by (instance) (counter_total)",
            "(-counter_total)",
            "(counter_total + counter_total)",
            r#"label_replace(counter_total, "a", "$1", "instance", "(")"#,
            r#"label_replace(counter_total, "instance", "same", "", "")"#,
            "double_exponential_smoothing(counter_total[3s], 5, 7)",
            "max_over_time(counter_total[2s:1s])",
            "last_over_time(last_over_time(counter_total[1s])[1s:5s])",
        ] {
            for (call, reports_absence) in [
                (format!("last_over_time({input}[1s:5s])"), false),
                (format!("sum(count_over_time({input}[1s:5s]))"), false),
                (
                    format!("quantile_over_time(scalar(vector(0.5)), {input}[1s:5s])"),
                    false,
                ),
                (
                    format!("last_over_time(max_over_time({input}[1s:5s])[2s:1s])"),
                    false,
                ),
                (format!("absent_over_time({input}[1s:5s])"), true),
            ] {
                let query = engine.compile(call.as_bytes(), options, &control).unwrap();
                for (request, points) in [
                    (QueryRequest::Instant { time_ms: 3000 }, &[(3000, one)][..]),
                    (range(3000, 4000, 1000), &[(3000, one), (4000, one)]),
                ] {
                    let mut provider = FixtureProvider::new(4, page, 2);
                    for series in &mut provider.series {
                        series.source.fail_open = true;
                    }
                    let (answer, cost) = collect(&query, &provider, request);
                    let rows: Vec<_> = answer.series.iter().map(floats).collect();
                    let expected: Vec<_> = reports_absence
                        .then(|| points.to_vec())
                        .into_iter()
                        .collect();
                    assert_eq!(rows, expected, "{call}/{page}");
                    assert!(answer.annotations.is_empty(), "{call}/{page}");
                    assert_eq!(cost.statistics.samples.total_queryable_samples, 0);
                    assert_eq!(cost.samples_fetched, 0, "{call}/{page}");
                    drop(answer);
                    cost.assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn a_fixed_subquery_reads_nothing_from_windows_beyond_the_data_of_the_query() {
    // The clock of `[1s:5s] @ 4` over 6s..18s starts at 5s, but the query reads no data after
    // 4s (engine.go:1982). Expected answers: Prometheus v0.315.0 through the conformance oracle.
    let control = Control::default();
    let engine = Engine::default();
    let one = 1f64.to_bits();
    let absent = [(6000, one), (12000, one), (18000, one)];
    for page in [1, 17, 1024] {
        for input in [
            "last_over_time(counter_total[1s])",
            "abs(last_over_time(counter_total[1s]))",
            "sum by (instance) (rate(counter_total[1s]))",
            "quantile_over_time(0.5, counter_total[1s])",
            "deriv(counter_total[1s])",
        ] {
            for (call, expected) in [
                (format!("predict_linear({input}[1s:5s] @ 4, 5)"), None),
                (
                    format!("quantile_over_time(1 / time(), {input}[1s:5s] @ 4)"),
                    None,
                ),
                (
                    format!("absent(predict_linear({input}[1s:5s] @ 4, time()))"),
                    Some(absent.to_vec()),
                ),
            ] {
                let query = engine
                    .compile(call.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let provider = FixtureProvider::new(20, page, 2);
                let (answer, cost) = collect(&query, &provider, range(6000, 18000, 6000));
                let rows: Vec<_> = answer.series.iter().map(floats).collect();
                assert_eq!(
                    rows,
                    expected.into_iter().collect::<Vec<_>>(),
                    "{call}/{page}"
                );
                assert!(answer.annotations.is_empty(), "{call}/{page}");
                assert_eq!(cost.statistics.samples.total_queryable_samples, 0);
                assert_eq!(cost.samples_fetched, 0, "{call}/{page}");
                drop(answer);
                cost.assert_memory_released();
            }
        }
    }
}

#[test]
fn a_fixed_subquery_passes_the_samples_before_the_end_that_no_step_reads() {
    // The clock of `[1s:3s] @ 10` has steps at 9s and 12s. The lookup at 12s lies past the end of
    // the selector's range, and the sample at 10s was never read. Expected answers: Prometheus
    // v0.315.0 through the conformance oracle.
    fn histogram(index: usize) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 1.0,
                sum: 1.0,
                zero_count: 1.0,
                ..Default::default()
            }),
        }
    }
    let options = EngineOptions {
        lookback_ms: 1000,
        ..Default::default()
    };
    let control = Control::default();
    let engine = Engine::default();
    let one = 1f64.to_bits();
    let constant: Vec<_> = (6..=12).map(|second| (second * 1000, one)).collect();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(20, page, 1);
        provider.series[0].source.sample = histogram;
        for (expression, expected) in [
            ("predict_linear(count(counter_total)[1s:3s] @ 10, 5)", None),
            (
                "predict_linear(count(counter_total)[5s:3s] @ 10, 5)",
                Some(&constant),
            ),
            (
                "quantile_over_time(1 / time(), group(counter_total)[5s:3s] @ 10)",
                Some(&constant),
            ),
        ] {
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            let (answer, cost) = collect(&query, &provider, range(6000, 12000, 1000));
            let rows: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(
                rows.iter().collect::<Vec<_>>(),
                expected.into_iter().collect::<Vec<_>>(),
                "{expression}/{page}"
            );
            drop(answer);
            cost.assert_memory_released();
        }
    }
}

#[test]
fn absent_over_time_of_a_subquery_accepts_rows_that_differ_only_in_their_name() {
    // Go answers before it checks the matrix for equal label sets (engine.go:2473, 2512).
    // Expected answers: Prometheus v0.315.0 through the conformance oracle.
    let control = Control::default();
    let engine = Engine::default();
    let both = r#"{__name__=~"m|n"}"#;
    let one = |time| Some(vec![(time, 1f64.to_bits())]);
    for page in [1, 17, 1024] {
        for (expression, expected) in [
            (format!("absent_over_time({both}[2s:1s])"), None),
            (format!("sum(absent_over_time({both}[2s:1s]))"), None),
            (
                format!("absent_over_time((last_over_time({both}[1s]))[2s:1s])"),
                None,
            ),
            (
                format!("absent_over_time({both}[1s:1s] offset 3s)"),
                one(3000),
            ),
            (
                format!("max_over_time(absent_over_time({both}[1s:1s])[4s:1s])"),
                one(3000),
            ),
        ] {
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(3, page, 2);
            for (series, name) in provider.series.iter_mut().zip([b"m", b"n"]) {
                series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
            }
            let (answer, cost) =
                collect(&query, &provider, QueryRequest::Instant { time_ms: 3000 });
            let rows: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(
                rows,
                expected.into_iter().collect::<Vec<_>>(),
                "{expression}/{page}"
            );
            drop(answer);
            cost.assert_memory_released();
        }
    }
}

#[test]
fn a_range_function_reads_the_rows_of_a_subquery_in_the_order_of_its_matrix() {
    // Go completes the matrix of a subquery before a range function walks it. A selector, a
    // range function and a rewrite in place leave storage order (engine.go:1888, 2316), an
    // aggregation the order of each group's first member with a point (1651). Expected values:
    // Prometheus v0.315.0 through the conformance oracle, except for `abs`, whose map has no
    // order in Go: first seen, first placed.
    fn after<const SECONDS: i64>(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + SECONDS) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(1.0),
        }
    }
    let samples: [fn(usize) -> Sample; 4] = [after::<9>, after::<3>, after::<1>, after::<2>];
    let provider = |page| {
        let mut provider = FixtureProvider::new(5, page, 4);
        for (index, series) in provider.series.iter_mut().enumerate() {
            series.labels = vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (
                    b"g".to_vec(),
                    if index % 2 == 0 {
                        b"two".to_vec()
                    } else {
                        b"one".to_vec()
                    },
                ),
                (b"z".to_vec(), index.to_string().into_bytes()),
            ];
            series.source.sample = samples[index];
        }
        provider
    };
    let options = EngineOptions {
        parser: crate::frontend::ast::ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let instant = QueryRequest::Instant { time_ms: 5000 };
    let over_time = range(3000, 5000, 1000);
    let cases: &[(&str, QueryRequest, &[&str])] = &[
        ("last_over_time(m[5s:1s])", instant, &["1", "2", "3"]),
        ("deriv(m[5s:1s])", instant, &["1", "2", "3"]),
        (
            "quantile_over_time(scalar(vector(0.5)), m[5s:1s])",
            instant,
            &["1", "2", "3"],
        ),
        ("sort(last_over_time(m[5s:1s]))", instant, &["1", "2", "3"]),
        ("limitk(1, last_over_time(m[5s:1s]))", instant, &["1"]),
        ("topk(1, last_over_time((-m)[5s:1s]))", instant, &["1"]),
        (
            "limitk(1, sum_over_time((rate(m[2s]))[5s:1s]))",
            instant,
            &["1"],
        ),
        (
            "limitk(1, last_over_time((last_over_time(m[1s:1s]))[5s:1s]))",
            instant,
            &["1"],
        ),
        ("last_over_time((abs(m))[5s:1s])", instant, &["2", "3", "1"]),
        (
            "last_over_time((abs(last_over_time(m[1s])))[5s:1s])",
            instant,
            &["2", "3", "1"],
        ),
        (
            "last_over_time((-abs(rate(m[2s])))[5s:1s])",
            instant,
            &["2", "3", "1"],
        ),
        (
            "last_over_time((sum by (g) (m))[5s:1s])",
            instant,
            &["one", "two"],
        ),
        (
            "last_over_time((-sum by (g) (last_over_time(m[1s])))[5s:1s])",
            instant,
            &["one", "two"],
        ),
        (
            "last_over_time((max by (g) (sum by (g, z) (m)))[5s:1s])",
            instant,
            &["one", "two"],
        ),
        (
            "last_over_time((quantile by (g) (0.5, m))[5s:1s])",
            instant,
            &["one", "two"],
        ),
        (
            "last_over_time((group by (g) (last_over_time(m[1s:1s])))[5s:1s])",
            instant,
            &["one", "two"],
        ),
        ("limitk(1, last_over_time(m[5s:1s]))", over_time, &["1"]),
        (
            "topk(1, group by (g) (last_over_time(m[5s:1s])))",
            over_time,
            &["one"],
        ),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        for delayed_name_removal in [false, true] {
            for &(expression, request, expected) in cases {
                let query = engine
                    .compile(
                        expression.as_bytes(),
                        EngineOptions {
                            delayed_name_removal,
                            ..options
                        },
                        &control,
                    )
                    .unwrap();
                let members = provider(page);
                let (answer, _, account) = collect_with_account(&query, &members, request);
                let rows: Vec<_> = answer
                    .series
                    .iter()
                    .map(|series| {
                        let label = series.labels.0.last().expect("row label");
                        String::from_utf8(label.value.to_vec()).unwrap()
                    })
                    .collect();
                assert_eq!(rows, expected, "{expression}/{page}/{delayed_name_removal}");
                drop(answer);
                account.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn a_group_of_groups_moves_to_the_place_of_its_first_member() {
    // X has its first stored member at 9s, where the inner functions have no value for X any more:
    // its place in the outer aggregation falls at a step without a point of X. Expected values:
    // Prometheus v0.315.0 through the conformance oracle.
    fn line<const FIRST: i64, const FACTOR: i64>(index: usize) -> Sample {
        let second = index as i64 + FIRST;
        Sample {
            time_ms: second * 1000,
            start_time_ms: 0,
            value: SampleValue::Float((second * FACTOR) as f64),
        }
    }
    let members: [(&str, usize, fn(usize) -> Sample); 3] = [
        ("X", 1, line::<9, 1>),
        ("Y", 9, line::<1, 2>),
        ("X", 4, line::<1, 1>),
    ];
    let cases: &[(&str, &[&str])] = &[
        ("rate((sum by (g) (m))[2s:1s])", &["X", "Y"]),
        ("count by (g) (rate((sum by (g) (m))[2s:1s]))", &["X", "Y"]),
        ("max by (g) (-delta((sum by (g) (m))[2s:1s]))", &["X", "Y"]),
        (
            "quantile by (g) (0.5, delta((sum by (g) (m))[2s:1s]))",
            &["X", "Y"],
        ),
        // The parameter moves and the input does not: its rows keep the order of topk.
        (
            "quantile by (g) (0.5 * time() / time(), topk(2, m @ 9))",
            &["Y", "X"],
        ),
    ];
    let options = EngineOptions {
        lookback_ms: 1000,
        ..Default::default()
    };
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(9, page, 3);
        for (index, (series, (group, count, sample))) in
            provider.series.iter_mut().zip(members).enumerate()
        {
            series.labels = vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (b"a".to_vec(), index.to_string().into_bytes()),
                (b"g".to_vec(), group.as_bytes().to_vec()),
            ];
            series.source.count = count;
            series.source.sample = sample;
        }
        for (input, expected) in cases {
            let expression = format!("last_over_time(({input})[10s:1s])");
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            let (answer, _, account) =
                collect_with_account(&query, &provider, QueryRequest::Instant { time_ms: 9000 });
            let rows: Vec<_> = answer
                .series
                .iter()
                .map(|series| {
                    let label = series.labels.0.last().expect("row label");
                    String::from_utf8(label.value.to_vec()).unwrap()
                })
                .collect();
            assert_eq!(&rows, expected, "{expression}/{page}");
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn computed_windows_keep_fixed_and_offset_membership_on_the_prepared_grid() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, values, units) in [
        (
            "sum_over_time(counter_total[2s:1s] @ 3 offset 1s)",
            [3., 3., 3.],
            6,
        ),
        (
            "sum_over_time(counter_total[2s:1s] offset 1s)",
            [1., 3., 5.],
            5,
        ),
        (
            "quantile_over_time(scalar(q), counter_total[3s:1s] @ 3)",
            [1., 2., 3.],
            12,
        ),
        // q at 3s is 0.5. Three outputs each credit the median's three members and one scalar.
        (
            "quantile_over_time(scalar(q @ 3), counter_total[3s:1s] @ 3)",
            [2., 2., 2.],
            12,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        provider.filter_selectors = true;
        provider.series[1].labels[0].1 = b"q".to_vec();
        provider.series[1].source.sample = |i| Sample {
            time_ms: (i as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float((i as f64 - 1.) / 2.),
        };
        let (answer, cost) = collect(&query, &provider, range(2000, 4000, 1000));
        // The fixed sum always sees 1 and 2. The moving sums see [1], [1,2], [2,3].
        // The three quantiles use the same [1,2,3], with q from the request at 2s, 3s and 4s.
        assert_eq!(answer.series.len(), 1, "{expression}");
        let points: Vec<_> = (2..=4)
            .zip(values)
            .map(|(s, v): (i64, f64)| (s * 1000, v.to_bits()))
            .collect();
        assert_eq!(floats(&answer.series[0]), points, "{expression}");
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, units,
            "{expression}"
        );
        drop((answer, query));
        cost.assert_memory_released();
    }
}

#[test]
fn subquery_quantile_warnings_use_the_inner_request_clock() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"avg_over_time((sum(histogram_quantile(time(), last_over_time(missing[2s]))))[4s:1s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let request = range(10_000, 14_000, 2_000);
    let (actual, observed) = collect(&query, &FixtureProvider::new(0, 1, 0), request);
    assert_eq!(actual.annotations.len(), 8);
    reference::check(&query, None, &actual, &observed);
    drop((actual, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_quantile_evaluates_vector_sourced_scalar_arithmetic_on_the_parent_tick() {
    let engine = Engine::default();
    let control = Control::default();
    for (expr, units) in [
        (
            "quantile_over_time(scalar(q) + 1, counter_total[3s:1s] @ 3)",
            12,
        ),
        (
            "quantile_over_time(scalar(q) + scalar(counter_total @ 1), counter_total[3s:1s] @ 3)",
            15,
        ),
        (
            "quantile_over_time(scalar(missing) + 1, missing[3s:1s] @ 3)",
            0,
        ),
        ("quantile_over_time(scalar(q) + 1, missing[3s:1s] @ 3)", 3),
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = binary_provider(3, 1, &[b"counter_total", b"q"]);
        provider.filter_selectors = true;
        provider.series[1].source.sample = |i| Sample {
            time_ms: (i as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(i as f64 / 2. - 1.),
        };
        let (answer, cost) = collect(&query, &provider, range(1000, 3000, 1000));
        if expr.contains("missing[") {
            assert!(answer.series.is_empty());
        } else {
            // q + 1 is 0, 0.5, 1. Their quantiles over [1,2,3] are 1, 2 and 3.
            assert_eq!(
                floats(&answer.series[0]),
                [
                    (1000, 1.0_f64.to_bits()),
                    (2000, 2.0_f64.to_bits()),
                    (3000, 3.0_f64.to_bits())
                ]
            );
        }
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, units,
            "{expr}"
        );
        drop((answer, query));
        cost.assert_memory_released();
    }
}

#[test]
fn vector_sourced_scalar_uses_one_value_per_tick_for_maps_rules_and_windows() {
    fn parameter(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(index as f64 / 2.0),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    for (expression, values, units) in [
        ("counter_total * scalar(arg)", [0., 1., 3.], 6),
        ("scalar(arg) * counter_total", [0., 1., 3.], 6),
        ("topk(scalar(counter_total), arg)", [0., 0.5, 1.], 6),
        (
            "quantile_over_time(scalar(arg), counter_total[3s] @ 3)",
            [1., 2., 3.],
            12,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(3, 1, 2);
        provider.filter_selectors = true;
        provider.series[1].labels[0].1 = b"arg".to_vec();
        provider.series[1].source.sample = parameter;
        let (answer, cost) = collect(&query, &provider, range(1000, 3000, 1000));
        assert_eq!(answer.series.len(), 1, "{expression}");
        let expected: Vec<_> = (1..=3)
            .zip(values)
            .map(|(s, v): (i64, f64)| (s * 1000, v.to_bits()))
            .collect();
        assert_eq!(floats(&answer.series[0]), expected, "{expression}");
        // Each selector contributes three ticks. The fixed three-point window contributes nine memberships.
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, units,
            "{expression}"
        );
        assert!(answer.annotations.is_empty());
        drop((answer, query));
        cost.assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn scalar_argument_faults_follow_the_written_operand_order() {
    let control = Control::default();
    for (expression, first) in [
        ("topk(scalar(arg), counter_total)", 1),
        (
            "topk(scalar(arg) + scalar(counter_total), counter_total)",
            1,
        ),
        ("topk(scalar(counter_total) + scalar(arg), arg)", 0),
        ("quantile_over_time(scalar(arg), counter_total[2s])", 1),
        ("scalar(arg) * counter_total", 1),
        ("counter_total * scalar(arg)", 0),
        ("quantile_over_time(scalar(arg), counter_total[2s:1s])", 0),
    ] {
        let mut provider = FixtureProvider::new(3, 1, 2);
        provider.filter_selectors = true;
        provider.series[1].labels[0].1 = b"arg".to_vec();
        for (index, member) in provider.series.iter_mut().enumerate() {
            member.source.counters = Default::default();
            member.source.fail_acquisition = Some(1);
            member.source.failure_message = Some(if index == 0 { b"body" } else { b"parameter" });
        }
        let query = Engine::default()
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut sink = Transaction::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 2000 },
            &control,
            &mut sink,
        );
        let expected: &[u8] = if first == 0 { b"body" } else { b"parameter" };
        assert!(
            matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message)))) if &**message == expected),
            "{expression}: {:?}",
            report.result
        );
        assert_eq!(
            provider.series[1 - first]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            0,
            "{expression}"
        );
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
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
fn sum_consumes_absence_once_after_all_window_members() {
    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"sum(absent_over_time(counter_total[4s]))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    for members in [0, 2] {
        let provider = FixtureProvider::new(4, 1, members);
        let (answer, _) = collect(&query, &provider, range(2000, 4000, 1000));
        if members == 0 {
            assert_eq!(answer.series.len(), 1);
            assert_eq!(
                floats(&answer.series[0]),
                vec![
                    (2000, 1.0_f64.to_bits()),
                    (3000, 1.0_f64.to_bits()),
                    (4000, 1.0_f64.to_bits()),
                ]
            );
        } else {
            assert!(answer.series.is_empty());
        }
    }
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
fn extended_selectors_preserve_the_value_and_source_clocks() {
    fn sample(index: usize) -> Sample {
        let (time_ms, start_time_ms, value) = [
            (3500, 1000, 1.0),
            (4500, 2000, 4.0),
            (5500, 3000, 8.0),
            (7000, 4000, 16.0),
        ][index];
        Sample {
            time_ms,
            start_time_ms,
            value: SampleValue::Float(value),
        }
    }
    let engine = Engine::default();
    let mut options = EngineOptions {
        lookback_ms: 1000,
        start_timestamps: true,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    options.parser.experimental_functions = true;
    for (expression, first, second) in [
        ("counter_total anchored", 4.0_f64, 8.0_f64),
        ("timestamp(counter_total smoothed)", 4.5, 5.5),
        ("start_timestamp(counter_total smoothed)", 2.0, 3.0),
        ("timestamp(abs(counter_total anchored))", 5.0, 6.0),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options, &Control::default())
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = sample;
        let (result, observed) = collect(&query, &provider, range(5000, 6000, 1000));
        assert_eq!(
            floats(&result.series[0]),
            [(5000, first.to_bits()), (6000, second.to_bits())],
            "{expression}"
        );
        assert!(result.annotations.is_empty());
        assert_eq!(observed.statistics.samples.total_queryable_samples, 2);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        drop(result);
        observed.assert_memory_released();
    }
}

#[test]
fn sorting_a_smoothed_selector_keeps_its_child_notes_on_empty_rows() {
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions {
        lookback_ms: 3_000,
        ..Default::default()
    };
    options.parser.extended_range_selectors = true;
    for (selector, range_warning) in [("m smoothed", true), ("m @ 1 smoothed", false)] {
        let query = engine
            .compile(format!("sort({selector})").as_bytes(), options, &control)
            .unwrap();
        let mut provider = binary_provider(2, 1, &[b"m"]);
        provider.series[0].source.sample = |i| {
            if i == 0 {
                crate::testing::test_storage::counter(i)
            } else {
                zero_histogram(i)
            }
        };
        let (answer, cost, account) =
            collect_with_account(&query, &provider, range(1_000, 2_000, 1_000));
        // Both lookup spans contain the float at 1s and the histogram at 2s.
        assert!(answer.series.is_empty());
        assert_eq!(
            answer
                .annotations
                .iter()
                .filter(|n| n.kind == AnnotationKind::MixedFloatsHistograms)
                .count(),
            1
        );
        assert_eq!(
            answer
                .annotations
                .iter()
                .filter(|n| n.kind == AnnotationKind::SortInRangeQuery)
                .count(),
            usize::from(range_warning)
        );
        assert_eq!(cost.statistics.samples.total_queryable_samples, 0);
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn moving_smoothed_selectors_share_float_brackets_and_publish_on_the_request_clock() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [
            (4000, -99.),
            (4500, 4.),
            (5500, 8.),
            (6000, f64::from_bits(STALE_NAN_BITS)),
            (6500, 16.),
            (7500, 32.),
            (8000, f64::from_bits(STALE_NAN_BITS)),
        ][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let mut options = EngineOptions {
        lookback_ms: 1000,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    let query = Engine::default()
        .compile(
            b"counter_total smoothed offset -1s",
            options,
            &Control::default(),
        )
        .unwrap();
    let mut provider = FixtureProvider::new(7, 1, 1);
    provider.series[0].source.sample = sample;
    let (result, observed) = collect(&query, &provider, range(4000, 6000, 500));
    assert_eq!(
        floats(&result.series[0]),
        [
            (4000, 6.0_f64),
            (4500, 8.),
            (5000, 12.),
            (5500, 16.),
            (6000, 24.)
        ]
        .map(|(time, value)| (time, value.to_bits()))
    );
    assert!(result.annotations.is_empty());
    assert_eq!(observed.statistics.samples.total_queryable_samples, 0);
    // Four live inputs at 4.5, 5.5, 6.5 and 7.5 seconds bracket the centers.
    assert_eq!(observed.statistics.samples.samples_read, 4);
    assert_eq!(
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed),
        1
    );
    drop(result);
    observed.assert_memory_released();
}

#[test]
fn smoothed_selector_interpolates_once_on_its_source_clock() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [(4000, 100.), (4500, 4.), (5500, 8.), (6000, 100.)][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let engine = Engine::default();
    let mut options = EngineOptions {
        lookback_ms: 1000,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    for (expression, request, times, expected) in [
        (
            "counter_total smoothed",
            QueryRequest::Instant { time_ms: 5000 },
            vec![5000],
            6.0_f64,
        ),
        (
            "abs(counter_total @ 5 smoothed)",
            range(7000, 9000, 1000),
            vec![7000, 8000, 9000],
            6.0,
        ),
        (
            "timestamp(abs(counter_total smoothed))",
            QueryRequest::Instant { time_ms: 5000 },
            vec![5000],
            5.0,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options, &Control::default())
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = sample;
        let (result, observed) = collect(&query, &provider, request);
        let points = times
            .into_iter()
            .map(|t| (t, expected.to_bits()))
            .collect::<Vec<_>>();
        assert_eq!(floats(&result.series[0]), points);
        assert!(result.annotations.is_empty());
        assert_eq!(observed.statistics.samples.total_queryable_samples, 0);
        assert_eq!(observed.statistics.samples.samples_read, 3);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        drop(result);
        observed.assert_memory_released();
    }
}

#[test]
fn smoothed_native_selector_reads_the_widened_population_once() {
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions {
        lookback_ms: 1000,
        ..Default::default()
    };
    options.parser.extended_range_selectors = true;
    let mut provider = FixtureProvider::new(4, 1, 1);
    provider.series[0].source.sample = |index| {
        let (time_ms, count) = [(4000, 100.), (4500, 4.), (5500, 8.), (6000, 100.)][index];
        Sample {
            time_ms,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count,
                zero_count: count,
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    };
    for (expression, header) in [
        ("counter_total smoothed", false),
        ("histogram_count(counter_total smoothed)", true),
    ] {
        let query = engine
            .compile(expression.as_bytes(), options, &control)
            .unwrap();
        let (result, observed) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 5000 });
        let count = match (&result.series[0].points[0].value, header) {
            (OwnedValue::Float(count), true) => *count,
            (OwnedValue::Histogram(histogram), false) => histogram.as_ref().count,
            _ => panic!("expected native interpolation"),
        };
        // Smoothing admits (4s, 6s], so only the 4.5s, 5.5s and 6s positions
        // are fetched. At 5s, the bracketing counts 4 and 8 give 6.
        assert_eq!(count, 6.0);
        assert_eq!(observed.statistics.samples.total_queryable_samples, 0);
        assert_eq!(observed.samples_fetched, 3);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn disjoint_native_extensions_release_each_member_without_replay() {
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions {
        lookback_ms: 2000,
        ..Default::default()
    };
    options.parser.extended_range_selectors = true;
    let mut provider = FixtureProvider::new(24, 1, 1);
    provider.series[0].source.sample = |index| {
        let count = (index + 1) as f64;
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count,
                zero_count: count,
                sum: count,
                // Inactive custom bounds are discarded before a nonterminal
                // exponential point is charged (matrixIterSlice's copy).
                custom_values: (index == 2).then(|| vec![1., 2.].into()),
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    };
    // At 10s the anchored read covers (0,10] and smoothing covers (0,12].
    // The vector alone spans (8,12]. Each second adds one count. At the
    // physical width the next window begins exactly where the first ends.
    for (expr, width, expected) in [
        ("rate(counter_total[8s] anchored)", 10, [1.0, 1.0]),
        ("increase(counter_total[8s] smoothed)", 12, [8.0, 8.0]),
        ("delta(counter_total[8s] smoothed)", 12, [8.0, 8.0]),
        ("counter_total smoothed", 4, [10.0, 14.0]),
    ] {
        for expression in [expr.to_string(), format!("histogram_count({expr})")] {
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            let step = width * 1000;
            for (request, ticks) in [
                (QueryRequest::Instant { time_ms: 10000 }, 1),
                (range(10000, 10000 + step, step), 2),
            ] {
                let (answer, work) = collect(&query, &provider, request);
                let points = &answer.series[0].points;
                assert_eq!(points.len(), ticks);
                for (point, expected) in points.iter().zip(expected) {
                    let count = match &point.value {
                        OwnedValue::Float(value) => *value,
                        OwnedValue::Histogram(value) => value.as_ref().count,
                    };
                    assert_eq!(count, expected, "{expression}");
                }
                let delivered = width as u64 * ticks as u64;
                assert_eq!(work.samples_fetched, delivered, "{expression}");
                // Go charges 176 / 16 units per empty native histogram.
                // Smoothed vector selectors have no logical matrix credit.
                let stats = work.statistics.samples;
                if width == 4 {
                    assert_eq!(stats.total_queryable_samples, 0, "{expression}");
                } else {
                    assert_eq!(
                        stats.total_queryable_samples,
                        11 * delivered,
                        "{expression}"
                    );
                    assert_eq!(stats.samples_read, 11 * delivered, "{expression}");
                }
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn smoothed_native_validation_stops_at_the_selected_right_neighbor_on_error() {
    use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};
    let mut provider = FixtureProvider::new(3, 1, 1);
    provider.series[0].source.sample = |index| {
        let histogram = if index == 2 {
            FloatHistogram::default()
        } else {
            FloatHistogram {
                schema: CUSTOM_BUCKETS_SCHEMA,
                count: 1.,
                positive_spans: Some(
                    vec![Span {
                        offset: -(index as i32),
                        length: 1,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.].into()),
                custom_values: Some(vec![1. + index as f64].into()),
                ..Default::default()
            }
        };
        Sample {
            time_ms: [2000, 11000, 12000][index],
            value: SampleValue::FloatHistogram(histogram),
            start_time_ms: 0,
        }
    };
    let control = Control::default();
    let mut options = EngineOptions {
        lookback_ms: 2000,
        ..Default::default()
    };
    options.parser.extended_range_selectors = true;
    let engine = Engine::default();
    let query = engine
        .compile(b"delta(counter_total[8s] smoothed)", options, &control)
        .unwrap();
    // At 10s the custom buckets at 2s and 11s must be reconciled. The negative
    // index at 11s fails before the exponential histogram at 12s can intervene.
    let report = query.collect_reported(
        &provider,
        QueryRequest::Instant { time_ms: 10000 },
        &control,
    );
    assert!(
        matches!(&report.result,
        Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(msg)))
            if msg.ends_with(b"index out of range [-1]")),
        "{:?}",
        report.result
    );
    provider.assert_closed();
}

#[test]
fn stored_extended_rates_keep_boundary_resets_in_reference_order() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [
            (2000, 1000.),
            (6500, 100.),
            (7500, 5.),
            (9000, 80.),
            (11000, 20.),
            (15000, 50.),
        ][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let mut options = EngineOptions {
        lookback_ms: 5000,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    let control = Control::default();
    for (modifier, increase, delta, members) in [
        ("anchored", 80.0_f64, -20.0_f64, 3_u64),
        ("smoothed", 87.5_f64, -2.5_f64, 5_u64),
    ] {
        for (function, value) in [
            ("increase", increase),
            ("delta", delta),
            ("rate", increase / 3.),
        ] {
            for (fixed, request, ticks) in [
                ("", QueryRequest::Instant { time_ms: 10000 }, 1_u64),
                (" @ 8 offset -2s", range(18000, 21000, 1000), 4_u64),
            ] {
                let expression = format!("{function}(counter_total[3s] {modifier}{fixed})");
                let compiled = Engine::default()
                    .compile(expression.as_bytes(), options, &control)
                    .unwrap();
                let mut data = FixtureProvider::new(6, 1, 1);
                data.series[0].source.sample = sample;
                let (result, observed) = collect(&compiled, &data, request);
                assert_eq!(result.series.len(), 1);
                let results = floats(&result.series[0]);
                assert_eq!(results.len(), ticks as usize);
                assert!(
                    results.iter().all(|(_, bits)| *bits == value.to_bits()),
                    "{expression}: {results:?}"
                );
                assert!(result.annotations.is_empty());
                assert_eq!(
                    observed.statistics.samples.total_queryable_samples,
                    members * ticks
                );
                assert_eq!(observed.statistics.samples.samples_read, members);
                assert_eq!(
                    data.series[0]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    1
                );
                drop(result);
                observed.assert_memory_released();
            }
        }
    }
}

#[test]
fn moving_smoothed_rates_complete_on_the_widened_clock_and_share_a_bracket() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [
            (5700, 9.0),
            (6500, 3.0),
            (7100, 5.0),
            (7900, 4.0),
            (8200, 2.0),
            (9250, 8.0),
            (10000, 11.0),
            (10750, 3.0),
            (11300, 7.0),
            (11500, 2.0),
        ][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    let mut options = EngineOptions {
        lookback_ms: 1000,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    let compiled = Engine::default()
        .compile(b"increase(counter_total[2s] smoothed)", options, &control)
        .unwrap();
    let mut provider = FixtureProvider::new(10, 1, 1);
    provider.series[0].source.sample = sample;
    let (answer, work) = collect(&compiled, &provider, range(8000, 10500, 2500));
    // The sample at 8200 is the first tick's right bracket and the second tick's left bracket.
    assert_eq!(
        floats(&answer.series[0]),
        [
            (8000, 0x4021_1555_5555_5555),
            (10500, 0x4022_9249_2492_4924)
        ]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 12);
    // The two widened windows cover every input from 5700 through 11500 ms.
    assert_eq!(work.statistics.samples.samples_read, 10);
    assert_eq!(work.samples_fetched, 10);
    assert_eq!(
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed),
        1
    );
    drop(answer);
    work.assert_memory_released();
}

#[test]
fn anchored_windows_do_not_publish_before_the_first_sample() {
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    let query = engine
        .compile(b"increase(counter_total[2s] anchored)", options, &control)
        .unwrap();
    let provider = FixtureProvider::new(3, 17, 1);
    let request = range(0, 5000, 1000);
    let (answer, observations) = collect(&query, &provider, request);
    reference::check(&query, None, &answer, &observations);
    observations.assert_memory_released();
    provider.assert_closed();
}

#[test]
fn moving_anchored_transitions_expire_a_shared_predecessor_at_each_ticks_left_edge() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = [
            (0, 9.0),
            (2000, f64::from_bits(STALE_NAN_BITS)),
            (4000, 2.0),
        ][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }

    let engine = Engine::default();
    for (width, lookback, last, expected, units) in [
        (
            "3s",
            2000,
            7000,
            vec![(4000, 1.0_f64), (5000, 0.), (6000, 0.)],
            5,
        ),
        ("2s", 3000, 6000, vec![(4000, 1.0_f64), (5000, 0.)], 4),
    ] {
        let mut options = EngineOptions {
            lookback_ms: lookback,
            ..EngineOptions::default()
        };
        options.parser.extended_range_selectors = true;
        for name in ["changes", "resets"] {
            let query = engine
                .compile(
                    format!("{name}(counter_total[{width}] anchored)").as_bytes(),
                    options,
                    &Control::default(),
                )
                .unwrap();
            let mut provider = FixtureProvider::new(3, 1, 1);
            provider.series[0].source.sample = sample;
            let (answer, cost) = collect(&query, &provider, range(4000, last, 1000));
            assert_eq!(
                floats(&answer.series[0]),
                expected
                    .iter()
                    .map(|(t, v)| (*t, v.to_bits()))
                    .collect::<Vec<_>>()
            );
            assert_eq!(cost.statistics.samples.total_queryable_samples, units);
            // The live predecessor at 0s and the interior at 4s are each read once.
            assert_eq!(cost.statistics.samples.samples_read, 2);
            // The one intervening stale marker is delivered but contributes no units.
            assert_eq!(cost.samples_fetched, 3);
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
}

#[test]
fn anchored_transitions_count_the_widened_matrix_and_compare_only_its_last_baseline() {
    fn sample(i: usize) -> Sample {
        let (seconds, value) = [
            (2, 1.),
            (4, 100.),
            (5, 0.),
            (7, 10.),
            (8, 8.),
            (9, 20.),
            (10, 2.),
        ][i];
        Sample {
            time_ms: seconds * 1000,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(i)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut options = EngineOptions {
        lookback_ms: 5000,
        ..EngineOptions::default()
    };
    options.parser.extended_range_selectors = true;
    for (name, expected) in [("changes", 3.0_f64), ("resets", 2.)] {
        for (modifier, request, ticks) in [
            ("", QueryRequest::Instant { time_ms: 10000 }, 1),
            (" @ 12 offset 2s", range(1000, 4000, 1000), 4),
        ] {
            let query = engine
                .compile(
                    format!("{name}(counter_total[3s] anchored{modifier})").as_bytes(),
                    options,
                    &control,
                )
                .unwrap();
            for (count, members, productive) in [(7, 6, true), (4, 3, false)] {
                let mut data = FixtureProvider::new(count, 1, 1);
                data.series[0].source.sample = sample;
                let (result, observed) = collect(&query, &data, request);
                assert_eq!(result.series.len(), usize::from(productive));
                if productive {
                    assert_eq!(result.series[0].points.len(), ticks);
                    assert!(
                        floats(&result.series[0])
                            .iter()
                            .all(|(_, bits)| *bits == expected.to_bits())
                    );
                }
                assert!(result.annotations.is_empty());
                assert_eq!(
                    observed.statistics.samples.total_queryable_samples,
                    members * ticks as u64
                );
                assert_eq!(observed.statistics.samples.samples_read, members);
                assert_eq!(
                    data.series[0]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    1
                );
                drop(result);
                observed.assert_memory_released();
            }
        }
    }
}

#[test]
fn moving_timestamp_folds_keep_sample_times_across_types_and_ties() {
    fn sample(index: usize) -> Sample {
        let value = match index {
            2 | 4 => SampleValue::FloatHistogram(Default::default()),
            3 => SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            5 => SampleValue::Float(f64::NAN),
            6 | 7 => SampleValue::Float(3.0),
            _ => SampleValue::Float(-0.0),
        };
        Sample {
            time_ms: (index as i64 - 4) * 1000,
            value,
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    let extrema = [
        Some(-3),
        Some(-3),
        None,
        None,
        Some(1),
        Some(2),
        Some(3),
        Some(3),
    ];
    for (name, expected, mixed_note) in [
        (
            "ts_of_first_over_time",
            [-4, -3, -2, 0, 0, 1, 2, 3].map(Some),
            false,
        ),
        (
            "ts_of_last_over_time",
            [0, -2, 0, 0, 1, 2, 3, 3].map(Some),
            false,
        ),
        ("ts_of_min_over_time", extrema, true),
        ("ts_of_max_over_time", extrema, true),
    ] {
        let query = Engine::default()
            .compile(
                format!("{name}(counter_total[2s])").as_bytes(),
                options,
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(8, 1, 1);
        provider.series[0].source.sample = sample;
        let (answer, obs) = collect(&query, &provider, range(-3000, 4000, 1000));
        let want: Vec<_> = expected
            .into_iter()
            .enumerate()
            .filter_map(|(i, v)| v.map(|s| ((i as i64 - 3) * 1000, (s as f64).to_bits())))
            .collect();
        assert_eq!(floats(&answer.series[0]), want, "{name}");
        assert!(
            !answer.series[0]
                .labels
                .0
                .iter()
                .any(|label| &*label.name == b"__name__")
        );
        assert_eq!(
            answer
                .annotations
                .iter()
                .map(|note| note.kind)
                .collect::<Vec<_>>(),
            if mixed_note {
                vec![AnnotationKind::HistogramIgnoredInMixedRange]
            } else {
                vec![]
            }
        );
        assert_eq!(obs.statistics.samples.total_queryable_samples, 53, "{name}");
        assert_eq!(obs.statistics.samples.samples_read, 27);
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
fn moving_first_shares_a_selected_histogram_until_its_last_window_closes() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = match index {
            0 => (
                2000,
                SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                    count: 3.,
                    sum: 30.,
                    custom_values: Some(vec![1., 2., 3., 4.].into()),
                    ..Default::default()
                }),
            ),
            1 => (2500, SampleValue::Float(-0.0)),
            _ => (3500, SampleValue::Float(42.)),
        };
        Sample {
            time_ms,
            value,
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"first_over_time(counter_total[3s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(3, 1, 1);
    provider.series[0].source.sample = sample;
    let account = EngineAccounting::default().query();
    let report = query.collect_request_reported_in(
        &provider,
        range(2000, 5000, 1000).into(),
        &control,
        &account,
    );
    let answer = report.result.as_ref().unwrap();
    assert!(answer.annotations.is_empty());
    let points = &answer.series[0].points;
    assert_eq!(points.len(), 4);
    for (index, point) in points[..3].iter().enumerate() {
        assert_eq!(point.time_ms, 2000 + index as i64 * 1000);
        let OwnedValue::Histogram(value) = &point.value else {
            panic!("expected the first histogram");
        };
        assert_eq!(value.as_ref().sum, 30.);
        assert!(value.as_ref().custom_values.is_none());
    }
    assert_eq!(points[3].time_ms, 5000);
    assert!(matches!(points[3].value, OwnedValue::Float(v) if v.to_bits() == (-0.0f64).to_bits()));
    let stats = report.observations.statistics.samples;
    assert_eq!(
        (stats.total_queryable_samples, stats.samples_read),
        (44, 15)
    );
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();
}

#[test]
fn moving_last_owns_the_selected_histogram_across_ticks() {
    fn sample(index: usize) -> Sample {
        let (time_ms, value) = match index {
            0 => (1000, SampleValue::Float(4.0)),
            1 => (
                2000,
                SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                    count: 3.0,
                    sum: 30.0,
                    custom_values: Some(vec![1., 2., 3., 4.].into()),
                    ..Default::default()
                }),
            ),
            2 => (3000, SampleValue::Float(f64::from_bits(STALE_NAN_BITS))),
            _ => (5000, SampleValue::Float(-0.0)),
        };
        Sample {
            time_ms,
            value,
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    for (expr, sum) in [
        ("last_over_time(counter_total[3s])", 30.0),
        ("last_over_time(counter_total[3s]) * 2", 60.0),
    ] {
        let query = Engine::default()
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = sample;
        let account = EngineAccounting::default().query();
        let report = query.collect_request_reported_in(
            &provider,
            range(2000, 5000, 1000).into(),
            &control,
            &account,
        );
        let answer = report.result.as_ref().unwrap();
        let points = &answer.series[0].points;
        assert_eq!(points.len(), 4);
        for (index, point) in points[..3].iter().enumerate() {
            assert_eq!(point.time_ms, 2000 + index as i64 * 1000);
            let OwnedValue::Histogram(histogram) = &point.value else {
                panic!("expected selected histogram");
            };
            assert_eq!(histogram.as_ref().sum, sum);
            assert!(histogram.as_ref().custom_values.is_none());
        }
        assert!(
            matches!(points[3].value, OwnedValue::Float(f) if f.to_bits() == (-0.0f64).to_bits())
        );
        assert!(answer.annotations.is_empty());
        let samples = report.observations.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (42, 15)
        );
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn mixed_moving_float_reductions_credit_histogram_only_ticks() {
    fn sample(index: usize) -> Sample {
        let value = match index {
            1 => SampleValue::Float(3.),
            4 => SampleValue::Float(-1.),
            5 => SampleValue::Float(7.),
            _ => SampleValue::FloatHistogram(Default::default()),
        };
        Sample {
            value,
            ..crate::testing::test_storage::counter(index)
        }
    }

    let control = Control::default();
    for (name, expected) in [
        ("min_over_time", [3., 3., -1., -1.]),
        ("max_over_time", [3., 3., -1., 7.]),
        ("stdvar_over_time", [0., 0., 0., 16.]),
        ("stddev_over_time", [0., 0., 0., 4.]),
    ] {
        let query = Engine::default()
            .compile(
                format!("{name}(counter_total[2s])").as_bytes(),
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(6, 1, 1);
        provider.series[0].source.sample = sample;
        let account = EngineAccounting::default().query();
        let report = query.collect_request_reported_in(
            &provider,
            range(2000, 6000, 1000).into(),
            &control,
            &account,
        );
        let answer = report.result.as_ref().unwrap();
        let points: Vec<_> = [2000, 3000, 5000, 6000]
            .into_iter()
            .zip(expected)
            .map(|(tick, value): (_, f64)| (tick, value.to_bits()))
            .collect();
        assert_eq!(floats(&answer.series[0]), points, "{name}");
        assert_eq!(
            answer
                .annotations
                .iter()
                .map(|note| note.kind)
                .collect::<Vec<_>>(),
            [AnnotationKind::HistogramIgnoredInMixedRange]
        );
        let samples = report.observations.statistics.samples;
        // The histogram-only tick at 4000 contributes 22 units without an output point.
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (60, 36)
        );
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn moving_counts_keep_cardinality_and_histogram_weight_across_windows() {
    fn sample(index: usize) -> Sample {
        use crate::histogram::FloatHistogram;
        use crate::testing::samples::IntegerHistogram;
        let value = match index {
            // These unused bounds survive at an exact endpoint in the reference iterator.
            0 => SampleValue::FloatHistogram(FloatHistogram {
                custom_values: Some(vec![1., 2., 3., 4.].into()),
                ..Default::default()
            }),
            1 => SampleValue::IntegerHistogram(IntegerHistogram::default()),
            2 => SampleValue::Float(f64::NAN),
            _ => SampleValue::FloatHistogram(FloatHistogram {
                sum: f64::from_bits(STALE_NAN_BITS),
                ..Default::default()
            }),
        };
        Sample {
            time_ms: (index as i64 + 2) * 1000,
            start_time_ms: 0,
            value,
        }
    }

    for (function, values) in [
        ("count_over_time", [1., 2., 3., 2., 1.]),
        ("present_over_time", [1.; 5]),
    ] {
        let control = Control::default();
        let query = Engine::default()
            .compile(
                format!("{function}(counter_total[3s])").as_bytes(),
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.sample = sample;
        let (answer, stats) = collect(&query, &provider, range(2000, 7000, 1000));
        let expected: Vec<_> = (2_i64..=6)
            .zip(values)
            .map(|(s, value): (_, f64)| (s * 1000, value.to_bits()))
            .collect();
        assert_eq!(floats(&answer.series[0]), expected);
        assert!(answer.annotations.is_empty());
        let samples = stats.statistics.samples;
        // The two histograms weigh 13 and 11. The ordinary NaN weighs one.
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (75, 25)
        );
        stats.assert_memory_released();
    }
}

#[test]
fn singletons_and_stale_points_have_separate_membership_and_read_counts() {
    fn counter(i: usize) -> Sample {
        let (time, value) = [
            (500, 10.),
            (1000, 14.),
            (1500, 2.),
            (2000, f64::from_bits(STALE_NAN_BITS)),
            (2500, 6.),
            (5000, 12.),
            (5500, 15.),
        ][i];
        Sample {
            time_ms: time,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    let engine = Engine::default();
    for function in [
        "min_over_time",
        "max_over_time",
        "count_over_time",
        "present_over_time",
        "last_over_time",
        "increase",
        "delta",
        "irate",
    ] {
        let q = engine
            .compile(
                format!("{function}(counter_total[2s])").as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let mut p = FixtureProvider::new(7, 1, 1);
        p.series[0].source.sample = counter;
        let (answer, stats) = collect(&q, &p, range(1000, 7000, 1000));
        let samples = stats.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (12, 6),
            "{function}"
        );
        let endpoints = matches!(function, "increase" | "delta" | "irate");
        assert_eq!(
            answer.series[0].points.len(),
            if endpoints { 4 } else { 7 },
            "{function}"
        );
        stats.assert_memory_released();
    }
}

#[derive(Default)]
struct Transaction {
    begins: usize,
    points: usize,
    commits: usize,
    aborts: usize,
    retain_labels: bool,
    label_events: Option<Vec<(usize, usize)>>,
    require_closed: Option<std::sync::Arc<crate::testing::test_storage::CursorCounts>>,
    cancel_on_chunk: Option<crate::storage::Cancellation>,
}
impl OutputSink for Transaction {
    fn retains_series_labels(&self) -> bool {
        self.retain_labels
    }

    fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
        self.begins += 1;
        Ok(())
    }
    fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
        if let OutputChunk::Series {
            series_id,
            labels,
            points,
        } = chunk
        {
            if let Some(events) = &mut self.label_events {
                events.push((series_id, labels.len()));
            }
            if let Some(counts) = &self.require_closed {
                assert_eq!(counts.active.load(Ordering::Relaxed), 0);
            }
            for point in points {
                assert_eq!(point.start_time_ms, 0);
            }
            self.points += points.len();
            if let Some(token) = self.cancel_on_chunk.take() {
                token.cancel();
            }
        }
        Ok(())
    }
    fn commit(&mut self, _: &QueryObservations) -> Result<(), AccountedVec<u8>> {
        self.commits += 1;
        Ok(())
    }
    fn abort(&mut self) {
        self.aborts += 1;
    }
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
fn grouped_raw_selector_without_preserves_labels_and_sum() {
    let query = Engine::default()
        .compile(
            b"sum without(instance)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let provider = FixtureProvider::new(4, 1, 2);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
    assert_eq!(answer.series.len(), 1);
    assert_eq!(floats(&answer.series[0]), [(4000, 8f64.to_bits())]);
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .any(|label| { &label.name[..] == b"job" && &label.value[..] == b"worker" })
    );
    assert!(
        !answer.series[0]
            .labels
            .0
            .iter()
            .any(|label| { &label.name[..] == b"instance" })
    );
    observations.assert_memory_released();
}

#[test]
fn grouped_raw_selector_by_name_preserves_the_metric_label() {
    let query = Engine::default()
        .compile(
            b"sum by(__name__)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let provider = FixtureProvider::new(4, 1, 2);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
    assert_eq!(answer.series.len(), 1);
    assert_eq!(floats(&answer.series[0]), [(4000, 8f64.to_bits())]);
    assert!(
        answer.series[0].labels.0.iter().any(|label| {
            &label.name[..] == b"__name__" && &label.value[..] == b"counter_total"
        })
    );
    observations.assert_memory_released();
}

#[test]
fn grouped_raw_selector_groups_on_explicit_metadata() {
    let query = Engine::default()
        .compile(
            b"sum by(__type__,__unit__)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut provider = FixtureProvider::new(4, 1, 2);
    for series in &mut provider.series {
        series
            .labels
            .push((b"__type__".to_vec(), b"counter".to_vec()));
        series
            .labels
            .push((b"__unit__".to_vec(), b"request".to_vec()));
        series.labels.sort_by(|a, b| a.0.cmp(&b.0));
    }
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
    assert_eq!(answer.series.len(), 1);
    assert_eq!(floats(&answer.series[0]), [(4000, 8f64.to_bits())]);
    for (name, value) in [(b"__type__", b"counter"), (b"__unit__", b"request")] {
        assert!(
            answer.series[0]
                .labels
                .0
                .iter()
                .any(|label| { &label.name[..] == name && &label.value[..] == value })
        );
    }
    observations.assert_memory_released();
}

#[test]
fn grouped_raw_selector_admits_a_label_only_matcher() {
    let query = Engine::default()
        .compile(
            br#"sum({job="worker"})"#,
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let provider = FixtureProvider::new(4, 1, 2);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
    assert_eq!(answer.series.len(), 1);
    assert!(answer.series[0].labels.0.is_empty());
    assert_eq!(floats(&answer.series[0]), [(4000, 8f64.to_bits())]);
    observations.assert_memory_released();
}

#[test]
fn grouped_raw_selector_mixed_input_publishes_the_go_warning() {
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum by(job)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[1].source.sample = |_| Sample {
        time_ms: 1000,
        start_time_ms: 0,
        value: SampleValue::FloatHistogram(Default::default()),
    };
    let output = EngineAccounting::default();
    let output_query = output.query();
    let mut sink = Collector::new(&output_query);
    let report = query.execute_reported(
        &provider,
        QueryRequest::Instant { time_ms: 1000 },
        &Control::default(),
        &mut sink,
    );
    report.result.as_ref().unwrap();
    provider.assert_closed();
    let answer = sink.take().unwrap();
    assert!(answer.series.is_empty());
    assert_eq!(answer.annotations.len(), 1);
    assert_eq!(
        answer.annotations.iter().next().unwrap().kind,
        AnnotationKind::MixedFloatsHistogramsAggregation
    );
    drop((answer, report, sink, query));
    output_query.snapshot().assert_memory_released();
    drop(output_query);
    output.snapshot().assert_memory_released();
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn a_raw_sum_retains_one_groups_buckets_when_all_members_carry() {
    fn histogram<const N: usize>(_: usize) -> Sample {
        Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: N as f64,
                sum: N as f64,
                positive_spans: Some(
                    vec![crate::histogram::Span {
                        offset: 0,
                        length: N as u32,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0; N].into()),
                ..Default::default()
            }),
        }
    }

    fn peak<const N: usize>() -> u64 {
        let engine = Engine::default();
        let query = engine
            .compile(
                b"sum(counter_total)",
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 64);
        for series in &mut provider.series {
            series.source.sample = histogram::<N>;
        }
        let (answer, observations) = collect(&query, &provider, range(1000, 3000, 1000));
        assert_eq!(answer.series.len(), 1);
        assert_eq!(answer.series[0].points.len(), 3);
        for point in &answer.series[0].points {
            let OwnedValue::Histogram(sum) = &point.value else {
                panic!("expected histogram sum")
            };
            assert_eq!(sum.as_ref().count, (64 * N) as f64);
        }
        let peak = observations.memory[MemoryKind::Workspace as usize].peak;
        drop((answer, query));
        observations.assert_memory_released();
        engine.accounting.snapshot().assert_memory_released();
        peak
    }

    // One group may own its running sum, compensation and arithmetic temporaries.
    // Its 64 source histograms belong to their respective storage cursors.
    let (small, large) = (peak::<8>(), peak::<160>());
    assert!(
        large <= small + 8 * (160 - 8) * 8,
        "eight buckets {small}, 160 buckets {large}"
    );
}

#[test]
fn raw_sum_borrows_exact_hits_and_replays_only_live_carried_histograms() {
    fn histogram(index: usize) -> Sample {
        Sample {
            time_ms: [1000, 4000][index],
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 1.0,
                sum: 3.0,
                ..Default::default()
            }),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(b"sum(counter_total)", EngineOptions::default(), &control)
        .unwrap();
    for page in [1, 17] {
        let mut provider = FixtureProvider::new(2, page, 1);
        provider.series[0].source.sample = histogram;
        provider.series[0].source.fail_window_ms = Some(1000);
        provider.series[0].source.failure_message = Some(b"injected replay failure");
        let mut sink = Transaction::default();
        let report =
            query.execute_reported(&provider, range(1000, 2000, 1000), &control, &mut sink);
        assert!(
            matches!(report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(ref message)))) if message.as_ref() == b"injected replay failure"),
            "page {page}, outcome {:?}, provisional {}",
            report.result,
            sink.points
        );
        assert_eq!((sink.points, sink.commits, sink.aborts), (1, 0, 1));
        assert!(report.annotations.is_empty());
        provider.assert_closed();
        assert_eq!(
            report.observations.memory[MemoryKind::BorrowedView as usize].current,
            0
        );
        drop(report);

        // A stale marker terminates the first run. A later exact hit starts a fresh one.
        let mut stale = FixtureProvider::new(3, page, 1);
        stale.series[0].source.sample = |index| match index {
            0 => histogram(0),
            1 => Sample {
                time_ms: 2000,
                start_time_ms: 0,
                value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            },
            _ => histogram(1),
        };
        stale.series[0].source.fail_window_ms = Some(1000);
        let (answer, observations) = collect(&query, &stale, range(1000, 4000, 1000));
        assert_eq!(
            answer.series[0]
                .points
                .iter()
                .map(|p| p.time_ms)
                .collect::<Vec<_>>(),
            [1000, 4000]
        );
        drop(answer);
        observations.assert_memory_released();
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_raw_selector_typed_sum_preserves_the_histogram() {
    let query = Engine::default()
        .compile(
            b"sum by(job)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(2, page, 1);
        provider.series[0].source.sample = |index| Sample {
            time_ms: if index == 0 { 1000 } else { 4000 },
            start_time_ms: if index == 0 { 500 } else { 3500 },
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: (index + 1) as f64,
                sum: (3 * (index + 1)) as f64,
                ..Default::default()
            }),
        };
        let (answer, observations) = collect(&query, &provider, range(1000, 5000, 1000));
        assert_eq!(answer.series.len(), 1, "page {page}");
        assert_eq!(answer.series[0].points.len(), 5, "page {page}");
        for (index, point) in answer.series[0].points.iter().enumerate() {
            let OwnedValue::Histogram(value) = &point.value else {
                panic!("expected a native histogram")
            };
            let value = value.as_ref();
            let selected = if index < 3 { 1 } else { 2 };
            assert_eq!(
                (value.count.to_bits(), value.sum.to_bits()),
                (
                    (selected as f64).to_bits(),
                    ((3 * selected) as f64).to_bits()
                ),
                "page {page} tick {index}"
            );
        }
        observations.assert_memory_released();
    }
}

#[test]
fn raw_count_and_group_cover_fixed_moving_and_metadata_clocks() {
    let control = Control::default();
    let engine = Engine::default();
    for (operator, value) in [("count", 2.0_f64), ("group", 1.0)] {
        for grouping in ["by(job)", "without(instance)", "by(__type__,__unit__)"] {
            let expression = format!("{operator} {grouping} (counter_total)");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(4, 1, 2);
            for series in &mut provider.series {
                series
                    .labels
                    .push((b"__type__".to_vec(), b"counter".to_vec()));
                series
                    .labels
                    .push((b"__unit__".to_vec(), b"requests".to_vec()));
                series.labels.sort_by(|a, b| a.0.cmp(&b.0));
            }
            let (answer, observations) =
                collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
            assert_eq!(answer.series.len(), 1, "{expression}");
            assert_eq!(
                floats(&answer.series[0]),
                [(4000, value.to_bits())],
                "{expression}"
            );
            assert_eq!(observations.statistics.samples.samples_read, 8);
            observations.assert_memory_released();
            provider.assert_closed();
        }

        let expression = format!("{operator} by(job)(counter_total @ 2)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(4, 17, 2);
        let (answer, observations) = collect(&query, &provider, range(3000, 5000, 1000));
        assert_eq!(answer.series.len(), 1);
        assert_eq!(
            floats(&answer.series[0]),
            [3000, 4000, 5000].map(|time| (time, value.to_bits()))
        );
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        let short_provider = FixtureProvider::new(4, 17, 2);
        let (short_answer, short_observations) =
            collect(&query, &short_provider, range(3000, 3000, 1000));
        assert_eq!(floats(&short_answer.series[0]), [(3000, value.to_bits())]);
        assert_eq!(
            short_observations
                .statistics
                .samples
                .total_queryable_samples,
            2
        );
        assert_eq!(
            short_observations.statistics.samples.samples_read,
            observations.statistics.samples.samples_read
        );
        observations.assert_memory_released();
        short_observations.assert_memory_released();
        provider.assert_closed();
        short_provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_count_and_group_preserve_mixed_membership_and_failure_order() {
    let control = Control::default();
    let engine = Engine::default();
    for operator in ["count", "group"] {
        let expression = format!("{operator} by(job)(counter_total)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 2);
        provider.series[1].source.sample = |_| Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(Default::default()),
        };
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
        let expected: f64 = if operator == "count" { 2.0 } else { 1.0 };
        assert_eq!(floats(&answer.series[0]), [(1000, expected.to_bits())]);
        assert!(answer.annotations.is_empty());
        observations.assert_memory_released();
        provider.assert_closed();

        for failing in [0, 1] {
            for fixed in [false, true] {
                let expression = if fixed {
                    format!("{operator} by(job)(counter_total @ 2)")
                } else {
                    format!("{operator} by(job)(counter_total)")
                };
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let mut provider = FixtureProvider::new(2, 1, 2);
                provider.series[failing].source.failure_message = if failing == 0 {
                    Some(b"count/group member a")
                } else {
                    Some(b"count/group member b")
                };
                provider.series[failing].source.fail_page = Some(0);
                let mut sink = Transaction::default();
                let report =
                    query.execute_reported(&provider, range(1000, 2000, 1000), &control, &mut sink);
                let expected = if failing == 0 {
                    b"count/group member a".as_slice()
                } else {
                    b"count/group member b".as_slice()
                };
                assert!(matches!(
                    &report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message))))
                        if &message[..] == expected
                ));
                assert_eq!((sink.commits, sink.aborts), (0, 1));
                provider.assert_closed();
                report.assert_retained_callback_error_memory();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_min_and_max_cover_moving_fixed_and_nan_values() {
    let control = Control::default();
    let engine = Engine::default();
    for (operator, moving_expected, fixed_expected) in
        [("min", 4.0_f64, 2.0_f64), ("max", 8.0_f64, 4.0_f64)]
    {
        let expression = format!("{operator} by(job)(counter_total)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        provider.series[1].source.sample = doubled_counter;
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
        assert_eq!(
            floats(&answer.series[0]),
            [(4000, moving_expected.to_bits())],
            "{expression}"
        );
        observations.assert_memory_released();
        provider.assert_closed();

        for (first_nan, second_nan) in [(true, false), (false, true), (true, true)] {
            let mut provider = FixtureProvider::new(1, 1, 2);
            for (series, nan) in provider.series.iter_mut().zip([first_nan, second_nan]) {
                series.source.sample = if nan { nan_counter } else { two_counter };
            }
            let (answer, observations) =
                collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
            let expected = if first_nan && second_nan {
                f64::NAN.to_bits()
            } else {
                2f64.to_bits()
            };
            assert_eq!(floats(&answer.series[0]), [(1000, expected)]);
            observations.assert_memory_released();
            provider.assert_closed();
        }

        let expression = format!("{operator} by(job)(counter_total @ 2)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 17, 2);
        provider.series[1].source.sample = doubled_counter;
        let (answer, observations) = collect(&query, &provider, range(3000, 5000, 1000));
        assert_eq!(
            floats(&answer.series[0]),
            [3000, 4000, 5000].map(|time| (time, fixed_expected.to_bits())),
            "{expression}"
        );
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_stddev_and_stdvar_cover_moving_fixed_and_nonfinite_values() {
    let control = Control::default();
    let engine = Engine::default();
    for (operator, moving_expected, fixed_expected) in
        [("stddev", 2.0_f64, 1.0_f64), ("stdvar", 4.0_f64, 1.0_f64)]
    {
        let expression = format!("{operator} by(job)(counter_total)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        provider.series[1].source.sample = doubled_counter;
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 4000 });
        assert_eq!(
            floats(&answer.series[0]),
            [(4000, moving_expected.to_bits())],
            "{expression}"
        );
        observations.assert_memory_released();
        provider.assert_closed();

        let mut provider = FixtureProvider::new(1, 1, 2);
        provider.series[0].source.sample = nan_counter;
        provider.series[1].source.sample = two_counter;
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
        let [(time, value)] = floats(&answer.series[0])[..] else {
            panic!("expected one spread result")
        };
        assert_eq!(time, 1000);
        assert!(f64::from_bits(value).is_nan(), "{expression}");
        observations.assert_memory_released();
        provider.assert_closed();

        let expression = format!("{operator} by(job)(counter_total @ 2)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 17, 2);
        provider.series[1].source.sample = doubled_counter;
        let (answer, observations) = collect(&query, &provider, range(3000, 5000, 1000));
        assert_eq!(
            floats(&answer.series[0]),
            [3000, 4000, 5000].map(|time| (time, fixed_expected.to_bits())),
            "{expression}"
        );
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_extrema_and_spread_ignore_histograms_and_warn_on_mixed_inputs() {
    let control = Control::default();
    let engine = Engine::default();
    for (operator, token, float_result) in [
        ("min", TokenKind::MIN, 1.0_f64),
        ("max", TokenKind::MAX, 1.0_f64),
        ("stddev", TokenKind::STDDEV, 0.0_f64),
        ("stdvar", TokenKind::STDVAR, 0.0_f64),
    ] {
        for fixed in [false, true] {
            let modifier = if fixed { " @ 1" } else { "" };
            let expression = format!("{operator} by(job)(counter_total{modifier})");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let request = if fixed {
                range(1000, 2000, 1000)
            } else {
                QueryRequest::Instant { time_ms: 1000 }
            };

            let mut provider = FixtureProvider::new(1, 1, 2);
            for series in &mut provider.series {
                series.source.sample = |_| Sample {
                    time_ms: 1000,
                    start_time_ms: 0,
                    value: SampleValue::FloatHistogram(Default::default()),
                };
            }
            let (answer, _observations, output) = collect_with_account(&query, &provider, request);
            assert!(answer.series.is_empty(), "{expression}");
            assert_eq!(answer.annotations.len(), 1, "{expression}");
            assert_eq!(
                answer.annotations.iter().next().unwrap().kind,
                AnnotationKind::HistogramIgnoredInAggregation(token)
            );
            drop(answer);
            output.snapshot().assert_memory_released();
            provider.assert_closed();

            let mut provider = FixtureProvider::new(1, 1, 2);
            provider.series[1].source.sample = |_| Sample {
                time_ms: 1000,
                start_time_ms: 0,
                value: SampleValue::FloatHistogram(Default::default()),
            };
            let (answer, _observations, output) = collect_with_account(&query, &provider, request);
            let expected = if fixed {
                vec![
                    (1000, float_result.to_bits()),
                    (2000, float_result.to_bits()),
                ]
            } else {
                vec![(1000, float_result.to_bits())]
            };
            assert_eq!(floats(&answer.series[0]), expected, "{expression}");
            assert_eq!(answer.annotations.len(), 1, "{expression}");
            assert_eq!(
                answer.annotations.iter().next().unwrap().kind,
                AnnotationKind::HistogramIgnoredInAggregation(token)
            );
            drop(answer);
            output.snapshot().assert_memory_released();
            provider.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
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

#[test]
fn general_aggregate_nested_fixed_and_dynamic_rules() {
    let control = Control::default();
    let engine = Engine::default();
    for fixed in [false, true] {
        let modifier = if fixed { " @ 1" } else { "" };
        let cases: [(String, f64); 4] = [
            (
                format!("sum by(job)(avg by(instance)(counter_total{modifier}))"),
                2.0,
            ),
            (
                format!("max by(job)(min by(instance)(counter_total{modifier}))"),
                1.0,
            ),
            (format!("sum(counter_total{modifier})"), 2.0),
            (format!("avg(counter_total{modifier})"), 1.0),
        ];
        for (expression, expected) in cases {
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = FixtureProvider::new(3, 17, 2);
            let request = if fixed {
                range(2000, 4000, 1000)
            } else {
                QueryRequest::Instant { time_ms: 1000 }
            };
            let (answer, observations) = collect(&query, &provider, request);
            let expected: Vec<_> = if fixed {
                [2000, 3000, 4000]
                    .map(|time| (time, expected.to_bits()))
                    .to_vec()
            } else {
                vec![(1000, expected.to_bits())]
            };
            assert_eq!(floats(&answer.series[0]), expected, "{expression}");
            observations.assert_memory_released();
            provider.assert_closed();
        }
    }

    for (expression, first, second) in [
        ("topk by(instance)(time(),counter_total)", 1.0, 2.0),
        ("bottomk by(instance)(time(),counter_total)", 1.0, 2.0),
        ("quantile by(job)(time()/2000,counter_total)", 1.0, 2.0),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(3, 17, 2);
        let (answer, observations) = collect(&query, &provider, range(1000, 2000, 1000));
        let mut values: Vec<_> = answer
            .series
            .iter()
            .flat_map(|series| series.points.iter())
            .map(|point| {
                let OwnedValue::Float(value) = point.value else {
                    panic!("float rule result")
                };
                (point.time_ms, value)
            })
            .collect();
        values.sort_by(|a, b| a.0.cmp(&b.0).then(a.1.total_cmp(&b.1)));
        if !expression.starts_with("quantile") {
            assert_eq!(values.len(), 4, "{expression}");
            assert_eq!(values[0], (1000, first), "{expression}");
            assert_eq!(values[1], (1000, first), "{expression}");
            assert_eq!(
                values[2..],
                [(2000, second), (2000, second)],
                "{expression}"
            );
        } else {
            assert_eq!(values, vec![(1000, first), (2000, second)], "{expression}");
        }
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn general_aggregate_selection_quantile_and_generated_labels() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, expected, rows) in [
        ("topk by(instance)(1,counter_total)", 1.0, 2),
        ("bottomk by(instance)(1,counter_total)", 1.0, 2),
        ("quantile by(job)(0.5,counter_total)", 1.0, 1),
        ("limitk(2,counter_total)", 1.0, 2),
        ("limit_ratio(1,counter_total)", 1.0, 2),
    ] {
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    parser: crate::frontend::ast::ParserOptions {
                        experimental_functions: true,
                        ..Default::default()
                    },
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let provider = FixtureProvider::new(1, 1, 2);
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
        let maximum: f64 = answer
            .series
            .iter()
            .filter_map(|series| series.points.first())
            .map(|point| {
                let OwnedValue::Float(value) = point.value else {
                    panic!("float selection result")
                };
                value
            })
            .fold(f64::NEG_INFINITY, f64::max);
        assert_eq!(maximum, expected, "{expression}");
        assert_eq!(answer.series.len(), rows, "{expression}");
        observations.assert_memory_released();
        provider.assert_closed();
    }

    let query = engine
        .compile(
            b"count_values(\"value\",counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[1].source.sample = two_counter;
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    let mut values: Vec<_> = answer
        .series
        .iter()
        .map(|series| {
            let value = series
                .labels
                .0
                .iter()
                .find(|label| &*label.name == b"value")
                .expect("generated value label")
                .value
                .to_vec();
            (value, floats(series))
        })
        .collect();
    values.sort_by(|a, b| a.0.cmp(&b.0));
    assert_eq!(values.len(), 2);
    assert_eq!(values[0].0, b"1");
    assert_eq!(values[1].0, b"2");
    for (_, points) in values {
        assert_eq!(points, [(1000, 1f64.to_bits())]);
    }
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            b"quantile by(job)(0.5,counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0]
        .labels
        .iter_mut()
        .find(|(name, _)| name == b"job")
        .expect("job label")
        .1
        .clear();
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert!(answer.series[0].labels.0.is_empty());
    drop(answer);
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn one_step_aggregations_order_groups_by_their_first_present_series() {
    // engine.go:1651-1667 numbers groups by their first series in the input matrix; on one
    // step (instant, a StepInvariantExpr, a one-step subquery) that matrix holds only the
    // series with a sample (1950-1953), and the result keeps group order (3946-4038,
    // 4232-4266, 854-866). z0, the first stored series of job="two", is stale at 1s, so
    // job="one" comes first, and wins the tie of topk over the averages. A range keeps the
    // first series with a point anywhere on its grid: z0 at 0s.
    // Expected values: Prometheus v0.315.0 through the conformance oracle.
    fn point(time_ms: i64, value: f64) -> Sample {
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    fn z0(index: usize) -> Sample {
        point(
            index as i64 * 1000,
            [4.0, f64::from_bits(STALE_NAN_BITS)][index],
        )
    }
    fn z1(index: usize) -> Sample {
        point(index as i64 * 1000, [1.0, 1.0][index])
    }
    fn z2(index: usize) -> Sample {
        point(index as i64 * 1000, [2.0, 1.0][index])
    }
    fn z3(index: usize) -> Sample {
        point(index as i64 * 1000, [3.0, 2.0][index])
    }
    fn z4(index: usize) -> Sample {
        point(index as i64 * 1000, [5.0, 2.0][index])
    }
    let provider = |page| {
        let mut provider = FixtureProvider::new(2, page, 5);
        let samples: [fn(usize) -> Sample; 5] = [z0, z1, z2, z3, z4];
        for (index, member) in provider.series.iter_mut().enumerate() {
            member.labels = vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (
                    b"job".to_vec(),
                    if index % 2 == 0 {
                        b"two".to_vec()
                    } else {
                        b"one".to_vec()
                    },
                ),
                (b"z".to_vec(), index.to_string().into_bytes()),
            ];
            member.source.sample = samples[index];
        }
        provider
    };
    let options = EngineOptions {
        parser: crate::frontend::ast::ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let instant = QueryRequest::Instant { time_ms: 1000 };
    let (one, two, three) = (1f64.to_bits(), 1.5f64.to_bits(), 3f64.to_bits());
    let cases: [(&str, QueryRequest, &[(&str, Option<&str>, &[(i64, u64)])]); 8] = [
        (
            "sum by(job)(m)",
            instant,
            &[
                ("one", None, &[(1000, three)]),
                ("two", None, &[(1000, three)]),
            ],
        ),
        (
            "topk by(job)(1, m)",
            instant,
            &[
                ("one", Some("3"), &[(1000, 2f64.to_bits())]),
                ("two", Some("4"), &[(1000, 2f64.to_bits())]),
            ],
        ),
        (
            "quantile by(job)(0.5, m)",
            instant,
            &[("one", None, &[(1000, two)]), ("two", None, &[(1000, two)])],
        ),
        (
            "topk(1, avg by(job)(m))",
            instant,
            &[("one", None, &[(1000, two)])],
        ),
        (
            "limitk by(job)(1, m)",
            instant,
            &[
                ("one", Some("1"), &[(1000, one)]),
                ("two", Some("2"), &[(1000, one)]),
            ],
        ),
        (
            "last_over_time(topk(1, avg by(job)(m))[1s:1s])",
            instant,
            &[("one", None, &[(1000, two)])],
        ),
        (
            "topk(1, avg by(job)(m @ 1))",
            range(0, 1000, 1000),
            &[("one", None, &[(0, two), (1000, two)])],
        ),
        (
            "topk(1, avg by(job)(m))",
            range(0, 1000, 1000),
            &[("two", None, &[(0, 0x400d_5555_5555_5555), (1000, two)])],
        ),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        for (expression, request, expected) in cases {
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            let members = provider(page);
            let (answer, _, account) = collect_with_account(&query, &members, request);
            let rows: Vec<_> = answer
                .series
                .iter()
                .map(|series| {
                    let label = |name: &[u8]| {
                        series
                            .labels
                            .0
                            .iter()
                            .find(|label| &*label.name == name)
                            .map(|label| String::from_utf8(label.value.to_vec()).unwrap())
                    };
                    (label(b"job").unwrap(), label(b"z"), floats(series))
                })
                .collect();
            let expected: Vec<_> = expected
                .iter()
                .map(|(job, z, points)| (job.to_string(), z.map(str::to_string), points.to_vec()))
                .collect();
            assert_eq!(rows, expected, "{expression}/{page}");
            drop(answer);
            account.snapshot().assert_memory_released();
            members.assert_closed();
        }
    }
}

#[test]
fn ranking_validates_the_complete_parameter_series_after_required_body_reads() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"topk((2 - time()) / 0, counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    // At 1s the rank is +Inf. At 2s it is NaN, which Go tests before overflow in rangeEvalAgg.
    for (request, fault_page, error_text) in [
        (
            QueryRequest::Instant { time_ms: 1000 },
            None,
            "Scalar value +Inf overflows int64",
        ),
        (range(1000, 3000, 1000), None, "Parameter value is NaN"),
        (range(1000, 3000, 1000), Some(2), "injected page failure"),
    ] {
        let mut provider = FixtureProvider::new(4, 1, 1);
        // With a one-point page, page index 2 contains the required sample at 3s.
        provider.series[0].source.fail_position = fault_page;
        let mut sink = Transaction::default();
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        let message = match &report.result {
            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
                if fault_page.is_none() =>
            {
                message
            }
            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(
                message,
            )))) if fault_page.is_some() => message,
            result => panic!("unexpected ranking result: {result:?}"),
        };
        assert_eq!(&**message, error_text.as_bytes());
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn general_aggregate_selection_reads_body_before_parameter_errors() {
    let control = Control::default();
    let engine = Engine::default();
    for parameter in ["0", "NaN", "Inf", "9223372036854774784"] {
        let expression = format!("topk({parameter},counter_total)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 2);
        provider.series[1].source.fail_open = true;
        let mut sink = Transaction::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 1000 },
            &control,
            &mut sink,
        );
        assert!(matches!(
            &report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Provider(_)
            )))
        ));
        assert_eq!((sink.commits, sink.aborts), (0, 1), "{expression}");
        provider.assert_closed();
        report.assert_retained_callback_error_memory();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn general_aggregate_window_inputs_include_typed_pending_values() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        "sum by(job)(avg_over_time(counter_total[4s]))",
        "min without(instance)(rate(counter_total[4s]))",
        "quantile by(job)(0.5,rate(counter_total[4s]))",
        "topk by(job)(1,avg_over_time(counter_total[4s]))",
        "count_values(\"value\",avg_over_time(counter_total[4s]))",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(24, 2, 3);
        let request = range(4000, 8000, 1000);
        let (answer, observations) = collect(&query, &provider, request);
        reference::check(&query, None, &answer, &observations);
        observations.assert_memory_released();
        provider.assert_closed();
    }

    let query = engine
        .compile(
            b"sum by(job)(last_over_time(counter_total[2s]))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(3, 17, 2);
    for series in &mut provider.series {
        series.source.sample = native_counter;
    }
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 2000 });
    let OwnedValue::Histogram(value) = &answer.series[0].points[0].value else {
        panic!("native grouped last_over_time")
    };
    assert_eq!(value.as_ref().count.to_bits(), 4f64.to_bits());
    assert_eq!(value.as_ref().sum.to_bits(), 8f64.to_bits());
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn general_aggregate_rebinds_generated_and_histogram_parent_identities() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        "sum(count_values(\"value\",counter_total))",
        "count_values(\"outer\",count_values(\"inner\",counter_total))",
        "label_replace(count_values(\"value\",counter_total),\"job\",\"rewritten\",\"job\",\".*\")",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(3, 17, 1);
        let (answer, observations) = collect(&query, &provider, range(1000, 3000, 1000));
        let points: Vec<_> = answer
            .series
            .iter()
            .flat_map(|series| series.points.iter())
            .map(|point| point.time_ms)
            .collect();
        assert_eq!(points, [1000, 2000, 3000], "{expression}");
        for series in &answer.series {
            assert!(
                floats(series)
                    .iter()
                    .all(|(_, bits)| *bits == 1f64.to_bits())
            );
            if expression.starts_with("label_replace") {
                assert!(
                    series
                        .labels
                        .0
                        .iter()
                        .any(|label| { &*label.name == b"job" && &*label.value == b"rewritten" })
                );
            }
        }
        observations.assert_memory_released();
        provider.assert_closed();
    }

    for expression in [
        "abs(histogram_quantile(0.5,counter_total))",
        "sum(histogram_quantile(0.5,counter_total))",
        "topk(1,histogram_quantile(0.5,counter_total))",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(3, 17, 2);
        for series in &mut provider.series {
            series.source.sample = native_counter;
        }
        let request = QueryRequest::Instant { time_ms: 1000 };
        let (answer, observations) = collect(&query, &provider, request);
        reference::check(&query, None, &answer, &observations);
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_aggregates_bind_the_initial_child_cardinality() {
    let control = Control::default();
    let engine = Engine::default();

    let query = engine
        .compile(
            b"count(topk(1000,counter_total))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(3, 17, 2);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 2f64.to_bits())]);
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);

    let query = engine
        .compile(
            b"count(topk(1000,counter_total @ 1))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(3, 17, 2);
    let (answer, observations) = collect(&query, &provider, range(2000, 4000, 1000));
    assert_eq!(
        floats(&answer.series[0]),
        [
            (2000, 2f64.to_bits()),
            (3000, 2f64.to_bits()),
            (4000, 2f64.to_bits()),
        ]
    );
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);

    fn late_counter(_: usize) -> Sample {
        Sample {
            time_ms: 2000,
            start_time_ms: 0,
            value: SampleValue::Float(2.0),
        }
    }
    let query = engine
        .compile(
            b"count(topk(1000,counter_total))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 17, 2);
    for series in &mut provider.series {
        series.source.sample = late_counter;
    }
    let (answer, observations) = collect(&query, &provider, range(1000, 2000, 1000));
    assert_eq!(floats(&answer.series[0]), [(2000, 2f64.to_bits())]);
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);

    let query = engine
        .compile(
            b"count(quantile by(instance)(0.5,counter_total))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(3, 17, 2);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 2f64.to_bits())]);
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_aggregate_map_parents_grow_collision_tables() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        "avg(topk(11,counter_total)) - 52",
        "avg(topk(11,counter_total @ 1)) - 52",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(3, 17, 2);
        let fixed = expression.contains('@');
        let request = if fixed {
            range(2000, 3000, 1000)
        } else {
            QueryRequest::Instant { time_ms: 1000 }
        };
        let (answer, observations) = collect(&query, &provider, request);
        let bits = (-51f64).to_bits();
        let expected = if fixed {
            vec![(2000, bits), (3000, bits)]
        } else {
            vec![(1000, bits)]
        };
        assert_eq!(floats(&answer.series[0]), expected, "{expression}");
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn count_values_subquery_allocates_fixed_rings_on_first_appearance() {
    let control = Control::default();
    let engine = Engine::default();
    for modifier in ["", " @ 4"] {
        let expression =
            format!("avg_over_time((count_values(\"value\",counter_total{modifier}))[4s:1s])");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(8, 17, 1);
        let request = range(4000, 8000, 1000);
        let (answer, observations) = collect(&query, &provider, request);
        assert!(!answer.series.is_empty(), "{expression}");
        reference::check(&query, None, &answer, &observations);
        observations.assert_memory_released();
        provider.assert_closed();
    }

    let query = engine
        .compile(
            br#"avg_over_time((count_values by(__name__,value)("value",{job="worker"}))[4s:1s])"#,
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[1]
        .labels
        .iter_mut()
        .find(|(name, _)| name == b"__name__")
        .expect("metric name")
        .1 = b"other_total".to_vec();
    let mut sink = Transaction::default();
    let report = query.execute_reported(
        &provider,
        QueryRequest::Instant { time_ms: 1000 },
        &control,
        &mut sink,
    );
    assert!(matches!(
        &report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
            "vector cannot contain metrics with the same labelset"
        )))
    ));
    assert_eq!((sink.commits, sink.aborts), (0, 1));
    provider.assert_closed();
    report.assert_retained_callback_error_memory();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_outer_arithmetic_composes_selector_aggregate_and_map_nodes() {
    let control = Control::default();
    let engine = Engine::default();
    let cases: [(&str, &str, &[f64]); 7] = [
        ("sum", "{child} - 2", &[0.0, 2.0, 4.0]),
        ("sum", "2 - {child}", &[0.0, -2.0, -4.0]),
        ("sum", "---{child}", &[-2.0, -4.0, -6.0]),
        (
            "sum",
            "-10^3 * -{child} ^ -1",
            &[500.0, 250.0, 1000.0 / 6.0],
        ),
        (
            "sum",
            "{child} / 0",
            &[f64::INFINITY, f64::INFINITY, f64::INFINITY],
        ),
        ("sum", "{child} == bool 2", &[1.0, 0.0, 0.0]),
        ("avg", "{child} - 1", &[0.0, 1.0, 2.0]),
    ];
    for (aggregate, template, values) in cases {
        for fixed in [false, true] {
            let modifier = if fixed { " @ 1" } else { "" };
            let child = format!("{aggregate} by(job)(counter_total{modifier})");
            let expression = template.replace("{child}", &child);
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
            assert_eq!(answer.series.len(), 1, "{expression}");
            let expected: Vec<_> = if fixed {
                [2000, 3000, 4000]
                    .map(|time| (time, values[0].to_bits()))
                    .to_vec()
            } else {
                [1000, 2000, 3000]
                    .into_iter()
                    .zip(values)
                    .map(|(time, value)| (time, value.to_bits()))
                    .collect()
            };
            assert_eq!(floats(&answer.series[0]), expected, "{expression}");
            assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
            observations.assert_memory_released();
            provider.assert_closed();
        }
    }

    for fixed in [false, true] {
        let modifier = if fixed { " @ 1" } else { "" };
        let expression = format!("sum by(job)(counter_total{modifier}) > 3");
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
        if fixed {
            assert!(answer.series.is_empty(), "{expression}");
        } else {
            assert_eq!(
                floats(&answer.series[0]),
                [(2000, 4f64.to_bits()), (3000, 6f64.to_bits())]
            );
        }
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_outer_arithmetic_owns_changed_labels_and_native_values_once() {
    let control = Control::default();
    let engine = Engine::default();

    let query = engine
        .compile(
            b"-sum by(__name__)(counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 1);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, (-1f64).to_bits())]);
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .all(|label| &*label.name != b"__name__")
    );
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            b"sum by(__name__)(counter_total) > 0",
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
            .any(|label| &*label.name == b"__name__")
    );
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            b"sum by(__name__)(counter_total) + 1",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 1);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 2f64.to_bits())]);
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .all(|label| &*label.name != b"__name__")
    );
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            b"-sum by(job)(counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = |_| Sample {
        time_ms: 1000,
        start_time_ms: 0,
        value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
            count: 2.0,
            sum: 4.0,
            ..Default::default()
        }),
    };
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    let OwnedValue::Histogram(value) = &answer.series[0].points[0].value else {
        panic!("expected native negation")
    };
    let value = value.as_ref();
    assert_eq!(value.count.to_bits(), (-2f64).to_bits());
    assert_eq!(value.sum.to_bits(), (-4f64).to_bits());
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            b"count by(job,instance)(counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0]
        .labels
        .iter_mut()
        .find(|(name, _)| name == b"instance")
        .expect("instance label")
        .1
        .clear();
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 1f64.to_bits())]);
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .any(|label| &*label.name == b"job")
    );
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .all(|label| &*label.name != b"instance")
    );
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            br#"sum by(__name__)({job="worker"}) == bool 0"#,
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[1]
        .labels
        .iter_mut()
        .find(|(name, _)| name == b"__name__")
        .expect("metric name")
        .1 = b"other_total".to_vec();
    let mut sink = Transaction::default();
    let report = query.execute_reported(
        &provider,
        QueryRequest::Instant { time_ms: 1000 },
        &control,
        &mut sink,
    );
    assert!(matches!(
        &report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
            "vector cannot contain metrics with the same labelset"
        )))
    ));
    assert_eq!((sink.commits, sink.aborts), (0, 1));
    provider.assert_closed();
    report.assert_retained_callback_error_memory();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_count_and_group_empty_and_disappearing_membership() {
    let control = Control::default();
    let engine = Engine::default();
    for operator in ["count", "group"] {
        for fixed in [false, true] {
            let modifier = if fixed { " @ 1" } else { "" };
            let expression = format!("{operator} by(instance)(counter_total{modifier})");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = FixtureProvider::new(0, 1, 2);
            let (answer, observations) = collect(&query, &provider, range(1000, 3000, 1000));
            assert!(answer.series.is_empty(), "{expression}");
            assert_eq!(observations.statistics.samples.total_queryable_samples, 0);
            assert_eq!(observations.statistics.samples.samples_read, 0);
            observations.assert_memory_released();
            provider.assert_closed();
        }

        let expression = format!("{operator} by(instance)(counter_total)");
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    lookback_ms: 1000,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 2);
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
        assert_eq!(answer.series.len(), 2, "{expression}");
        assert_eq!(floats(&answer.series[0]), [(1000, 1f64.to_bits())]);
        assert_eq!(floats(&answer.series[1]), [(4000, 1f64.to_bits())]);
        assert_eq!(observations.statistics.samples.total_queryable_samples, 2);
        observations.assert_memory_released();
        provider.assert_closed();
    }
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
fn raw_histogram_count_and_sum_use_composable_map_nodes() {
    let control = Control::default();
    let engine = Engine::default();
    for (function, aggregate, values) in [
        ("histogram_count", "sum", [2.0_f64, 4.0, 6.0]),
        ("histogram_sum", "sum", [4.0_f64, 8.0, 12.0]),
        ("histogram_count", "avg", [1.0_f64, 2.0, 3.0]),
    ] {
        for fixed in [false, true] {
            let modifier = if fixed { " @ 1" } else { "" };
            let expression =
                format!("{function}({aggregate} by(__name__,job)(counter_total{modifier}))");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(3, 17, 2);
            for series in &mut provider.series {
                series.source.sample = native_counter;
            }
            let request = if fixed {
                range(2000, 4000, 1000)
            } else {
                range(1000, 3000, 1000)
            };
            let (answer, observations) = collect(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{expression}");
            let expected: Vec<_> = if fixed {
                [2000, 3000, 4000]
                    .map(|time| (time, values[0].to_bits()))
                    .to_vec()
            } else {
                [1000, 2000, 3000]
                    .into_iter()
                    .zip(values)
                    .map(|(time, value)| (time, value.to_bits()))
                    .collect()
            };
            assert_eq!(floats(&answer.series[0]), expected, "{expression}");
            assert!(
                answer.series[0]
                    .labels
                    .0
                    .iter()
                    .any(|label| &*label.name == b"job")
            );
            assert!(
                answer.series[0]
                    .labels
                    .0
                    .iter()
                    .all(|label| &*label.name != b"__name__")
            );
            assert_eq!(observations.statistics.samples.total_queryable_samples, 66);
            observations.assert_memory_released();
            provider.assert_closed();
        }
    }

    for fixed in [false, true] {
        let modifier = if fixed { " @ 1" } else { "" };
        let expression = format!("histogram_count(sum(counter_total{modifier}))");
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
        assert!(answer.series.is_empty(), "{expression}");
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

fn zero_histogram(index: usize) -> Sample {
    Sample {
        value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
            count: 4.0,
            zero_count: 4.0,
            ..Default::default()
        }),
        ..crate::testing::test_storage::counter(index)
    }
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
fn instant_info_uses_source_time_and_preserves_or_drops_the_base_name() {
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [false, true] {
        let options = EngineOptions {
            parser: ParserOptions {
                experimental_functions: true,
                ..Default::default()
            },
            delayed_name_removal: delayed,
            ..Default::default()
        };
        for (expr, name, value) in [
            ("info(metric @ 2)", true, 4.0_f64),
            ("info(metric * 2)", false, 8.0),
        ] {
            let query = engine.compile(expr.as_bytes(), options, &control).unwrap();
            let mut provider = binary_provider(1, 1, &[b"metric", b"target_info", b"target_info"]);
            provider.filter_selectors = true;
            provider.series[0].source.sample = |i| doubled_counter(i + 1);
            for (index, member) in provider.series.iter_mut().enumerate().skip(1) {
                member.labels[1].1 = b"0".to_vec();
                member.labels.push((
                    b"version".to_vec(),
                    if index == 1 {
                        b"old".to_vec()
                    } else {
                        b"new".to_vec()
                    },
                ));
            }
            provider.series[2].source.sample = |i| doubled_counter(i + 1);
            let time = if name { 900_000 } else { 2000 };
            let (answer, observations) =
                collect(&query, &provider, QueryRequest::Instant { time_ms: time });
            let [series] = &answer.series[..] else {
                panic!("one productive base series")
            };
            assert_eq!(floats(series), [(time, value.to_bits())]);
            assert!(
                series
                    .labels
                    .0
                    .iter()
                    .any(|label| &*label.name == b"version" && &*label.value == b"new")
            );
            assert_eq!(
                series
                    .labels
                    .0
                    .iter()
                    .any(|label| &*label.name == b"__name__"),
                name
            );
            // The one base sample and both elected info floats participate; the later info timestamp wins.
            assert_eq!(observations.statistics.samples.total_queryable_samples, 3);
            drop(answer);
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn range_info_keeps_a_carried_base_and_credits_the_selected_candidates() {
    let engine = Engine::default();
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let mut provider = binary_provider(
        1,
        1,
        &[b"metric", b"target_info", b"target_info", b"target_info"],
    );
    provider.filter_selectors = true;
    for (index, tag) in [(1, b"old".as_slice()), (2, b"new")] {
        provider.series[index].labels[1].1 = b"0".to_vec();
        provider.series[index]
            .labels
            .push((b"version".to_vec(), tag.to_vec()));
    }
    provider.series[2].source.sample = |i| doubled_counter(i + 1);
    // This histogram belongs to an instance the base never selects.
    provider.series[3].source.sample = native_counter;
    let query = engine
        .compile(b"info(metric)", options, &Control::default())
        .unwrap();
    let (answer, cost) = collect(&query, &provider, range(1000, 3000, 1000));
    assert_eq!(answer.series.len(), 2);
    for series in &answer.series {
        let version = series
            .labels
            .0
            .iter()
            .find(|label| &*label.name == b"version")
            .unwrap();
        let times: &[i64] = match &*version.value {
            b"old" => &[1000],
            b"new" => &[2000, 3000],
            other => panic!("unexpected version {other:?}"),
        };
        assert_eq!(
            floats(series),
            times
                .iter()
                .map(|&t| (t, 1.0_f64.to_bits()))
                .collect::<Vec<_>>()
        );
    }
    // The base and old info point participate at all three ticks; the new info point at two.
    assert_eq!(cost.statistics.samples.total_queryable_samples, 3 + 3 + 2);
    drop((query, answer));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn range_info_checks_candidate_errors_against_the_completed_base() {
    let engine = Engine::default();
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let control = Control::default();
    let query = engine.compile(b"info(metric)", options, &control).unwrap();
    for late_base in [false, true] {
        for open_fault in [false, true] {
            let mut provider = binary_provider(1, 1, &[b"metric", b"metric", b"target_info"]);
            provider.filter_selectors = true;
            provider.series[1].source.sample = if late_base {
                |i| doubled_counter(i + 1)
            } else {
                |_| Sample {
                    time_ms: 2000,
                    start_time_ms: 0,
                    value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
                }
            };
            provider.series[2].labels[1].1 = b"1".to_vec();
            provider.series[2].source.sample = native_counter;
            provider.series[2].source.fail_open = open_fault;
            let mut sink = Transaction::default();
            let report =
                query.execute_reported(&provider, range(1000, 2000, 1000), &control, &mut sink);
            if late_base {
                if open_fault {
                    assert!(
                        matches!(
                            report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(_)
                            )))
                        ),
                        "{:?}",
                        report.result
                    );
                } else {
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) if message.starts_with(b"this should be an info metric, with float samples:")),
                        "{:?}",
                        report.result
                    );
                }
                assert_eq!((sink.commits, sink.aborts), (0, 1));
            } else {
                report.result.unwrap();
                assert_eq!((sink.commits, sink.aborts), (1, 0));
            }
            // Instance 0 appears twice. Instance 1 first appears at the final tick, if at all.
            // Go rejects an info histogram before charging it, and an unopened series contributes zero.
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                2 + u64::from(late_base)
            );
            provider.assert_closed();
        }
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn range_info_builds_identifying_patterns_before_charging_candidates() {
    let engine = Engine::default();
    let control = Control::default();
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let query = engine.compile(b"info(metric)", options, &control).unwrap();
    let mut provider = binary_provider(1, 1, &[b"metric", b"target_info"]);
    provider.filter_selectors = true;
    for member in &mut provider.series {
        member.labels[1].1 = vec![0xff, b'+'];
    }
    provider.series[1].source.sample = native_counter;
    let mut sink = Transaction::default();
    let report = query.execute_reported(&provider, range(1000, 2000, 1000), &control, &mut sink);
    // infoIdentifyingMatcherSets quotes '+' before compiling the whole sorted pattern.
    assert!(
        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Regex(message))) if &message[..] == b"error parsing regexp: invalid UTF-8: `\xff\\+`"),
        "{:?}",
        report.result
    );
    assert_eq!(
        report
            .observations
            .statistics
            .samples
            .total_queryable_samples,
        2
    );
    assert_eq!((sink.commits, sink.aborts), (0, 1));
    provider.assert_closed();
    drop((query, report));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn instant_info_reads_all_candidates_before_reporting_a_timestamp_conflict() {
    let control = Control::default();
    let engine = Engine::default();
    let settings = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let query = engine.compile(b"info(metric)", settings, &control).unwrap();
    for histogram in [false, true] {
        let mut provider = binary_provider(
            1,
            1,
            &[b"metric", b"target_info", b"target_info", b"target_info"],
        );
        provider.filter_selectors = true;
        for (index, series) in provider.series.iter_mut().enumerate().skip(1) {
            series.labels[1].1 = b"0".to_vec();
            series
                .labels
                .push((b"revision".to_vec(), index.to_string().into_bytes()));
        }
        if histogram {
            provider.series[3].source.sample = native_counter;
        }
        let mut sink = Transaction::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 1000 },
            &control,
            &mut sink,
        );
        let prefix: &[u8] = if histogram {
            b"this should be an info metric, with float samples:"
        } else {
            b"found duplicate series for info metric:"
        };
        assert!(
            matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) if message.starts_with(prefix)),
            "{:?}",
            report.result
        );
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            if histogram { 3 } else { 4 }
        );
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn aggregate_groups_the_enriched_instant_row() {
    let engine = Engine::default();
    let opts = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let mut provider = binary_provider(1, 1, &[b"metric", b"target_info"]);
    provider.filter_selectors = true;
    provider.series[1].labels[1].1 = b"0".to_vec();
    provider.series[1]
        .labels
        .push((b"version".to_vec(), b"new".to_vec()));
    for (expr, keep) in [
        ("sum(info(metric))", false),
        ("sum by(version)(info(metric))", true),
    ] {
        let query = engine
            .compile(expr.as_bytes(), opts, &Control::default())
            .unwrap();
        let (answer, cost) = collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
        let [series] = &answer.series[..] else {
            panic!("one base value")
        };
        assert_eq!(floats(series), [(1000, 1.0_f64.to_bits())]);
        let labels: Vec<_> = series
            .labels
            .0
            .iter()
            .map(|l| (&l.name[..], &l.value[..]))
            .collect();
        assert_eq!(
            labels,
            if keep {
                vec![(&b"version"[..], &b"new"[..])]
            } else {
                vec![]
            }
        );
        assert_eq!(cost.statistics.samples.total_queryable_samples, 2);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn instant_info_uses_the_absent_rows_identifying_labels_and_reference_time() {
    let engine = Engine::default();
    let opts = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    const FAR: i64 = (1_i64 << 53) + 2;
    for (reference, far) in [("2", false), ("9007199254740.994", true)] {
        let expr = format!(r#"info(absent(missing{{instance="0",job="worker"}} @ {reference}))"#);
        let query = engine
            .compile(expr.as_bytes(), opts, &Control::default())
            .unwrap();
        let mut provider = binary_provider(1, 1, &[b"target_info"]);
        provider.filter_selectors = true;
        provider.series[0].source.sample = if far {
            |_| Sample {
                time_ms: FAR,
                start_time_ms: 0,
                value: SampleValue::Float(1.),
            }
        } else {
            |_| Sample {
                time_ms: 2000,
                start_time_ms: 0,
                value: SampleValue::Float(1.),
            }
        };
        provider.series[0]
            .labels
            .push((b"version".to_vec(), b"new".to_vec()));
        let (answer, cost) = collect(&query, &provider, QueryRequest::Instant { time_ms: 0 });
        let [series] = &answer.series[..] else {
            panic!("absent produces one row")
        };
        assert_eq!(floats(series), [(0, 1.0_f64.to_bits())]);
        assert!(
            series
                .labels
                .0
                .iter()
                .any(|l| &*l.name == b"version" && &*l.value == b"new")
        );
        assert_eq!(cost.statistics.samples.total_queryable_samples, 1);
        drop((answer, query));
        cost.assert_memory_released();
    }
}

#[test]
fn histogram_graph_root_projects_native_labels_and_joins_disjoint_ticks() {
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [true, false] {
        let query = engine
            .compile(
                br#"histogram_fraction(-Inf,+Inf,{job="worker"})"#,
                EngineOptions {
                    delayed_name_removal: delayed,
                    lookback_ms: 500,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 2);
        for (i, series) in provider.series.iter_mut().enumerate() {
            series.labels = vec![
                (b"__name__".to_vec(), [b'a' + i as u8].to_vec()),
                (b"__type__".to_vec(), b"histogram".to_vec()),
                (b"__unit__".to_vec(), b"seconds".to_vec()),
                (b"job".to_vec(), b"worker".to_vec()),
            ];
        }
        provider.series[0].source.sample = zero_histogram;
        provider.series[1].source.sample = |i| zero_histogram(i + 1);
        let (answer, _) = collect(&query, &provider, range(1000, 2000, 1000));
        // All four observations are zero, so the full interval contains the entire population.
        let [row] = &answer.series[..] else {
            panic!("disjoint points with the same final labels form one row");
        };
        assert_eq!(
            floats(row),
            [(1000, 1.0_f64.to_bits()), (2000, 1.0_f64.to_bits())]
        );
        assert_eq!(row.labels.0.len(), 1);
        assert_eq!(&row.labels.0[0].name[..], b"job");
        assert_eq!(&row.labels.0[0].value[..], b"worker");
        drop(answer);
        provider.series[1].source.sample = zero_histogram;
        let mut sink = Transaction::default();
        let report =
            query.execute_reported(&provider, range(1000, 2000, 1000), &control, &mut sink);
        assert!(matches!(
            report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                "vector cannot contain metrics with the same labelset"
            )))
        ));
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_graph_root_plural_collision_yields_to_a_later_required_read() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            br#"histogram_quantiles(counter_total,"start",0.25,0.75)"#,
            EngineOptions {
                parser: ParserOptions {
                    experimental_functions: true,
                    ..Default::default()
                },
                delayed_name_removal: true,
                ..Default::default()
            },
            &control,
        )
        .unwrap();
    for source_fails in [false, true] {
        let mut provider = FixtureProvider::new(3, 1, 2);
        for series in &mut provider.series {
            series.labels[1].0 = b"start".to_vec();
            series.labels.sort_by(|a, b| a.0.cmp(&b.0));
            series.source.sample = zero_histogram;
        }
        if source_fails {
            provider.series[0].source.fail_position = Some(2);
        }
        let mut sink = Transaction::default();
        let report =
            query.execute_reported(&provider, range(1000, 3000, 1000), &control, &mut sink);
        if source_fails {
            assert!(
                matches!(report.result, Err(ExecutionError::Evaluation(
                EvaluationError::Storage(StorageError::Provider(ref e))
            )) if &e[..] == b"injected page failure"),
                "{:?}",
                report.result
            );
        } else {
            // Both native series write the same requested quantile to their only distinct label.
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
        }
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_graph_classic_monotonicity_counts_shared_callbacks() {
    fn bucket<const N: usize>(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float((N * (index + 1)) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let mut provider = FixtureProvider::new(3, 1, 3);
    let buckets: [(&[u8], fn(usize) -> Sample); 3] = [
        (b"1", bucket::<2>),
        (b"2", bucket::<1>),
        (b"+Inf", bucket::<4>),
    ];
    for (series, (bound, sample)) in provider.series.iter_mut().zip(buckets) {
        series.labels[1] = (b"le".to_vec(), bound.to_vec());
        series.labels.sort_by(|a, b| a.0.cmp(&b.0));
        series.source.sample = sample;
    }
    let control = Control::default();
    let engine = Engine::default();
    for (expression, occurrences, position) in [
        ("histogram_quantile(.5, counter_total)", 10, "(1:24)"),
        ("abs(histogram_quantile(.5, counter_total))", 10, "(1:28)"),
        (
            "histogram_quantile(scalar(histogram_quantile(.5, counter_total)) / 2, counter_total)",
            16,
            "(1:50)",
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, _) = collect(&query, &provider, range(1000, 3000, 1000));
        // Corrected buckets are 2n, 2n, 4n. Both calls select the first bound.
        assert_eq!(
            floats(&answer.series[0]),
            [1000, 2000, 3000].map(|t| (t, 1.0_f64.to_bits()))
        );
        assert_eq!(answer.annotations.len(), 1);
        let note = answer.annotations.iter().next().unwrap();
        // The inner shared count grows 1, 4, 10. The outer contributes 1+2+3
        // to the existing warning and keeps its first position.
        assert_eq!(note.occurrences, occurrences);
        assert!(
            std::str::from_utf8(note.message)
                .unwrap()
                .ends_with(position)
        );
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn general_map_classic_and_plural_histogram_calls() {
    fn one(_: usize) -> Sample {
        Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::Float(1.0),
        }
    }
    fn three(_: usize) -> Sample {
        Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::Float(3.0),
        }
    }
    fn four(_: usize) -> Sample {
        Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::Float(4.0),
        }
    }
    fn classic_histogram() -> FixtureProvider {
        let mut provider = FixtureProvider::new(1, 1, 3);
        let samples: [fn(usize) -> Sample; 3] = [one, three, four];
        for (index, (series, bound)) in provider
            .series
            .iter_mut()
            .zip(["1", "2", "+Inf"])
            .enumerate()
        {
            series.labels = series
                .labels
                .iter()
                .map(|(name, value)| {
                    (
                        name.clone(),
                        if name == b"instance" {
                            b"0".to_vec()
                        } else {
                            value.clone()
                        },
                    )
                })
                .collect();
            series
                .labels
                .push((b"le".to_vec(), bound.as_bytes().to_vec()));
            series.labels.sort_by(|a, b| a.0.cmp(&b.0));
            series.source.sample = samples[index];
        }
        provider
    }

    let control = Control::default();
    let engine = Engine::default();
    for (call, expected) in [
        ("histogram_quantile(0.5, {job=\"worker\"})", 1.5_f64),
        ("histogram_fraction(1, 3, {job=\"worker\"})", 0.5_f64),
    ] {
        for fixed in [false, true] {
            let expression = if fixed {
                call.replace("{job=\"worker\"}", "{job=\"worker\"} @ 1")
            } else {
                call.to_owned()
            };
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = classic_histogram();
            let request = if fixed {
                range(2000, 4000, 1000)
            } else {
                range(1000, 3000, 1000)
            };
            let (answer, observations) = collect(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{expression}");
            let times = if fixed {
                [2000, 3000, 4000]
            } else {
                [1000, 2000, 3000]
            };
            assert_eq!(
                floats(&answer.series[0]),
                times.map(|time| (time, expected.to_bits())),
                "{expression}"
            );
            assert!(answer.annotations.is_empty(), "{expression}");
            observations.assert_memory_released();
            provider.assert_closed();
        }
    }

    let query = engine
        .compile(
            br#"histogram_quantiles({job="worker"},"quantile",0.25,0.75)"#,
            EngineOptions {
                parser: ParserOptions {
                    experimental_functions: true,
                    ..ParserOptions::default()
                },
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    let provider = classic_histogram();
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(answer.series.len(), 2);
    for (quantile, expected) in [("0.25", 1.0_f64), ("0.75", 2.0_f64)] {
        let series = answer
            .series
            .iter()
            .find(|series| {
                series.labels.0.iter().any(|label| {
                    &*label.name == b"quantile" && &*label.value == quantile.as_bytes()
                })
            })
            .expect("plural quantile label");
        assert_eq!(floats(series), [(1000, expected.to_bits())]);
        assert!(
            series
                .labels
                .0
                .iter()
                .all(|label| &*label.name != b"__name__" && &*label.name != b"le")
        );
    }
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            br#"histogram_quantile(0.5, {job="worker"})"#,
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = classic_histogram();
    for series in &mut provider.series {
        series
            .labels
            .iter_mut()
            .find(|(name, _)| name == b"le")
            .expect("le label")
            .1 = b"invalid".to_vec();
    }
    let (answer, _, output) =
        collect_with_account(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert!(answer.series.is_empty());
    assert!(!answer.annotations.is_empty());
    drop(answer);
    output.snapshot().assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn delayed_cleanup_failure_keeps_the_annotations_of_the_whole_evaluation() {
    // With delayed name removal Go drops reserved labels in cleanupMetricLabels after the
    // whole evaluation (engine.go:1246-1254, 4316-4338). An empty destination label name sorts
    // first and DropReserved panics; Eval's named result keeps every annotation already
    // collected (1222-1244). Here: the monotonicity info of the steps at 0s, 2s and 4s.
    // Expected values: Prometheus v0.315.0 through the conformance oracle.
    fn point(index: usize, value: f64) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    fn full(index: usize) -> Sample {
        point(index, 3.0)
    }
    fn alternating(index: usize) -> Sample {
        point(index, [2.0, 3.0][index % 2])
    }
    let provider = |page| {
        let mut provider = FixtureProvider::new(6, page, 3);
        let samples: [fn(usize) -> Sample; 3] = [full, alternating, full];
        for ((series, bound), sample) in provider
            .series
            .iter_mut()
            .zip(["1", "2", "+Inf"])
            .zip(samples)
        {
            series.labels = vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (b"le".to_vec(), bound.as_bytes().to_vec()),
                (b"role".to_vec(), b"a".to_vec()),
            ];
            series.source.sample = sample;
        }
        provider
    };
    let info = |samples: u32, from: u32, to: u32, column: u32| {
        format!(
            "PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see \
             https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) \
             for metric name \"m\", from buckets 2 to 2, with a max diff of 1, over {samples} \
             samples from 1970-01-01T00:00:0{from}Z to 1970-01-01T00:00:0{to}Z (1:{column})"
        )
    };
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..ParserOptions::default()
        },
        delayed_name_removal: true,
        ..EngineOptions::default()
    };
    let plural = r#"histogram_quantiles(m,"",.25,.75)"#;
    let cases = [
        (
            plural.to_string(),
            range(0, 5000, 1000),
            Some(info(52, 0, 4, 21)),
        ),
        (
            format!("abs({plural})"),
            range(0, 5000, 1000),
            Some(info(52, 0, 4, 25)),
        ),
        (
            format!("sum without(q)({plural})"),
            range(0, 5000, 1000),
            Some(info(52, 0, 4, 36)),
        ),
        (
            plural.to_string(),
            range(0, 0, 1000),
            Some(info(1, 0, 0, 21)),
        ),
        (
            format!("abs({plural})"),
            QueryRequest::Instant { time_ms: 2000 },
            Some(info(1, 2, 2, 25)),
        ),
        (
            plural.to_string(),
            QueryRequest::Instant { time_ms: 1000 },
            None,
        ),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        for (expression, request, expected) in &cases {
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            let members = provider(page);
            let output = EngineAccounting::default().query();
            let mut sink = Collector::new(&output);
            let report = query.execute_request_reported_in(
                &members,
                (*request).into(),
                &control,
                &mut sink,
                &output,
            );
            let Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(message))) =
                &report.result
            else {
                panic!(
                    "{expression}/{page}: runtime failure, got {:?}",
                    report.result
                )
            };
            assert_eq!(
                &message[..],
                b"unexpected error: runtime error: index out of range [0] with length 0",
                "{expression}/{page}"
            );
            let messages: Vec<_> = report
                .annotations
                .iter()
                .map(|annotation| {
                    assert_eq!(
                        annotation.severity,
                        crate::model::annotations::Severity::Info,
                        "{expression}/{page}"
                    );
                    String::from_utf8(annotation.message.to_vec()).unwrap()
                })
                .collect();
            assert_eq!(
                messages,
                Vec::from_iter(expected.clone()),
                "{expression}/{page}"
            );
            members.assert_closed();
            drop(report);
            drop(sink);
            output.snapshot().assert_memory_released();
        }
    }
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

fn check_fixed_group_window(request: QueryRequest, times: &[i64]) {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum by (__name__) (rate(counter_total[3s] @ 4))",
            EngineOptions {
                delayed_name_removal: true,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(4, 1, 1);
    let (answer, cost) = collect(&query, &provider, request);
    // At @4 the interval (1s, 4s] contains 2, 3, 4. The counter rises by one per second.
    assert_eq!(answer.series.len(), 1);
    assert!(answer.series[0].labels.0.is_empty());
    assert!(
        floats(&answer.series[0])
            .into_iter()
            .eq(times.iter().map(|t| (*t, 1f64.to_bits())))
    );
    assert!(answer.annotations.is_empty());
    let stats = cost.statistics.samples;
    assert_eq!(
        (stats.total_queryable_samples, stats.samples_read),
        (3 * times.len() as u64, 3)
    );
    assert_eq!(
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed),
        1
    );
    drop((answer, query));
    cost.assert_memory_released();
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn fixed_group_window_closes_exact_endpoint_once() {
    check_fixed_group_window(QueryRequest::Instant { time_ms: 4_000 }, &[4_000]);
    check_fixed_group_window(range(0, 2_000, 1_000), &[0, 1_000, 2_000]);
}

#[test]
fn fixed_group_window_bounds_use_lookup_before_late_requests() {
    check_fixed_group_window(range(8_500, 10_500, 1_000), &[8_500, 9_500, 10_500]);
    check_fixed_group_window(range(6_000, 8_000, 1_000), &[6_000, 7_000, 8_000]);
}

fn rates_with_distinct_units(samples: usize) -> FixtureProvider {
    let mut provider = FixtureProvider::new(samples, 1, 2);
    for (series, unit) in provider
        .series
        .iter_mut()
        .zip([b"bytes".as_slice(), b"seconds"])
    {
        series.labels = vec![
            (b"__name__".to_vec(), b"m_total".to_vec()),
            (b"__unit__".to_vec(), unit.to_vec()),
            (b"job".to_vec(), b"one".to_vec()),
        ];
    }
    provider.series[1].source.sample = doubled_counter;
    provider
}

#[test]
fn grouped_rate_checks_the_inner_labels_before_delayed_cleanup() {
    let control = Control::default();
    let engine = Engine::default();
    let request = range(4_000, 6_000, 1_000);
    for (expression, keeps_job) in [
        ("sum by(job)(rate(m_total[2s]))", true),
        (
            "avg_over_time((sum by(job)(rate(m_total[2s])))[2s:1s])",
            true,
        ),
        ("sum by(__name__)(rate(m_total[2s]))", false),
    ] {
        for delayed in [false, true] {
            let provider = rates_with_distinct_units(6);
            let query = engine
                .compile(
                    expression.as_bytes(),
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            if !delayed {
                assert_overlapping_window_rows(&query, &provider, request, 0);
                continue;
            }
            let (answer, cost) = collect(&query, &provider, request);
            // The input counter slopes are 1 and 2. Both the sum and its rolling mean are 3.
            assert_eq!(answer.series.len(), 1);
            let series = &answer.series[0];
            if keeps_job {
                assert!(
                    matches!(&series.labels.0[..], [label] if &*label.name == b"job" && &*label.value == b"one")
                );
            } else {
                assert!(series.labels.0.is_empty());
            }
            assert_eq!(
                floats(series),
                [4_000, 5_000, 6_000].map(|t| (t, 3f64.to_bits()))
            );
            assert!(answer.annotations.is_empty());
            drop((answer, query));
            cost.assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn matcher_selected_rate_groups_apply_identity_at_the_child_and_root() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = binary_provider(4, 1, &[b"a_total", b"b_total"]);
    for member in &mut provider.series {
        member.labels.retain(|(name, _)| name != b"instance");
    }
    provider.series[1].source.sample = doubled_counter;
    provider.filter_selectors = true;
    let request = range(3_000, 4_000, 1_000);
    for delayed in [false, true] {
        for key in ["job", "__name__"] {
            let query = engine
                .compile(
                    format!(r#"sum by ({key})(rate({{job="worker"}}[3s]))"#).as_bytes(),
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..Default::default()
                    },
                    &control,
                )
                .unwrap();
            if !delayed || key == "__name__" {
                // Immediate rate fails in the child. Delayed cleanup discards one provisional
                // representative at each of 3s and 4s when the two group names are removed.
                assert_overlapping_window_rows(
                    &query,
                    &provider,
                    request,
                    if delayed { 2 } else { 0 },
                );
                continue;
            }
            let (answer, cost, account) = collect_with_account(&query, &provider, request);
            let [row] = &*answer.series else {
                panic!("expected both rates in one job")
            };
            assert!(
                matches!(&row.labels.0[..], [l] if &*l.name == b"job" && &*l.value == b"worker")
            );
            // Slopes 1 and 2, three input points per member per tick.
            assert_eq!(
                floats(row),
                [(3000, 3f64.to_bits()), (4000, 3f64.to_bits())]
            );
            assert_eq!(cost.statistics.samples.total_queryable_samples, 12);
            assert!(answer.annotations.is_empty());
            drop((answer, query));
            account.snapshot().assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_rate_cleans_distinct_groups_only_after_aggregation() {
    let engine = Engine::default();
    let control = Control::default();
    for expression in [
        "sum by(__unit__)(rate(m_total[2s]))",
        "sum without(job)(rate(m_total[2s]))",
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
        let request = range(2_000, 4_000, 1_000);
        let provider = rates_with_distinct_units(4);
        let mut sink = Transaction::default();
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        // Both units are group keys; removing them after aggregation leaves overlapping points.
        assert!(
            matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                    "vector cannot contain metrics with the same labelset"
                )))
            ),
            "{expression}"
        );
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        assert!(report.annotations.is_empty());
        provider.assert_closed();

        let mut provider = rates_with_distinct_units(2);
        provider.series[1].source.sample = |i| doubled_counter(i + 2);
        let (answer, cost) = collect(&query, &provider, request);
        // Each group now has a pair at a different tick. Delayed cleanup joins both points.
        assert_eq!(answer.series.len(), 1);
        assert!(answer.series[0].labels.0.is_empty());
        assert_eq!(
            floats(&answer.series[0]),
            [(2_000, 1f64.to_bits()), (4_000, 2f64.to_bits())]
        );
        assert!(answer.annotations.is_empty());
        drop((answer, query));
        cost.assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn binary_offsets_bind_each_lookup_and_publish_on_the_request_tick() {
    let control = Control::default();
    let engine = Engine::default();
    // Both cursors start at the lookback edge. Moving reads a:1..6 and b:1..4;
    // fixed @5 reads a:1..4 and b:1..2 once. Both have two participants at each of three ticks.
    for (modifier, first, left, right, reads) in [
        ("", 5_000, [4, 5, 6], [2, 3, 4], 10),
        (" @ 5", -3_000, [4, 4, 4], [2, 2, 2], 6),
    ] {
        let query = engine
            .compile(
                format!("a{modifier} offset 1s or b{modifier} offset 3s").as_bytes(),
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let mut provider = binary_provider(7, 1, &[b"a", b"b"]);
        provider.filter_selectors = true;
        let (answer, cost, account) =
            collect_with_account(&query, &provider, range(first, first + 2_000, 1_000));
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
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }

    // Neither 4s nor 5s has a point. The 3s predecessor supplies both ticks or suppresses both.
    for stale in [false, true] {
        let query = engine
            .compile(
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
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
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
        let (answer, cost, account) =
            collect_with_account(&query, &provider, range(first, first + 2_000, 1_000));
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
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn binary_source_free_vectors_keep_presence_and_the_request_clock() {
    let control = Control::default();
    let engine = Engine::default();
    for (rhs, times) in [
        ("vector(1)", &[1, 2, 3][..]),
        ("(vector(-1) == 1)", &[][..]),
        ("vector(0 / 0)", &[1, 2, 3][..]),
        ("(vector(time()) > 1)", &[2, 3][..]),
    ] {
        let query = engine
            .compile(
                format!("a and on() {rhs}").as_bytes(),
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let provider = binary_provider(3, 1, &[b"a"]);
        let (answer, cost, account) =
            collect_with_account(&query, &provider, range(1_000, 3_000, 1_000));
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
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }

    for (timestamp, expected) in [(1_456_790_399, 2.29_f64), (1_456_790_400, 3.01_f64)] {
        // The two UTC seconds straddle midnight on February 29 and March 1, 2016.
        let expression =
            format!("month(vector({timestamp})) + day_of_month(vector({timestamp})) / 100");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(0, 1, 0);
        let (answer, cost, account) =
            collect_with_account(&query, &provider, range(0, 2_000, 1_000));
        assert_eq!(answer.series.len(), 1);
        assert!(answer.series[0].labels.0.is_empty());
        assert_eq!(
            floats(&answer.series[0]),
            [0, 1_000, 2_000].map(|t| (t, expected.to_bits()))
        );
        assert_eq!(cost.statistics.samples.total_queryable_samples, 0);
        assert_eq!(cost.statistics.samples.samples_read, 0);
        assert_eq!(provider.counts.selections_opened.load(Ordering::Relaxed), 0);
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn absence_consumes_the_binary_result_at_each_tick() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in ["absent(a + on(job) b)", "absent(a and on(job) b)"] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = binary_provider(3, 1, &[b"a", b"b"]);
        provider.series[1].source.sample = |index| {
            let mut sample = crate::testing::test_storage::counter(index);
            if index == 1 {
                sample.value = SampleValue::Float(f64::from_bits(STALE_NAN_BITS));
            }
            sample
        };
        let (answer, cost, account) =
            collect_with_account(&query, &provider, range(1_000, 3_000, 1_000));
        // Only the middle tick lacks a b. Both operands still contribute every live lookup.
        assert_eq!(answer.series.len(), 1);
        assert!(answer.series[0].labels.0.is_empty());
        assert_eq!(floats(&answer.series[0]), [(2_000, 1.0_f64.to_bits())]);
        assert!(answer.annotations.is_empty());
        assert_eq!(cost.statistics.samples.total_queryable_samples, 5);
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_absence_consumes_aggregate_membership_on_each_root_tick() {
    let control = Control::default();
    let engine = Engine::default();
    for aggregate in ["sum", "max"] {
        for fixed in [false, true] {
            let modifier = if fixed { " @ 1" } else { "" };
            let expression = format!(
                "absent({aggregate}(nonexistent{{job=\"testjob\",instance=\"testinstance\"}}{modifier}))"
            );
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = FixtureProvider::new(1, 1, 0);
            let request = if fixed {
                range(2000, 4000, 1000)
            } else {
                range(1000, 3000, 1000)
            };
            let (answer, observations) = collect(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{expression}");
            assert!(answer.series[0].labels.0.is_empty(), "{expression}");
            let expected = if fixed {
                [2000, 3000, 4000]
            } else {
                [1000, 2000, 3000]
            };
            assert_eq!(
                floats(&answer.series[0]),
                expected.map(|time| (time, 1f64.to_bits())),
                "{expression}"
            );
            assert_eq!(observations.statistics.samples.total_queryable_samples, 0);
            assert_eq!(observations.statistics.samples.samples_read, 0);
            observations.assert_memory_released();
            provider.assert_closed();
        }
    }

    for fixed in [false, true] {
        let modifier = if fixed { " @ 1" } else { "" };
        let expression = format!("absent(sum(counter_total{modifier}))");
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
        assert!(answer.series.is_empty(), "{expression}");
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        observations.assert_memory_released();
        provider.assert_closed();
    }

    let query = engine
        .compile(
            b"absent(sum by(instance)(counter_total))",
            EngineOptions {
                lookback_ms: 1000,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 2);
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
    assert_eq!(answer.series.len(), 1);
    assert_eq!(
        floats(&answer.series[0]),
        [(2000, 1f64.to_bits()), (3000, 1f64.to_bits())]
    );
    assert_eq!(observations.statistics.samples.total_queryable_samples, 2);
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_raw_selector_resumes_sparse_future_pages() {
    let query = Engine::default()
        .compile(
            b"sum by(job)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(2, page, 2);
        for series in &mut provider.series {
            series.source.sample = |index| Sample {
                time_ms: if index == 0 { 1000 } else { 4000 },
                start_time_ms: if index == 0 { 500 } else { 3500 },
                value: SampleValue::Float((index + 1) as f64),
            };
        }
        let (answer, observations) = collect(&query, &provider, range(1000, 6000, 1000));
        assert_eq!(answer.series.len(), 1, "page {page}");
        assert_eq!(
            floats(&answer.series[0]),
            [
                (1000, 2f64.to_bits()),
                (2000, 2f64.to_bits()),
                (3000, 2f64.to_bits()),
                (4000, 4f64.to_bits()),
                (5000, 4f64.to_bits()),
                (6000, 4f64.to_bits()),
            ],
            "page {page}"
        );
        assert_eq!(
            observations.statistics.samples.total_queryable_samples, 12,
            "page {page}"
        );
        assert_eq!(
            observations.statistics.samples.samples_read, 4,
            "page {page}"
        );
        observations.assert_memory_released();
    }
}

#[test]
fn grouped_raw_selector_failure_drains_every_remaining_tick() {
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum by(job)(counter_total)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    for mode in ["open", "read"] {
        let mut provider = FixtureProvider::new(2, 1, 2);
        provider.series[0].source.sample = |index| Sample {
            time_ms: if index == 0 { 1000 } else { 4000 },
            start_time_ms: 0,
            value: SampleValue::Float((index + 1) as f64),
        };
        provider.series[1].source.failure_message = Some(b"member b failure");
        if mode == "open" {
            provider.series[1].source.fail_open = true;
        } else {
            provider.series[1].source.fail_page = Some(0);
        }
        let mut sink = Transaction::default();
        let report = query.execute_reported(
            &provider,
            range(2000, 4000, 1000),
            &Control::default(),
            &mut sink,
        );
        assert!(matches!(
            &report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message))))
                if &message[..] == b"member b failure"
        ));
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            3,
            "{mode}"
        );
        assert_eq!(
            report.observations.statistics.samples.samples_read, 2,
            "{mode}"
        );
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
        report.assert_retained_callback_error_memory();
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_member_failures_keep_roster_order_and_forward_reads_are_accounted() {
    fn member_a(index: usize) -> Sample {
        let time_ms = (index as i64 + 1) * 1000;
        Sample {
            time_ms,
            start_time_ms: time_ms - 100,
            value: SampleValue::Float(index as f64 + 1.0),
        }
    }
    fn member_b(index: usize) -> Sample {
        let time_ms = (index as i64 + 1) * 1000;
        Sample {
            time_ms,
            start_time_ms: time_ms - 100,
            value: SampleValue::Float(6.0 - index as f64),
        }
    }

    let engine = Engine::default();
    for expression in [
        "sum by (job)(changes(counter_total[3s]))",
        "sum by (job)(changes(counter_total[3s]) + 0)",
    ] {
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    lookback_ms: 750,
                    ..Default::default()
                },
                &Control::default(),
            )
            .unwrap();
        for page in [1, 17, 1024] {
            for (mode, mask) in [("healthy", 0), ("a-only", 1), ("b-only", 2), ("both", 3)] {
                let mut provider = FixtureProvider::new(5, page, 2);
                provider.series[0].source.sample = member_a;
                provider.series[1].source.sample = member_b;
                provider.series[1].source.count = 3;
                for (ordinal, row) in provider.series.iter_mut().enumerate() {
                    let count = row.source.count;
                    row.source.failure_message = Some(if ordinal == 0 {
                        b"member a: data ends at 5000"
                    } else {
                        b"member b: data ends at 3000"
                    });
                    if mask & (1 << ordinal) != 0 {
                        row.source.fail_position = Some(count.div_ceil(page));
                    }
                }
                let mut sink = Transaction::default();
                let report = query.execute_reported(
                    &provider,
                    range(2000, 6250, 1000),
                    &Control::default(),
                    &mut sink,
                );
                let counts = &provider.series[0].source.counters;
                if mask == 0 {
                    report.result.as_ref().unwrap();
                    assert_eq!((sink.commits, sink.aborts), (1, 0));
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        21
                    );
                    assert_eq!(counts.opened.load(Ordering::Relaxed), 2);
                    // Five points from member A and three from B feed all 21 memberships.
                    assert_eq!(report.observations.samples_fetched, 8);
                } else {
                    let (message, logical) = match mode {
                        "a-only" | "both" => (&b"member a: data ends at 5000"[..], 11),
                        "b-only" => (&b"member b: data ends at 3000"[..], 18),
                        _ => unreachable!(),
                    };
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(actual)))) if &actual[..] == message),
                        "{expression} page={page} mode={mode}"
                    );
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        logical,
                        "{expression} page={page} mode={mode}"
                    );
                    assert_eq!(
                        report.observations.statistics.samples.samples_read, 8,
                        "{expression} page={page} mode={mode}"
                    );
                    assert_eq!((sink.commits, sink.aborts), (0, 1));
                    report.assert_retained_callback_error_memory();
                }
                provider.assert_closed();
                if mask == 0 {
                    report.observations.assert_memory_released();
                } else {
                    drop(report);
                }
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_open_failure_arbitrates_an_earlier_required_read() {
    let provider_count = 5;
    let mut provider = FixtureProvider::new(provider_count, 1, 2);
    provider.series[0].source.fail_position = Some(provider_count);
    provider.series[0].source.failure_message = Some(b"member a: data ends at 5000");
    provider.series[1].source.fail_open = true;
    provider.series[1].source.failure_message =
        Some(b"member b: cursor_open failed before its first sample");
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum by (job)(changes(counter_total[3s]))",
            EngineOptions {
                lookback_ms: 750,
                ..Default::default()
            },
            &Control::default(),
        )
        .unwrap();
    let mut sink = Transaction::default();
    let report = query.execute_reported(
        &provider,
        range(2000, 6250, 1000),
        &Control::default(),
        &mut sink,
    );
    assert!(matches!(
        &report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message))))
            if &message[..] == b"member a: data ends at 5000"
    ));
    assert_eq!(
        report
            .observations
            .statistics
            .samples
            .total_queryable_samples,
        11
    );
    assert_eq!(report.observations.statistics.samples.samples_read, 5);
    assert_eq!((sink.commits, sink.aborts), (0, 1));
    provider.assert_closed();
    report.assert_retained_callback_error_memory();
    drop((report, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_window_keeps_float_order_across_a_mixed_tick() {
    let engine = Engine::default();
    for (op, first, last) in [("sum", 6f64, 18f64), ("avg", 2f64, 6f64)] {
        let query = engine
            .compile(
                format!("{op} by (job) (last_over_time(counter_total[1s]))").as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let mut provider = FixtureProvider::new(3, 1, 3);
        fn point<const N: usize>(i: usize) -> Sample {
            Sample {
                time_ms: (i as i64 + 1) * 1000,
                start_time_ms: 0,
                value: if N == 2 && i == 1 {
                    SampleValue::FloatHistogram(Default::default())
                } else {
                    SampleValue::Float((N * (i + 1)) as f64)
                },
            }
        }
        provider.series[0].source.sample = point::<1>;
        provider.series[1].source.sample = point::<2>;
        provider.series[2].source.sample = point::<3>;
        // (1, 2, 3) and (3, 6, 9) survive. The middle mixed group warns once.
        let (answer, _, account) = collect_with_account(&query, &provider, range(1000, 3000, 1000));
        assert_eq!(answer.series.len(), 1);
        assert_eq!(
            floats(&answer.series[0]),
            [(1000, first.to_bits()), (3000, last.to_bits())]
        );
        assert_eq!(answer.annotations.len(), 1);
        assert_eq!(
            answer.annotations.iter().next().unwrap().kind,
            AnnotationKind::MixedFloatsHistogramsAggregation
        );
        drop(answer);
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn grouped_rate_uses_one_cursor_per_member_and_releases_a_short_member() {
    let q = Engine::default()
        .compile(
            b"sum by(job)(rate(counter_total[5m]))",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let request = range(600_000, 1_200_000, 15_000);
    let mut fetched: Vec<u64> = Vec::new();
    for page in [1, 17, 1024] {
        let p = || {
            let mut p = FixtureProvider::new(1_210, page, 3);
            p.series[1].source.count = 650;
            p.series[2].source.count = 0;
            p
        };
        let source = p();
        let (got, observed) = collect(&q, &source, request);
        assert_eq!(got.series.len(), 1);
        reference::check(&q, None, &got, &observed);
        let counts = &source.series[0].source.counters;
        assert_eq!(counts.opened.load(Ordering::Relaxed), 3);
        // Delivered points are counted once and must not depend on the provider page size.
        fetched.push(observed.samples_fetched);
        observed.assert_memory_released();
    }
    assert!(
        fetched.windows(2).all(|pair| pair[0] == pair[1]),
        "{fetched:?}"
    );
}

#[test]
fn cancellation_after_provisional_group_output_closes_the_whole_roster() {
    let q = Engine::default()
        .compile(
            b"avg by(job)(avg_over_time(counter_total[4s]))",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let s = FixtureProvider::new(24, 2, 3);
    let control = Control::default();
    let mut sink = Transaction {
        cancel_on_chunk: Some(control.cancellation.clone()),
        ..Default::default()
    };
    let request = range(4_000, 20_000, 1_000);
    let report = q.execute_reported(&s, request, &control, &mut sink);
    assert!(report.result.is_err());
    assert_eq!((sink.points, sink.commits, sink.aborts), (1, 0, 1));
    s.assert_closed();
    assert_eq!(collect(&q, &s, request).0.series[0].points.len(), 17);
}

fn grouped_clock_fixture(page_size: usize) -> FixtureProvider {
    fn point((time_ms, value): (i64, f64)) -> Sample {
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    let mut provider = FixtureProvider::new(11, page_size, 2);
    provider.series[0].source.sample = |i| {
        point(
            [
                (1000, 2.),
                (2000, 4.),
                (3000, 4.),
                (4000, 8.),
                (6000, 7.),
                (7000, 8.),
                (8000, 16.),
                (9000, 14.),
                (10000, 28.),
                (11000, 100.),
                (12000, 200.),
            ][i],
        )
    };
    provider.series[1].source.count = 5;
    provider.series[1].source.sample = |i| {
        point(
            [
                (3000, 2.),
                (4000, 4.),
                (6000, f64::from_bits(STALE_NAN_BITS)),
                (7000, 2.),
                (8000, 4.),
            ][i],
        )
    };
    provider
}

#[test]
fn computed_range_checks_its_own_output_hash_after_grouping() {
    let control = Control::default();
    let engine = Engine::default();
    let request = range(2_000, 4_000, 1_000);
    for (expression, outer) in [
        ("sum by (a) (rate(counter_total[2s]))", false),
        (
            "avg_over_time((sum by (a) (rate(counter_total[2s])))[2s:1s])",
            true,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        for (i, row) in provider.series.iter_mut().enumerate() {
            row.labels = vec![
                (b"__name__".to_vec(), b"counter_total".to_vec()),
                (
                    b"a".to_vec(),
                    crate::testing::test_storage::FULL_LABEL_HASH_COLLISION_VALUES[i].to_vec(),
                ),
                (b"z".to_vec(), vec![b'a' + i as u8]),
            ];
        }
        let (answer, cost) = collect(&query, &provider, request);
        assert!(answer.annotations.is_empty());
        assert_eq!(answer.series.len(), 2);
        for value in crate::testing::test_storage::FULL_LABEL_HASH_COLLISION_VALUES {
            let series = answer
                .series
                .iter()
                .find(|row| {
                    matches!(&row.labels.0[..], [label]
                if &*label.name == b"a" && &*label.value == value)
                })
                .expect("distinct group");
            assert_eq!(
                floats(series),
                [2000, 3000, 4000].map(|t| (t, 1f64.to_bits()))
            );
        }
        // At 1s the child rate has only one sample. The outer windows hold 1, 2 and 2 points per group.
        let logical = if outer { 2 * (1 + 2 + 2) } else { 2 * 3 * 2 };
        let samples = cost.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (logical, 8)
        );
        assert_eq!(cost.output_samples, 6);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            2
        );
        drop(answer);
        cost.assert_memory_released();
    }
}

#[test]
fn computed_window_ring_releases_only_produced_inner_ticks() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum_over_time(counter_total[50s:5s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(2, 1, 1);
    provider.series[0].source.sample = |i| Sample {
        time_ms: i as i64 * 10_000,
        ..crate::testing::test_storage::counter(i)
    };
    let (answer, work) = collect(&query, &provider, range(-50_000, 70_000, 60_000));
    // At 10s the inner grid contributes 1, 1 and 2. At 70s ten inner ticks each contribute 2.
    assert_eq!(
        floats(&answer.series[0]),
        [(10_000, 4.0_f64.to_bits()), (70_000, 20.0_f64.to_bits())]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 13);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_count_releases_inner_points_in_overlapping_and_disjoint_windows() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"count_over_time(counter_total[4s:1s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    // At 4s and 6s, the four-point windows share 3s and 4s. At 4s and 8s they
    // are disjoint. Both report eight logical memberships from one delivery per input.
    for (last, step) in [(6_000_i64, 2_000), (8_000, 4_000)] {
        let provider = FixtureProvider::new((last / 1_000) as usize, 1, 1);
        let (answer, work) = collect(&query, &provider, range(4_000, last, step));
        assert_eq!(
            floats(&answer.series[0]),
            [(4_000, 4.0_f64.to_bits()), (last, 4.0_f64.to_bits())]
        );
        assert_eq!(work.statistics.samples.total_queryable_samples, 8);
        assert_eq!(work.samples_fetched, (last / 1_000) as u64);
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_endpoints_and_transitions_feed_overlapping_windows() {
    let control = Control::default();
    let engine = Engine::default();
    let provider = FixtureProvider::new(6, 1, 1);
    // y=t has three rising transitions and no resets in each four-point window.
    for (function, first, second) in [
        ("first_over_time", 1.0_f64, 3.0_f64),
        ("last_over_time", 4.0, 6.0),
        ("changes", 3.0, 3.0),
        ("resets", 0.0, 0.0),
    ] {
        let expression = format!("{function}(counter_total[4s:1s])");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, work) = collect(&query, &provider, range(4_000, 6_000, 2_000));
        assert_eq!(
            floats(&answer.series[0]),
            [(4_000, first.to_bits()), (6_000, second.to_bits())],
            "{function}"
        );
        assert_eq!(work.samples_fetched, 6);
        assert_eq!(work.statistics.samples.total_queryable_samples, 8);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_rates_fold_the_same_float_inputs_once() {
    let control = Control::default();
    let engine = Engine::default();
    let provider = FixtureProvider::new(6, 1, 1);
    // Each four-second window sees y=t across three elapsed seconds. The
    // extrapolation adds the missing leading second, including the zero at t=0.
    for (function, value) in [("rate", 1.0_f64), ("increase", 4.0), ("delta", 4.0)] {
        let expression = format!("{function}(counter_total[4s:1s])");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, work) = collect(&query, &provider, range(4_000, 6_000, 2_000));
        assert_eq!(
            floats(&answer.series[0]),
            [(4_000, value.to_bits()), (6_000, value.to_bits())],
            "{function}"
        );
        assert_eq!(work.samples_fetched, 6);
        assert_eq!(work.statistics.samples.total_queryable_samples, 8);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn header_instant_tails_fetch_every_physical_input_once() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(6, 1, 1);
    provider.series[0].source.sample = |index| {
        let count = index as f64 + 1.0;
        Sample {
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count,
                zero_count: count,
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    };
    for (selector, fetched) in [("counter_total[4s]", 6), ("counter_total[4s] @ 4", 4)] {
        for function in ["irate", "idelta"] {
            let query = engine
                .compile(
                    format!("histogram_count({function}({selector}))").as_bytes(),
                    EngineOptions::default(),
                    &control,
                )
                .unwrap();
            let (answer, work) = collect(&query, &provider, range(4_000, 6_000, 2_000));
            let bits = 1.0_f64.to_bits(); // The newest two counts increase by one over one second.
            assert_eq!(floats(&answer.series[0]), [(4_000, bits), (6_000, bits)]);
            assert_eq!(work.samples_fetched, fetched, "{function} {selector}");
            assert_eq!(work.statistics.samples.total_queryable_samples, 8 * 11);
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn forward_native_rate_applies_resets_to_the_difference_in_order() {
    let control = Control::default();
    let engine = Engine::default();
    // In the first window (0 - 1e16) + 1e16 + 1 = 1. Adding the resets
    // together first would round away the 1. In the second window the first
    // pair replaces its predecessor with zero, then the reset adds 1 to 2.
    for source in ["counter_total[4s]", "counter_total[4s:1s]"] {
        let mut provider = FixtureProvider::new(5, 1, 1);
        provider.series[0].source.sample = |index| {
            let count = [1e16, 1e16, 1.0, 0.0, 2.0][index];
            Sample {
                value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                    count,
                    zero_count: count,
                    ..Default::default()
                }),
                ..crate::testing::test_storage::counter(index)
            }
        };
        let expression = format!("increase({source})");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, work) = collect(&query, &provider, range(4_000, 5_000, 1_000));
        let points = &answer.series[0].points;
        assert_eq!(points.len(), 2);
        for (point, expected) in points.iter().zip([4.0_f64 / 3.0, 4.0]) {
            let OwnedValue::Histogram(histogram) = &point.value else {
                panic!("expected native increase");
            };
            assert_eq!(
                histogram.as_ref().count.to_bits(),
                expected.to_bits(),
                "{source}"
            );
        }
        assert_eq!(work.samples_fetched, 5);
        assert_eq!(work.statistics.samples.total_queryable_samples, 8 * 11);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_native_sum_and_average_keep_chronological_window_membership() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(6, 1, 1);
    provider.series[0].source.sample = |index| {
        let count = index as f64 + 1.0;
        Sample {
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count,
                zero_count: count,
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    };
    for (function, first, second) in [
        ("sum_over_time", 10.0_f64, 18.0_f64),
        ("avg_over_time", 2.5, 4.5),
    ] {
        let expression = format!("histogram_count({function}(counter_total[4s:1s]))");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, work) = collect(&query, &provider, range(4_000, 6_000, 2_000));
        // The two native populations have counts 1..=4 and 3..=6.
        assert_eq!(
            floats(&answer.series[0]),
            [(4_000, first.to_bits()), (6_000, second.to_bits())],
            "{function}"
        );
        assert_eq!(work.samples_fetched, 6);
        // Each bucket-free histogram contributes eleven logical sample units.
        assert_eq!(work.statistics.samples.total_queryable_samples, 8 * 11);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_count_sample_peak_is_independent_of_inner_history() {
    let control = Control::default();
    let engine = Engine::default();
    let peaks = [8, 128].map(|width| {
        let expression = format!("count_over_time(counter_total[{width}s:1s])");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(width, 1, 1);
        let tick = width as i64 * 1_000;
        let (answer, work) = collect(&query, &provider, QueryRequest::Instant { time_ms: tick });
        assert_eq!(
            floats(&answer.series[0]),
            [(tick, (width as f64).to_bits())]
        );
        assert_eq!(
            work.statistics.samples.total_queryable_samples,
            width as u64
        );
        assert_eq!(work.samples_fetched, width as u64);
        work.statistics.samples.peak_samples
    });
    // With one series and one outer tick the child publishes one value at a time.
    // The accumulator holds only counts, so the 120 extra inner ticks own no extra samples.
    assert_eq!(peaks[0], peaks[1]);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn invariant_computed_count_uses_one_inner_window_for_all_request_ticks() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"count_over_time(counter_total[4s:1s] @ 4)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(4, 1, 1);
    let (answer, work) = collect(&query, &provider, range(6_000, 10_000, 2_000));
    // The fixed source members at 1s through 4s contribute to each of three outputs.
    assert_eq!(
        floats(&answer.series[0]),
        [
            (6_000, 4.0_f64.to_bits()),
            (8_000, 4.0_f64.to_bits()),
            (10_000, 4.0_f64.to_bits())
        ]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 12);
    assert_eq!(work.samples_fetched, 4);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_predict_keeps_request_origin_while_releasing_offset_inner_points() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"predict_linear(counter_total[4s:1s] offset 1s, 2)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(6, 1, 1);
    let (answer, work) = collect(&query, &provider, range(5_000, 7_000, 2_000));
    // The source windows end at 4s and 6s. The source values are y=t in seconds,
    // so the request clocks of 5s and 7s predict 7 and 9 at a two-second horizon.
    assert_eq!(
        floats(&answer.series[0]),
        [(5_000, 7.0_f64.to_bits()), (7_000, 9.0_f64.to_bits())]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 8);
    assert_eq!(work.samples_fetched, 6);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_ring_replays_both_typed_lanes_from_one_fixed_slot() {
    use crate::eval::series::{TickLanes, Vector};
    use crate::model::result::OwnedHistogram;
    let account = EngineAccounting::default().query();
    let control = Control::default();
    let mut row = crate::eval::series::Row::new(&control, &account);
    let bounds = TimeBounds {
        start_ms: 0,
        end_ms: 1_000,
    };
    let float = || {
        (
            200,
            TickLanes::single(crate::base::statistics::ValueParts::new(
                OwnedValue::Float(-0.0),
                &account,
            )),
        )
    };
    let histogram = || {
        (
            300,
            TickLanes::Histogram(OwnedHistogram::new(
                crate::histogram::FloatHistogram::default(),
                AllocationContext::new(&account, MemoryKind::Workspace),
            )),
        )
    };
    for pair in [(float(), float()), (histogram(), histogram())] {
        assert!(matches!(
            TickLanes::pair(pair.0, pair.1),
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                crate::histogram::call::DUPLICATE_LABELSET
            )))
        ));
    }
    let hist_weight = crate::base::statistics::weight(SampleValueRef::FloatHistogram(
        crate::histogram::FloatHistogram::default().as_ref(),
    ));
    for float_first in [true, false] {
        let mut reader = crate::eval::series::direct_values(bounds, 1, &account).unwrap();
        let (hist_start, lanes) = if float_first {
            TickLanes::pair(float(), histogram())
        } else {
            TickLanes::pair(histogram(), float())
        }
        .unwrap();
        reader
            .produce(1_000, hist_start, Some(lanes), &mut row)
            .unwrap();
        // Both the owned values and their participation in the ring are charged.
        assert_eq!(account.current_samples(), 2 * (1 + hist_weight));
        for matrix_end in [1_000, 1_500] {
            let mut observed = Vec::new();
            reader
                .window_row(0, matrix_end, &mut row, &mut |point| {
                    let sample = point.sample;
                    let bits = match sample.value {
                        SampleValueRef::Float(value) => Some(value.to_bits()),
                        SampleValueRef::FloatHistogram(_) => None,
                        _ => panic!("unexpected integer histogram"),
                    };
                    observed.push((sample.time_ms, sample.start_time_ms, bits));
                    Ok(ControlFlow::Continue(()))
                })
                .unwrap();
            let float_lane = (1_000, 200, Some((-0.0f64).to_bits()));
            assert_eq!(observed[0], float_lane);
            if matrix_end == 1_000 {
                assert_eq!(observed.len(), 1);
            } else {
                // Acquisition ends at 1000, interior to the requested matrix.
                assert_eq!(&observed[1..], &[(1_000, 300, None)]);
            }
        }
        reader.release(1_001, &mut row).unwrap();
        assert_eq!(account.current_samples(), 0);
        drop(reader);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn disjoint_subquery_ring_rejects_a_sixth_unreleased_point() {
    let grid = Grid {
        start_ms: 0,
        end_ms: 120_000,
        interval_ms: 60_000,
    };
    let (schedule, _) = window_schedule(grid, 5_000_000_000, 0).unwrap();
    let capacity = computed_ring_capacity(schedule.width, 1_000).unwrap();
    let account = EngineAccounting::default().query();
    let control = Control::default();
    let mut row = crate::eval::series::Row::new(&control, &account);
    let bounds = TimeBounds {
        start_ms: 0,
        end_ms: 6_000,
    };
    let mut input = crate::eval::series::direct_values(bounds, capacity, &account).unwrap();
    let point = || {
        Some(crate::base::statistics::ValueParts::new(
            OwnedValue::Float(1.0),
            &account,
        ))
    };
    // Exactly five integer-second points can coexist in (T-5s,T].
    for second in 1..=5 {
        input
            .produce(
                second * 1_000,
                0,
                point().map(crate::eval::series::TickLanes::single),
                &mut row,
            )
            .unwrap();
    }
    assert!(matches!(
        input.produce(
            6_000,
            0,
            point().map(crate::eval::series::TickLanes::single),
            &mut row
        ),
        Err(ExecutionError::Internal)
    ));
    drop(input);
    account.snapshot().assert_memory_released();
}

#[test]
fn subquery_ring_covers_a_fractional_window_across_the_epoch() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum_over_time(counter_total[2500ms:1s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(8, 1, 1);
    provider.series[0].source.sample = |index| Sample {
        time_ms: (index as i64 - 6) * 1_000,
        start_time_ms: 0,
        value: SampleValue::Float(1.0),
    };
    let (answer, work) = collect(&query, &provider, range(-3_000, 1_000, 500));
    // The open 2.5-second window holds three whole seconds at integer ends and two at half seconds.
    assert_eq!(answer.series.len(), 1);
    assert!(
        floats(&answer.series[0])
            .into_iter()
            .eq([3.0_f64, 2.0, 3.0, 2.0, 3.0, 2.0, 3.0, 2.0, 3.0]
                .into_iter()
                .enumerate()
                .map(|(i, v)| (-3_000 + i as i64 * 500, v.to_bits())))
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 23);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn disjoint_subquery_releases_gap_ticks_before_each_five_second_window() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum_over_time(m[5s:1s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = binary_provider(2, 1, &[b"m"]);
    provider.series[0].source.sample = |index| Sample {
        time_ms: index as i64 * 10_000,
        ..crate::testing::test_storage::counter(index)
    };
    let (answer, work) = collect(&query, &provider, range(0, 120_000, 60_000));
    // At 0 only the first sample exists. Each later (T-5s,T] has five lookups of 2.
    assert_eq!(
        floats(&answer.series[0]),
        [
            (0, 1.0_f64.to_bits()),
            (60_000, 10.0_f64.to_bits()),
            (120_000, 10.0_f64.to_bits())
        ]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 11);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_window_histogram_hints_describe_the_sampled_subquery() {
    use crate::histogram::{COUNTER_RESET, FloatHistogram, GAUGE, NOT_RESET, UNKNOWN_RESET};
    fn counter_histogram(index: usize) -> Sample {
        let (time_ms, count, reset_hint) = [
            (3000, 109.0, UNKNOWN_RESET),
            (5000, 3.0, COUNTER_RESET),
            (6000, 6.0, NOT_RESET),
            (9000, 15.0, NOT_RESET),
        ][index];
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                count,
                zero_count: count,
                sum: 0.0,
                reset_hint,
                ..Default::default()
            }),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(4, 1, 1);
    provider.series[0].source.sample = counter_histogram;
    let query = engine
        .compile(
            b"increase(counter_total[10s:3s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let (answer, _) = collect(&query, &provider, QueryRequest::Instant { time_ms: 10_000 });
    // The subquery selects 109, 6, 15 and misses the raw reset at 5s. The corrected increase is 15 * (10/6).
    let OwnedValue::Histogram(value) = &answer.series[0].points[0].value else {
        panic!("native increase")
    };
    assert_eq!(value.as_ref().count, 25.0);
    drop((answer, query));
    fn with_hint<const H: u8>(i: usize) -> Sample {
        let mut sample = counter_histogram(0);
        sample.time_ms = 1000 * (i as i64 + 1);
        let SampleValue::FloatHistogram(h) = &mut sample.value else {
            unreachable!()
        };
        h.reset_hint = H;
        sample
    }
    let fixtures: [(fn(usize) -> Sample, u8, u8); 4] = [
        (with_hint::<COUNTER_RESET>, COUNTER_RESET, UNKNOWN_RESET),
        (with_hint::<NOT_RESET>, NOT_RESET, UNKNOWN_RESET),
        (with_hint::<UNKNOWN_RESET>, UNKNOWN_RESET, UNKNOWN_RESET),
        (with_hint::<GAUGE>, GAUGE, GAUGE),
    ];
    for (sample, bare, consumed) in fixtures {
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.sample = sample;
        for (expr, expected) in [
            ("counter_total[1s:1s]", bare),
            ("last_over_time(counter_total[1s:1s])", consumed),
        ] {
            let query = engine
                .compile(expr.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let (answer, _) = collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
            let OwnedValue::Histogram(value) = &answer.series[0].points[0].value else {
                panic!("native subquery")
            };
            assert_eq!(value.as_ref().reset_hint, expected, "{expr}");
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn direct_window_absence_scans_all_members_with_equal_projected_labels() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(1, 1, 2);
    for (ordinal, series) in provider.series.iter_mut().enumerate() {
        series.labels[0].1 = vec![b'a' + ordinal as u8];
        series.labels[1].1 = b"same".to_vec();
    }
    for delayed in [false, true] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..Default::default()
        };
        for fixed in [false, true] {
            let selector = if fixed {
                r#"{job="worker"}[1s] @ 1"#
            } else {
                r#"{job="worker"}[1s]"#
            };
            let query = engine
                .compile(
                    format!("absent_over_time({selector})").as_bytes(),
                    options,
                    &control,
                )
                .unwrap();
            let (answer, work) = collect(&query, &provider, range(1000, 3000, 1000));
            if fixed {
                assert!(answer.series.is_empty());
            } else {
                assert_eq!(
                    floats(&answer.series[0]),
                    [(2000, 1.0_f64.to_bits()), (3000, 1.0_f64.to_bits())]
                );
                assert_eq!(answer.series[0].labels.0.len(), 1);
                assert_eq!(&answer.series[0].labels.0[0].name[..], b"job");
            }
            // Two stored members participate at one moving tick, or all three copies of the fixed lookup.
            assert_eq!(
                work.statistics.samples.total_queryable_samples,
                if fixed { 6 } else { 2 }
            );
            assert_eq!(work.statistics.samples.samples_read, 2);
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_window_absence_uses_the_union_of_inner_points() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"absent_over_time(counter_total[2s:1s])",
            EngineOptions {
                lookback_ms: 500,
                ..Default::default()
            },
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 2);
    for (tick, missing) in [(5000, true), (1000, false)] {
        let (answer, _) = collect(&query, &provider, QueryRequest::Instant { time_ms: tick });
        if missing {
            assert_eq!(answer.series.len(), 1);
            assert!(answer.series[0].labels.0.is_empty());
            assert_eq!(floats(&answer.series[0]), [(tick, 1.0_f64.to_bits())]);
        } else {
            assert!(answer.series.is_empty());
        }
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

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
fn ranking_and_label_updates_consume_grouped_window_rows() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(4, 1, 2);
    provider.series[1].source.sample = doubled_counter;
    let group = "sum by (__name__,job)(rate(counter_total[3s]))";
    for delayed in [false, true] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..Default::default()
        };
        for (expr, name) in [
            (format!("topk(10,{group})"), None),
            (
                format!(r#"label_replace({group},"__name__","$1","__name__","(.+)")"#),
                delayed.then_some(b"counter_total".as_slice()),
            ),
            (
                format!(r#"label_replace({group},"__name__","other","__name__","never")"#),
                None,
            ),
            (format!("sum by (job)(abs({group}))"), None),
        ] {
            let query = engine.compile(expr.as_bytes(), options, &control).unwrap();
            let (answer, cost, account) =
                collect_with_account(&query, &provider, range(3_000, 4_000, 1_000));
            let [row] = &*answer.series else {
                panic!("expected one grouped series for {expr}")
            };
            // Each three-point window has slopes 1/s and 2/s. Group before ranking or rewriting.
            assert_eq!(
                floats(row),
                [(3000, 3f64.to_bits()), (4000, 3f64.to_bits())],
                "{expr}"
            );
            assert_eq!(
                row.labels.0.len(),
                1 + usize::from(name.is_some()),
                "{expr}"
            );
            assert_eq!(
                row.labels
                    .0
                    .iter()
                    .find(|l| &*l.name == b"__name__")
                    .map(|l| &*l.value),
                name,
                "{expr}"
            );
            assert!(
                row.labels
                    .0
                    .iter()
                    .any(|l| &*l.name == b"job" && &*l.value == b"worker")
            );
            assert!(answer.annotations.is_empty(), "{expr}");
            assert_eq!(
                cost.statistics.samples.total_queryable_samples, 12,
                "{expr}"
            );
            drop((answer, query));
            account.snapshot().assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_maps_over_grouped_windows_use_the_compiled_bucket_projection() {
    fn counter(index: usize) -> Sample {
        let n = (index + 1) as f64;
        Sample {
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                zero_threshold: 1.0,
                count: n,
                zero_count: n,
                sum: n * 0.25,
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = binary_provider(4, 1, &[b"m_total", b"m_total"]);
    for member in &mut provider.series {
        member.source.sample = counter;
    }
    for (expr, values) in [
        // The last two histograms each have sum n/4. The merged rate is symmetric in the zero bucket.
        (
            "histogram_sum(sum(last_over_time(m_total[3s])))",
            [1.5_f64, 2.0],
        ),
        ("histogram_quantile(.5,sum(rate(m_total[3s])))", [0.0, 0.0]),
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, _, account) =
            collect_with_account(&query, &provider, range(3_000, 4_000, 1_000));
        let [row] = &*answer.series else {
            panic!("expected one grouped native result for {expr}")
        };
        assert!(row.labels.0.is_empty());
        assert_eq!(
            floats(row),
            [(3000, values[0].to_bits()), (4000, values[1].to_bits())]
        );
        assert!(answer.annotations.is_empty());
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_window_rate_groups_classic_buckets_at_every_clock() {
    fn bucket<const RATE: usize>(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(((index + 1) * RATE) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(4, 1, 3);
    let bounds: [(&[u8], fn(usize) -> Sample); 3] = [
        (b"1", bucket::<1>),
        (b"2", bucket::<3>),
        (b"+Inf", bucket::<4>),
    ];
    for (series, (bound, sample)) in provider.series.iter_mut().zip(bounds) {
        series.labels[1] = (b"le".to_vec(), bound.to_vec());
        series.labels.sort_by(|a, b| a.0.cmp(&b.0));
        series.source.sample = sample;
    }
    for (modifier, request, times) in [
        ("", QueryRequest::Instant { time_ms: 3000 }, vec![3000]),
        (" @ 3", range(3000, 4000, 1000), vec![3000, 4000]),
        ("", range(3000, 4000, 1000), vec![3000, 4000]),
    ] {
        let rate = format!("rate(counter_total[3s]{modifier})");
        // Cumulative rates at the three bounds have ratio 1:3:4. Rank 2 is halfway from 1 to 2.
        for (expr, value) in [
            (format!("histogram_quantile(.5,{rate})"), 1.5_f64),
            (
                format!("histogram_quantile(.5,sum by (job,le)({rate}))"),
                1.5_f64,
            ),
            (
                format!("histogram_quantile(.5,avg by (job,le)({rate}))"),
                1.5_f64,
            ),
            (format!("histogram_fraction(1,3,{rate})"), 0.5_f64),
        ] {
            let query = engine
                .compile(expr.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let (answer, _) = collect(&query, &provider, request);
            assert!(answer.annotations.is_empty(), "{expr}");
            let [row] = &answer.series[..] else {
                panic!("expected one combined bucket series for {expr}")
            };
            assert_eq!(
                floats(row),
                times
                    .iter()
                    .map(|t| (*t, value.to_bits()))
                    .collect::<Vec<_>>(),
                "{expr}"
            );
            assert_eq!(row.labels.0.len(), 1);
            assert_eq!(&row.labels.0[0].name[..], b"job");
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_group_statistics_decode_each_series_before_aggregation() {
    use crate::histogram::{FloatHistogram, Span};
    fn histogram<const EARLY: bool>(i: usize) -> Sample {
        let count = if EARLY {
            [3.0, 2.0, 2.0, 3.0]
        } else {
            [0.0, 2.0, 3.0, 2.0]
        }[i];
        Sample {
            time_ms: i as i64 * 60_000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                count,
                sum: 1.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 3,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0; 3].into()),
                ..Default::default()
            }),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(4, 1, 2);
    provider.series[0].source.sample = histogram::<true>;
    provider.series[1].source.sample = histogram::<false>;
    // native_histograms.test:1941. The last raw point resets only the late counter.
    for (expr, first, last) in [
        ("histogram_count(sum(counter_total))", 3.0_f64, 5.0_f64),
        ("histogram_count(avg(counter_total))", 1.5, 2.5),
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for (time, value, notes) in [(300_000, last, 1), (30_000, first, 0)] {
            let (answer, work) =
                collect(&query, &provider, QueryRequest::Instant { time_ms: time });
            assert_eq!(
                floats(&answer.series[0]),
                [(time, value.to_bits())],
                "{expr}"
            );
            assert_eq!(
                answer
                    .annotations
                    .iter()
                    .filter(|n| n
                        .raw_message
                        .windows(b"conflicting counter resets".len())
                        .any(|s| s == b"conflicting counter resets"))
                    .count(),
                notes,
                "{expr}"
            );
            assert_eq!(
                work.statistics.samples.total_queryable_samples, 22,
                "two header samples for {expr}"
            );
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn statistics_windows_forget_the_previous_histogram_where_go_seeks() {
    use crate::histogram::{FloatHistogram, NOT_RESET, UNKNOWN_RESET};
    use crate::model::annotations::HistogramOperation;
    // fold_geometry `geometry-reset-hint-*`: P (count 8) precedes the window (4000, 5000]
    // whose first histogram (count 4) has an unknown hint and the second a not-reset hint.
    // Go derives the unknown hint from the previous histogram it read, unless its
    // buffered iterator sought past the sample where the previous step stopped.
    fn point(index: usize, points: &[(i64, f64, Option<u8>)]) -> Sample {
        let (time_ms, count, hint) = points[index];
        Sample {
            time_ms,
            start_time_ms: 0,
            value: match hint {
                None => SampleValue::Float(count),
                Some(reset_hint) => SampleValue::FloatHistogram(FloatHistogram {
                    reset_hint,
                    count,
                    zero_count: count,
                    sum: count,
                    ..Default::default()
                }),
            },
        }
    }
    const WINDOW: [(i64, f64, Option<u8>); 2] =
        [(4100, 4., Some(UNKNOWN_RESET)), (5000, 5., Some(NOT_RESET))];
    fn lookahead(index: usize) -> Sample {
        point(index, &[(2600, 8., Some(NOT_RESET)), WINDOW[0], WINDOW[1]])
    }
    fn endpoint(index: usize) -> Sample {
        point(index, &[(3000, 8., Some(NOT_RESET)), WINDOW[0], WINDOW[1]])
    }
    fn gap(index: usize) -> Sample {
        point(index, &[(3500, 8., Some(NOT_RESET)), WINDOW[0], WINDOW[1]])
    }
    fn seek_to_lower(index: usize) -> Sample {
        point(
            index,
            &[
                (3500, 1., None),
                (4000, 8., Some(NOT_RESET)),
                WINDOW[0],
                WINDOW[1],
            ],
        )
    }
    let aggregation = [AnnotationKind::HistogramCounterResetCollision(
        HistogramOperation::Aggregation,
    )];
    let addition = [AnnotationKind::HistogramCounterResetCollision(
        HistogramOperation::Addition,
    )];
    type Expected<'a> = (&'a [(i64, f64)], &'a [AnnotationKind]);
    // Values and annotations as the oracle answers the fold_geometry cases.
    let geometries: [(&str, fn(usize) -> Sample, usize, Expected, Expected); 4] = [
        (
            "lookahead",
            lookahead,
            3,
            (&[(3000, 8.), (5000, 9.)], &aggregation),
            (&[(3000, 16.)], &addition),
        ),
        (
            "endpoint",
            endpoint,
            3,
            (&[(3000, 8.), (5000, 9.)], &[]),
            (&[(5000, 9.)], &[]),
        ),
        ("gap", gap, 3, (&[(5000, 9.)], &[]), (&[(5000, 9.)], &[])),
        (
            "seek-to-lower",
            seek_to_lower,
            4,
            (&[(5000, 9.)], &aggregation),
            (&[], &addition),
        ),
    ];
    let engine = Engine::default();
    let control = Control::default();
    for (index, expr) in [
        "histogram_count(sum_over_time(counter_total[1s]))",
        "histogram_count(last_over_time(counter_total[1s]) + last_over_time(counter_total[1s] offset 100ms))",
    ]
    .into_iter()
    .enumerate()
    {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for (name, sample, count, sum, pair) in geometries {
            let (points, notes) = [sum, pair][index];
            for page_size in [1, 17, 1024] {
                let mut provider = FixtureProvider::new(count, page_size, 1);
                provider.series[0].source.sample = sample;
                let (answer, _) = collect(&query, &provider, range(1000, 5000, 2000));
                let actual: Vec<_> = answer.series.iter().flat_map(floats).collect();
                let wanted: Vec<_> = points.iter().map(|(t, v)| (*t, v.to_bits())).collect();
                assert_eq!(actual, wanted, "{name} {expr} page {page_size}");
                let kinds: Vec<_> = answer.annotations.iter().map(|n| n.kind).collect();
                assert_eq!(kinds, notes, "{name} {expr} page {page_size}");
            }
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn histogram_binary_operands_keep_their_own_decoding_mode() {
    use crate::histogram::{FloatHistogram, GAUGE, Span};
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = |_| Sample {
        time_ms: 0,
        start_time_ms: 0,
        value: SampleValue::FloatHistogram(FloatHistogram {
            count: 10.0,
            sum: 50.0,
            reset_hint: GAUGE,
            positive_spans: Some(
                vec![Span {
                    offset: 0,
                    length: 4,
                }]
                .into(),
            ),
            positive_buckets: Some(vec![1.0, 2.0, 3.0, 4.0].into()),
            ..Default::default()
        }),
    };
    // native_histograms.test:1975. The enclosing function selects the decoder independently on each AST path.
    for (expr, value, units) in [
        (
            "histogram_count(counter_total unless histogram_quantile(.5,counter_total) < 3)",
            10.0_f64,
            24,
        ),
        (
            "histogram_quantile(.5,counter_total unless histogram_count(counter_total) == 0)",
            3.1748021039363987,
            26,
        ),
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, work) = collect(&query, &provider, QueryRequest::Instant { time_ms: 60_000 });
        assert_eq!(
            floats(&answer.series[0]),
            [(60_000, value.to_bits())],
            "{expr}"
        );
        assert_eq!(
            work.statistics.samples.total_queryable_samples, units,
            "{expr}"
        );
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_groups_follow_the_subquery_clock_and_count_outer_memberships() {
    let q = Engine::default()
        .compile(
            b"avg_over_time((sum by (job) (rate(counter_total[2s])))[4s:2s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    // Only the child has a tick at six seconds, and neither input has a productive rate there.
    let points = [
        (5000, 4.0f64.to_bits()),
        (8000, 10.0f64.to_bits()),
        (11000, 12.0f64.to_bits()),
    ];
    for (first, want, total, returned, present) in [
        (5000, &points[..], 5, [41, 45, 105], 13),
        (8000, &points[1..], 3, [22, 25, 44], 7),
    ] {
        let request = range(first, 12000, 3000);
        // R1 replays retained inner windows; larger pages include more physical positions.
        for (size, returned) in [1, 2, 1024].into_iter().zip(returned) {
            let p = grouped_clock_fixture(size);
            let (answer, stats) = collect(&q, &p, request);
            assert_eq!(answer.series.len(), 1);
            assert_eq!(floats(&answer.series[0]), want);
            assert_eq!(stats.statistics.samples.total_queryable_samples, total);
            assert_eq!(stats.statistics.samples.samples_read, present);
            let counts = &p.series[0].source.counters;
            assert_eq!(counts.opened.load(Ordering::Relaxed), 2);
            let _ = returned;
            stats.assert_memory_released();
        }
    }
    let p = grouped_clock_fixture(1);
    let control = Control::default();
    let mut sink = Transaction {
        cancel_on_chunk: Some(control.cancellation.clone()),
        ..Default::default()
    };
    let report = q.execute_reported(&p, range(5000, 12000, 3000), &control, &mut sink);
    assert!(report.result.is_err());
    assert_eq!((sink.commits, sink.aborts, sink.points), (0, 1, 1));
    p.assert_closed();
}

#[test]
fn extending_the_subquery_clock_keeps_the_same_live_workspace() {
    let q = Engine::default()
        .compile(
            b"avg_over_time((sum by (job) (rate(counter_total[60s])))[60s:10s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut peaks = Vec::new();
    for end in [900_000, 5_400_000] {
        let p = FixtureProvider::new(5_500, 17, 3);
        let mut sink = Transaction::default();
        let report = q.execute_reported(
            &p,
            range(600_000, end, 15_000),
            &Control::default(),
            &mut sink,
        );
        report.result.unwrap();
        assert_eq!(sink.points, ((end - 600_000) / 15_000 + 1) as usize);
        assert_eq!(
            p.series[0].source.counters.opened.load(Ordering::Relaxed),
            3
        );
        peaks.push((
            report.observations.statistics.samples.peak_samples,
            report.observations.memory[MemoryKind::Workspace as usize].peak,
        ));
        report.observations.assert_memory_released();
        p.assert_closed();
    }
    assert_eq!(peaks[0], peaks[1]);
}

#[test]
fn a_final_point_is_delivered_after_the_stored_cursor_closes() {
    let p = FixtureProvider::new(12, 1, 1);
    let q = Engine::default()
        .compile(
            b"rate(counter_total[4s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut sink = Transaction {
        require_closed: Some(p.series[0].source.counters.clone()),
        ..Default::default()
    };
    let report = q.execute_reported(&p, range(8000, 8000, 1000), &Control::default(), &mut sink);
    report.result.unwrap();
    assert_eq!((sink.points, sink.commits, sink.aborts), (1, 1, 0));
    p.assert_closed();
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

#[test]
fn fixed_child_credits_precede_delayed_duplicate_cleanup() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        r#"ceil({__name__=~"a|b"} @ 1)"#,
        r#"changes({__name__=~"a|b"}[1s] @ 1)"#,
    ] {
        let options = EngineOptions {
            delayed_name_removal: true,
            ..Default::default()
        };
        let query = engine
            .compile(expression.as_bytes(), options, &control)
            .unwrap();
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
            assert_eq!((sink.commits, sink.aborts), (0, 1));
            provider.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn binary_matching_failure_consumes_both_operand_matrices() {
    let control = Control::default();
    let engine = Engine::default();
    fn ends_stale(index: usize) -> Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        if index == 2 {
            sample.value = SampleValue::Float(f64::from_bits(STALE_NAN_BITS));
        }
        sample
    }
    for (expression, duplicate_right) in [("lhs > on(job) rhs", false), ("rhs > on(job) lhs", true)]
    {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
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
            assert_eq!((sink.commits, sink.aborts), (0, 1));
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
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn subquery_producers_without_matched_rows_contribute_no_outer_memberships() {
    let engine = Engine::default();
    let control = Control::default();
    for (expression, duplicate) in [
        ("sum_over_time((lhs + on(instance) rhs)[2s:1s])", false),
        ("count_over_time((lhs > on(job) rhs)[2s:1s])", true),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = binary_provider(2, 1, &[b"lhs", b"lhs", b"rhs"]);
        provider.filter_selectors = true;
        let mut sink = Transaction::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 2000 },
            &control,
            &mut sink,
        );
        if duplicate {
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                    "multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)"
                )))
            ));
        } else {
            report.result.unwrap();
        }
        // Instance keys are disjoint, or matching by job fails before a matrix member exists.
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            0
        );
        assert_eq!(
            (sink.points, sink.commits, sink.aborts),
            (0, usize::from(!duplicate), usize::from(duplicate))
        );
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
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
    let engine = Engine::default();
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
        let query = engine
            .compile(expression.as_bytes(), options, &control)
            .unwrap();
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
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn delayed_root_wrappers_preserve_the_selected_members_name_mark() {
    let control = Control::default();
    let engine = Engine::default();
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
        lookback_ms: 500,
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
        let query = engine
            .compile(expression.as_bytes(), options, &control)
            .unwrap();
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
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn delayed_set_publication_merges_float_and_histogram_lanes() {
    let engine = Engine::default();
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
        let query = engine
            .compile(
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
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn histogram_pointwise_identity_checks_only_productive_members() {
    let control = Control::default();
    let engine = Engine::default();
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
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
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
            assert_eq!((sink.commits, sink.aborts), (0, 1));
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
    engine.accounting.snapshot().assert_memory_released();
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
    let engine = Engine::default();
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
        let query = engine
            .compile(
                br#"avg_over_time((sum by (__type__,job)(last_over_time(m_total[2s])))[2s:1s])"#,
                EngineOptions {
                    lookback_ms: 500,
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
            assert_eq!((sink.commits, sink.aborts), (0, 1));
            provider.assert_closed();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

fn binary_provider(count: usize, page: usize, names: &[&[u8]]) -> FixtureProvider {
    let mut provider = FixtureProvider::new(count, page, names.len());
    for (series, name) in provider.series.iter_mut().zip(names) {
        series
            .labels
            .iter_mut()
            .find(|(label, _)| label == b"__name__")
            .expect("metric name")
            .1 = name.to_vec();
    }
    provider
}

/// Compare with the pinned fixture and check the execution releases its account.
fn assert_binary_matches_reference(
    query: &CompiledQuery,
    provider: &FixtureProvider,
    request: QueryRequest,
    fixture: Option<&str>,
) -> QueryObservations {
    let (answer, observations, account) = collect_with_account(query, provider, request);
    reference::check(query, fixture, &answer, &observations);
    drop(answer);
    account.snapshot().assert_memory_released();
    observations
}

#[test]
fn vector_binary_arithmetic_comparisons_and_parent_composition() {
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = binary_provider(3, 17, &[b"left", b"right"]);
    provider.series[1].labels[1].1 = provider.series[0].labels[1].1.clone();

    let query = engine
        .compile(
            b"left + on(instance,job) right",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let (answer, observations) = collect(&query, &provider, range(1000, 3000, 1000));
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
    observations.assert_memory_released();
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
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        assert_binary_matches_reference(&query, &provider, range(1000, 3000, 1000), None);
    }
    for delayed in [false, true] {
        for expression in [
            "left == bool on(instance,job) right",
            "(left == bool on(instance,job) right) or on(job) right",
        ] {
            let query = engine
                .compile(
                    expression.as_bytes(),
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let (answer, observations) = collect(&query, &provider, range(1000, 3000, 1000));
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
            observations.assert_memory_released();
            assert_binary_matches_reference(&query, &provider, range(1000, 3000, 1000), None);
        }
    }
    provider.assert_closed();
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn binary_positions_follow_the_filtered_tick_on_both_sides() {
    let engine = Engine::default();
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
        let query = engine
            .compile(
                expr.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let (answer, observed) = collect(&query, &provider, range(1000, 2000, 1000));
        // Matrix order is by output labels. Instance 0 has 4+20, instance 1 has 3+10.
        assert_eq!(answer.series.len(), 2);
        assert_eq!(floats(&answer.series[0]), [(2000, 24f64.to_bits())]);
        assert_eq!(floats(&answer.series[1]), [(1000, 13f64.to_bits())]);
        observed.assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn vector_binary_set_matching_grouping_and_fill_forms() {
    let engine = Engine::default();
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
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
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
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, observations) =
            collect(&query, &left_many, QueryRequest::Instant { time_ms: 3000 });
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
        observations.assert_memory_released();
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
    let query = engine
        .compile(
            b"left * on(job) group_right right",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let (answer, observations) =
        collect(&query, &right_many, QueryRequest::Instant { time_ms: 3000 });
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
    observations.assert_memory_released();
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
        let query = engine
            .compile(expression.as_bytes(), options, &control)
            .unwrap();
        let (answer, observations) =
            collect(&query, &fills, QueryRequest::Instant { time_ms: 3000 });
        assert_eq!(answer.series.len(), 2, "{expression}");
        drop(answer);
        observations.assert_memory_released();
        assert_binary_matches_reference(
            &query,
            &fills,
            QueryRequest::Instant { time_ms: 3000 },
            None,
        );
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn vector_binary_native_histogram_arithmetic_and_diagnostics() {
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = binary_provider(3, 17, &[b"left", b"right"]);
    provider.series[1].labels[1].1 = provider.series[0].labels[1].1.clone();
    for series in &mut provider.series {
        series.source.sample = native_counter;
    }
    let query = engine
        .compile(
            b"left + on(instance,job) right",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 3000 });
    let OwnedValue::Histogram(value) = &answer.series[0].points[0].value else {
        panic!("expected native arithmetic")
    };
    assert_eq!(value.as_ref().count.to_bits(), 6f64.to_bits());
    assert_eq!(value.as_ref().sum.to_bits(), 12f64.to_bits());
    drop(answer);
    observations.assert_memory_released();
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
    let (answer, _observations, account) =
        collect_with_account(&query, &provider, QueryRequest::Instant { time_ms: 3000 });
    assert!(answer.series.is_empty());
    assert!(answer.annotations.iter().any(|note| {
        note.kind
            == AnnotationKind::IncompatibleBinaryTypes {
                left_histogram: true,
                operator: TokenKind::ADD,
                right_histogram: false,
            }
    }));
    drop(answer);
    account.snapshot().assert_memory_released();
    drop(account);
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn vector_binary_fixed_moving_clocks_and_generated_identity_growth() {
    let engine = Engine::default();
    let control = Control::default();
    for (expression, expected) in [
        ("left @ 1 + on(instance,job) right @ 2", [3f64, 3.0, 3.0]),
        ("left @ 1 + on(instance,job) right", [2.0, 3.0, 4.0]),
        ("left + on(instance,job) right @ 2", [3.0, 4.0, 5.0]),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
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
            let (answer, observations) = collect(&query, &provider, request);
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
            observations.assert_memory_released();
            let observations = assert_binary_matches_reference(&query, &provider, request, None);
            fetched.push(observations.statistics.samples.samples_read);
        }
        assert!(
            fetched.windows(2).all(|pair| pair[0] == pair[1]),
            "{fetched:?}"
        );
    }

    let query = engine
        .compile(
            b"sum by(job)(count_values by(job)(\"value\",left) * on(job) group_left right)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    for page in [1, 17, 1024] {
        let provider = binary_provider(3, page, &[b"left", b"right"]);
        let (answer, observations) = collect(&query, &provider, range(1000, 3000, 1000));
        assert_eq!(
            floats(&answer.series[0]),
            [
                (1000, 1f64.to_bits()),
                (2000, 2f64.to_bits()),
                (3000, 3f64.to_bits()),
            ]
        );
        drop(answer);
        observations.assert_memory_released();
        assert_binary_matches_reference(&query, &provider, range(1000, 3000, 1000), None);
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn vector_binary_duplicate_output_left_error_priority_and_cancellation() {
    let engine = Engine::default();
    let control = Control::default();
    let mut duplicates = binary_provider(3, 1, &[b"left", b"left", b"right"]);
    duplicates.series[1].labels[1].1 = duplicates.series[0].labels[1].1.clone();
    let query = engine
        .compile(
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
    assert_eq!((sink.commits, sink.aborts), (0, 1));
    duplicates.assert_closed();
    report.assert_retained_callback_error_memory();
    drop(query);

    let mut delayed = binary_provider(3, 1, &[b"left", b"other", b"right"]);
    delayed.series[1].labels[1].1 = delayed.series[0].labels[1].1.clone();
    let query = engine
        .compile(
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
    assert_eq!((sink.commits, sink.aborts), (0, 1));
    delayed.assert_closed();
    report.assert_retained_callback_error_memory();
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
        let query = engine
            .compile(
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
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
        report.assert_retained_callback_error_memory();
    }

    let mut provider = binary_provider(3, 1, &[b"left", b"right"]);
    provider.series[1].labels[1].1 = provider.series[0].labels[1].1.clone();
    let query = engine
        .compile(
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
    assert_eq!((sink.points, sink.commits, sink.aborts), (1, 0, 1));
    provider.assert_closed();
    report.assert_retained_callback_error_memory();
    let (answer, observations) = collect(&query, &provider, range(1000, 3000, 1000));
    assert_eq!(answer.series[0].points.len(), 3);
    drop(answer);
    observations.assert_memory_released();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn vector_binary_right_failure_preserves_the_combined_logical_prefix() {
    let engine = Engine::default();
    let control = Control::default();
    let query = engine
        .compile(
            b"sum by(job)(left) + on(job) sum by(job)(right)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = binary_provider(5, 1, &[b"left", b"right", b"right", b"right", b"right"]);
    provider.series[2].source.count = 2;
    provider.series[2].source.failure_message = Some(b"right middle failure");
    provider.series[2].source.fail_position = Some(2);
    let right_query = engine
        .compile(b"sum by(job)(right)", EngineOptions::default(), &control)
        .unwrap();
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
    assert_eq!(
        (right_sink.points, right_sink.commits, right_sink.aborts),
        (2, 0, 1)
    );
    right_report.assert_retained_callback_error_memory();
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
    assert_eq!((sink.points, sink.commits, sink.aborts), (2, 0, 1));
    provider.assert_closed();
    report.assert_retained_callback_error_memory();
    drop(report);
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[cfg(test)]
mod selection_tests {
    use super::*;
    use crate::testing::samples::Sample;
    use crate::testing::test_storage::{FixtureProvider, counter};
    use std::sync::atomic::Ordering;

    #[derive(Default)]
    struct Sink {
        points: Vec<(i64, u64)>,
        committed: bool,
        aborted: bool,
    }

    impl OutputSink for Sink {
        fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
            Ok(())
        }

        fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
            if let OutputChunk::Series { labels, points, .. } = chunk {
                assert!(labels.iter().all(|label| label.name != b"__name__"));
                for point in points {
                    let SampleValueRef::Float(value) = point.value else {
                        panic!("expected clock output");
                    };
                    self.points.push((point.time_ms, value.to_bits()));
                }
            }
            Ok(())
        }

        fn commit(&mut self, _: &QueryObservations) -> Result<(), AccountedVec<u8>> {
            self.committed = true;
            Ok(())
        }

        fn abort(&mut self) {
            self.aborted = true;
        }
    }

    #[test]
    fn label_preflight_releases_unchanged_label_bytes_before_sampling() {
        let control = Control::default();
        let engine = Engine::default();
        let query = engine
            .compile(
                br#"label_replace(label_join(counter_total, "row", "/", "job", "instance"), "copy", "$1", "row", "(.*)")"#,
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let members = 64;
        let widths = [1, 8192];
        let peaks = widths.map(|width| {
            let mut provider = FixtureProvider::new(0, 1, members);
            for row in &mut provider.series {
                row.labels.push((b"padding".to_vec(), vec![b'x'; width]));
            }
            let report = query.collect_reported(
                &provider,
                QueryRequest::Instant { time_ms: 1000 },
                &control,
            );
            assert!(report.result.unwrap().series.is_empty());
            provider.assert_closed();
            report.observations.memory[MemoryKind::Workspace as usize].peak
        });
        // Keeping every member's unchanged field would add at least this entire payload.
        let roster_growth = members * (widths[1] - widths[0]);
        assert!(
            peaks[1].saturating_sub(peaks[0]) < roster_growth as u64 / 2,
            "{peaks:?}"
        );
    }

    #[test]
    fn label_calls_preserve_selector_values_and_rewrite_each_fixed_or_moving_member() {
        let engine = Engine::default();
        let control = Control::default();
        for (selector, values) in [
            ("counter_total", [3.0_f64, 4.0, 5.0]),
            ("counter_total @ 2", [2.0_f64; 3]),
        ] {
            let expression = format!(
                r#"label_replace(label_join({selector}, "row", "/", "job", "instance"), "__name__", "$1", "row", "(.*)")"#
            );
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = FixtureProvider::new(8, 1, 2);
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 3000,
                    end_ms: 5000,
                    step_ms: 1000,
                },
                &control,
            );
            let answer = report.result.unwrap();
            assert_eq!(answer.series.len(), 2);
            for (ordinal, row) in answer.series.iter().enumerate() {
                let key = format!("worker/{ordinal}");
                for name in [b"__name__".as_slice(), b"row"] {
                    let label = row
                        .labels
                        .0
                        .iter()
                        .find(|label| &label.name[..] == name)
                        .unwrap();
                    assert_eq!(&label.value[..], key.as_bytes());
                }
                assert_eq!(row.points.len(), values.len());
                for (i, (point, expected)) in row.points.iter().zip(values).enumerate() {
                    assert_eq!(point.time_ms, 3000 + i as i64 * 1000);
                    assert!(
                        matches!(point.value, crate::model::result::OwnedValue::Float(v) if v.to_bits() == expected.to_bits())
                    );
                }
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
            drop((answer, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
    #[test]
    fn a_fixed_literal_map_preserves_filter_values_and_repeats_one_physical_result() {
        let engine = Engine::default();
        let control = Control::default();
        let request = QueryRequest::Range {
            start_ms: 7000,
            end_ms: 10000,
            step_ms: 1000,
        };
        for (expr, expected, keep_name) in [
            ("3 < counter_total @ 4", 4.0_f64, true),
            ("counter_total @ 4 < bool 3", 0.0, false),
            ("(-2) * last_over_time(counter_total[3s] @ 4)", -8.0, false),
        ] {
            let query = engine
                .compile(expr.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = FixtureProvider::new(8, 1, 2);
            let output = query
                .collect_reported(&provider, request, &control)
                .result
                .unwrap();
            assert_eq!(output.series.len(), 2);
            for series in &output.series {
                assert_eq!(
                    series
                        .labels
                        .0
                        .iter()
                        .any(|label| &label.name[..] == b"__name__"),
                    keep_name
                );
                assert_eq!(series.points.len(), 4);
                for (i, p) in series.points.iter().enumerate() {
                    assert_eq!(p.time_ms, 7000 + i as i64 * 1000);
                    assert!(
                        matches!(p.value, crate::model::result::OwnedValue::Float(v) if v.to_bits() == expected.to_bits())
                    );
                }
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

    #[test]
    fn a_fixed_value_map_reads_each_member_once_and_uses_the_request_output_clock() {
        let control = Control::default();
        let query = Engine::default()
            .compile(
                b"abs(counter_total @ 2 offset 500ms)",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let request = QueryRequest::Range {
            start_ms: 6000,
            end_ms: 8399,
            step_ms: 750,
        };
        let provider = FixtureProvider::new(8, 1, 2);
        let mut sink = Sink::default();
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        report.result.unwrap();
        assert!(sink.committed);
        let row = [6000, 6750, 7500, 8250].map(|t| (t, 1.0_f64.to_bits()));
        assert_eq!(sink.points, row.repeat(2));
        let samples = report.observations.statistics.samples;
        assert_eq!(
            (samples.samples_read, samples.total_queryable_samples),
            (2, 8)
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            2
        );
        provider.assert_closed();
        report.observations.assert_memory_released();
    }

    #[test]
    fn a_fixed_direct_clock_uses_the_raw_lookup_and_counts_one_read() {
        let control = Control::default();
        for (expression, expected) in [
            ("timestamp(counter_total @ 4 offset -1s)", 4.0_f64),
            ("abs(start_timestamp(counter_total @ 4 offset -1s))", 1.5),
        ] {
            let query = Engine::default()
                .compile(
                    expression.as_bytes(),
                    EngineOptions {
                        parser: ParserOptions {
                            experimental_functions: true,
                            ..ParserOptions::default()
                        },
                        lookback_ms: 2000,
                        start_timestamps: true,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(8, 2, 1);
            provider.series[0].source.sample = |index| Sample {
                start_time_ms: 1500,
                ..counter(index)
            };
            let mut sink = Sink::default();
            let report = query.execute_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 8200,
                    end_ms: 11350,
                    step_ms: 1000,
                },
                &control,
                &mut sink,
            );
            report.result.unwrap();
            assert!(sink.committed);
            assert_eq!(
                sink.points,
                [8200, 9200, 10200, 11200].map(|t| (t, expected.to_bits()))
            );
            let samples = report.observations.statistics.samples;
            assert_eq!(
                (samples.samples_read, samples.total_queryable_samples),
                (1, 4)
            );
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1
            );
            provider.assert_closed();
            report.observations.assert_memory_released();
        }
    }

    #[test]
    fn request_clock_maps_evaluate_after_the_fixed_child() {
        let control = Control::default();
        let ticks = [59_000, 90_000, 121_000];
        for (expression, histogram, expected, delivered_reads, logical_units) in [
            (
                "minute(timestamp(abs(counter_total @ 8)))",
                false,
                Some([0.0, 1.0, 2.0]),
                8,
                3,
            ),
            ("timestamp(abs(counter_total @ 8))", true, None, 88, 33),
            ("minute(counter_total @ 8)", true, None, 88, 33),
            (
                "timestamp(timestamp(counter_total @ 8))",
                true,
                Some([59.0, 90.0, 121.0]),
                8,
                3,
            ),
        ] {
            let query = Engine::default()
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(10, 4, 1);
            if histogram {
                provider.series[0].source.sample = |i| Sample {
                    value: crate::testing::samples::SampleValue::FloatHistogram(Default::default()),
                    ..counter(i)
                };
            }
            let mut sink = Sink::default();
            let report = query.execute_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: ticks[0],
                    end_ms: ticks[2],
                    step_ms: 31_000,
                },
                &control,
                &mut sink,
            );
            report.result.unwrap();
            assert!(sink.committed);
            let want: Vec<_> = expected
                .into_iter()
                .flat_map(|row: [f64; 3]| ticks.into_iter().zip(row.map(f64::to_bits)))
                .collect();
            assert_eq!(sink.points, want, "{expression}");
            let samples = report.observations.statistics.samples;
            assert_eq!(samples.samples_read, delivered_reads);
            assert_eq!(samples.total_queryable_samples, logical_units);
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1
            );
            provider.assert_closed();
            report.observations.assert_memory_released();
        }
    }

    #[test]
    fn fixed_clock_faults_follow_the_lookup_and_the_original_storage_bounds() {
        let control = Control::default();
        // The single page stays pinned, so the read past 3s that the lookup at 4s offset 1s makes finds the end
        // of the data without a page acquisition: its fault is the terminal one. The exact hit at 3 makes no
        // terminal read, so the same fault leaves it untouched.
        for (reference, fail_page, fail_terminal, succeeds) in [
            ("3", 1, true, true),
            ("4 offset 1s", 1, true, false),
            ("4 offset -8s", 0, false, false),
        ] {
            let query = Engine::default()
                .compile(
                    format!("timestamp(counter_total @ {reference})").as_bytes(),
                    EngineOptions {
                        lookback_ms: 3000,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(16, 16, 1);
            provider.series[0].source.fail_page = Some(fail_page);
            provider.series[0].source.fail_terminal = fail_terminal;
            let mut sink = Sink::default();
            let report = query.execute_reported(
                &provider,
                QueryRequest::Instant { time_ms: 15_000 },
                &control,
                &mut sink,
            );
            if succeeds {
                report.result.unwrap();
                assert_eq!(sink.points, [(15_000, 3.0_f64.to_bits())]);
                report.observations.assert_memory_released();
            } else {
                assert!(matches!(
                    report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Provider(_)
                    )))
                ));
                assert!(sink.aborted && sink.points.is_empty());
                report.assert_retained_callback_error_memory();
            }
            provider.assert_closed();
        }
    }

    #[test]
    fn a_fixed_request_boundary_uses_the_requested_time_even_between_output_ticks() {
        fn sample(i: usize) -> Sample {
            Sample {
                time_ms: [1000, 2000, 3000, 4000, 4250][i],
                ..counter(i)
            }
        }
        let control = Control::default();
        let engine = Engine::default();
        let request = QueryRequest::Range {
            start_ms: 1000,
            end_ms: 4250,
            step_ms: 1000,
        };
        for (reference, expected) in [
            ("start()", 1.0_f64),
            ("end()", 5.0),
            ("end() offset 250ms", 4.0),
        ] {
            let query = engine
                .compile(
                    format!("abs(counter_total @ {reference})").as_bytes(),
                    EngineOptions::default(),
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(5, 1, 1);
            provider.series[0].source.sample = sample;
            let mut sink = Sink::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            report.result.unwrap();
            assert_eq!(
                sink.points,
                [1000, 2000, 3000, 4000].map(|t| (t, expected.to_bits()))
            );
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                4
            );
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1
            );
            provider.assert_closed();
            report.observations.assert_memory_released();
        }
    }

    #[test]
    fn a_fixed_histogram_has_the_same_retained_cost_for_four_and_four_hundred_ticks() {
        use crate::histogram::{FloatHistogram, Span};
        use crate::testing::samples::SampleValue;
        fn histogram(i: usize) -> Sample {
            Sample {
                value: SampleValue::FloatHistogram(FloatHistogram {
                    schema: 0,
                    count: 6.0,
                    sum: 9.0,
                    positive_spans: Some(
                        vec![Span {
                            offset: 0,
                            length: 3,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![1.0, 2.0, 3.0].into()),
                    ..Default::default()
                }),
                ..counter(i)
            }
        }
        struct HistogramSink {
            first: i64,
            points: i64,
        }
        impl OutputSink for HistogramSink {
            fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
                Ok(())
            }
            fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
                if let OutputChunk::Series { labels, points, .. } = chunk {
                    assert!(labels.iter().any(|label| label.name == b"__name__"));
                    for point in points {
                        assert_eq!(point.time_ms, self.first + self.points * 1000);
                        let SampleValueRef::FloatHistogram(h) = point.value else {
                            panic!("expected histogram")
                        };
                        assert_eq!(h.positive_buckets, Some(&[1.0, 2.0, 3.0][..]));
                        self.points += 1;
                    }
                }
                Ok(())
            }
            fn commit(&mut self, _: &QueryObservations) -> Result<(), AccountedVec<u8>> {
                Ok(())
            }
            fn abort(&mut self) {
                panic!("fixed histogram aborted")
            }
        }
        let control = Control::default();
        let query = Engine::default()
            .compile(b"counter_total @ 1", EngineOptions::default(), &control)
            .unwrap();
        let peaks = [4, 400].map(|ticks| {
            let mut provider = FixtureProvider::new(1, 1, 1);
            provider.series[0].source.sample = histogram;
            // The chosen sample is exact. A fault on the following page must remain unreachable.
            provider.series[0].source.fail_page = Some(1);
            let mut sink = HistogramSink {
                first: 9000,
                points: 0,
            };
            let request = QueryRequest::Range {
                start_ms: 9000,
                end_ms: 9000 + (ticks - 1) * 1000,
                step_ms: 1000,
            };
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            report.result.unwrap();
            assert_eq!(sink.points, ticks);
            let samples = report.observations.statistics.samples;
            // One three-bucket histogram weighs 13 units. The sink borrows it and retains no points.
            assert_eq!(samples.peak_samples, 13);
            assert_eq!(samples.samples_read, 13);
            assert_eq!(samples.total_queryable_samples, 13 * ticks as u64);
            assert_eq!(report.observations.samples_fetched, 1);
            provider.assert_closed();
            report.observations.assert_memory_released();
            (
                samples.peak_samples,
                report.observations.memory[MemoryKind::Workspace as usize].peak,
            )
        });
        assert_eq!(peaks[0], peaks[1]);

        // The same disk point is exact at 1s, within lookback at 2s and expired at 3s.
        let moving = Engine::default()
            .compile(
                b"counter_total",
                EngineOptions {
                    lookback_ms: 1500,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.sample = histogram;
        let mut sink = HistogramSink {
            first: 1000,
            points: 0,
        };
        let report =
            moving.execute_reported(&provider, range(1000, 3000, 1000), &control, &mut sink);
        report.result.unwrap();
        assert_eq!(sink.points, 2);
        let samples = report.observations.statistics.samples;
        assert_eq!(
            (
                samples.samples_read,
                samples.total_queryable_samples,
                samples.peak_samples
            ),
            (13, 26, 13)
        );
        provider.assert_closed();
        report.observations.assert_memory_released();
    }

    #[test]
    fn nested_maps_keep_distinct_rows_with_the_same_intermediate_hash() {
        let control = Control::default();
        let engine = Engine::default();
        let expression = b"abs(histogram_count({__name__=~\"a|b\"}))";
        let request = QueryRequest::Instant { time_ms: 1000 };

        // These different sets hash alike after dropping the name. Dropping the unit separates them.
        let units: [&[u8]; 2] = [
            b"Aaaaa\0\0\0\0\0\0\0\0pad!",
            b"Bbbbb\x1d\x3d\x12\x15\x19\x40\x4c\x18\xf5ad!",
        ];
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
            let mut provider = FixtureProvider::new(1, 1, 2);
            for (i, row) in provider.series.iter_mut().enumerate() {
                let name = [b"a", b"b"][i];
                row.labels = vec![
                    (b"__name__".to_vec(), name.to_vec()),
                    (b"__unit__".to_vec(), units[i].to_vec()),
                    (b"z".to_vec(), name.to_vec()),
                ];
                row.source.sample = |index| Sample {
                    value: crate::testing::samples::SampleValue::FloatHistogram(
                        crate::histogram::FloatHistogram {
                            schema: 0,
                            count: 2.0,
                            sum: 3.0,
                            ..Default::default()
                        },
                    ),
                    ..counter(index)
                };
            }
            let mut sink = Sink::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            // The hash indexes candidates. Distinct projected label bytes keep separate identities.
            report.result.unwrap();
            assert_eq!(sink.points, [(1000, 2.0_f64.to_bits()); 2]);
            provider.assert_closed();
            report.observations.assert_memory_released();
        }
    }

    #[test]
    fn a_single_map_only_checks_productive_label_hashes_at_their_owner() {
        let control = Control::default();
        let engine = Engine::default();
        let [first, second] = crate::testing::test_storage::FULL_LABEL_HASH_COLLISION_VALUES;
        let requests = [
            QueryRequest::Instant { time_ms: 1000 },
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 1000,
                step_ms: 1000,
            },
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 1001,
                step_ms: 1000,
            },
        ];
        for delayed in [false, true] {
            let query = engine
                .compile(
                    b"abs({__name__=~\"a|b\"})",
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..Default::default()
                    },
                    &control,
                )
                .unwrap();
            for request in requests {
                for identical_input in [false, true] {
                    let mut provider = FixtureProvider::new(1, 1, 2);
                    for (i, row) in provider.series.iter_mut().enumerate() {
                        let (name, label) = if i == 0 || identical_input {
                            (b"a", first)
                        } else {
                            (b"b", second)
                        };
                        row.labels = vec![
                            (b"__name__".to_vec(), name.to_vec()),
                            (b"a".to_vec(), label.to_vec()),
                        ];
                    }
                    let mut sink = Sink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    if identical_input {
                        assert!(matches!(
                            report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                                "vector cannot contain metrics with the same labelset"
                            )))
                        ));
                        let uncollapsed = matches!(request, QueryRequest::Range { start_ms, end_ms, .. } if start_ms != end_ms);
                        assert_eq!(sink.points.len(), usize::from(delayed && !uncollapsed));
                        assert!(sink.aborted && !sink.committed);
                    } else {
                        // Equal hashes do not make distinct projected label sets duplicates.
                        report.result.unwrap();
                        assert_eq!(sink.points.len(), 2);
                        assert!(sink.committed && !sink.aborted);
                    }

                    // The second label hash still collides when its sample is stale.
                    provider.series[1].source.sample = |i| Sample {
                        value: crate::testing::samples::SampleValue::Float(f64::from_bits(
                            crate::model::value::STALE_NAN_BITS,
                        )),
                        ..counter(i)
                    };
                    let mut sink = Sink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    report.result.unwrap();
                    assert_eq!(sink.points, [(1000, 1.0_f64.to_bits())]);
                    assert!(sink.committed && !sink.aborted);
                    provider.assert_closed();
                }
            }
        }
    }

    #[test]
    fn a_late_provider_failure_precedes_a_productive_map_collision() {
        let control = Control::default();
        for delayed in [false, true] {
            let query = Engine::default()
                .compile(
                    b"timestamp(counter_total)",
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..Default::default()
                    },
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(1, 1, 3);
            provider.series[1].labels = provider.series[0].labels.clone();
            provider.series[2].source.fail_page = Some(0);
            let mut sink = Sink::default();
            let report = query.execute_reported(
                &provider,
                QueryRequest::Instant { time_ms: 1000 },
                &control,
                &mut sink,
            );
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Provider(_)
                )))
            ));
            assert!(sink.aborted && sink.points.is_empty());
            provider.assert_closed();
            report.assert_retained_callback_error_memory();
        }
    }

    #[test]
    fn a_late_selector_error_aborts_emitted_clock_values_after_releasing_the_cursor() {
        let control = Control::default();
        let engine = Engine::default();
        for (expression, first_value, delivered_reads) in [
            ("timestamp(counter_total)", 1.0_f64, 1),
            ("timestamp(abs(counter_total))", 1.5_f64, 2),
        ] {
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let request = QueryRequest::Range {
                start_ms: 1500,
                end_ms: 4500,
                step_ms: 1000,
            };
            let mut provider = FixtureProvider::new(4, 1, 1);
            provider.series[0].source.fail_page = Some(2);
            let mut sink = Sink::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Provider(_)
                )))
            ));
            assert_eq!(sink.points, [(1500, first_value.to_bits())], "{expression}");
            assert!(!sink.committed);
            assert!(sink.aborted);
            assert_eq!(report.observations.output_samples, 1);
            assert_eq!(
                report.observations.statistics.samples.samples_read,
                delivered_reads
            );
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1
            );
            provider.assert_closed();
            report.assert_retained_callback_error_memory();
        }
    }

    #[test]
    fn direct_clocks_reach_earlier_member_faults_before_reading_later_ticks() {
        let control = Control::default();
        let query = Engine::default()
            .compile(
                b"timestamp(counter_total)",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let request = QueryRequest::Range {
            start_ms: 1000,
            end_ms: 4000,
            step_ms: 1000,
        };
        let mut provider = FixtureProvider::new(4, 1, 2);
        for (row, fail_page) in provider.series.iter_mut().zip([3, 0]) {
            row.source.counters = Default::default();
            row.source.fail_page = Some(fail_page);
        }
        let mut sink = Sink::default();
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        assert!(matches!(
            report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Provider(_)
            )))
        ));
        assert_eq!(sink.points, [(1000, 1.0f64.to_bits())]);
        assert!(!sink.committed);
        assert!(sink.aborted);
        assert_eq!(report.observations.samples_fetched, 1);
        for row in &provider.series {
            assert_eq!(row.source.counters.next_calls.load(Ordering::Relaxed), 1);
        }
        provider.assert_closed();
        report.assert_retained_callback_error_memory();
    }

    #[test]
    fn direct_clocks_reuse_sparse_predecessors_and_stop_after_the_final_hit() {
        fn sparse(index: usize) -> Sample {
            Sample {
                time_ms: [1000, 4000, 5000][index],
                ..counter(index)
            }
        }
        let control = Control::default();
        let query = Engine::default()
            .compile(
                b"timestamp(counter_total)",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let request = QueryRequest::Range {
            start_ms: 1000,
            end_ms: 4000,
            step_ms: 1000,
        };
        let mut provider = FixtureProvider::new(3, 1, 2);
        for row in &mut provider.series {
            row.source.sample = sparse;
            row.source.fail_page = Some(3);
        }
        let mut sink = Sink::default();
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        report.result.unwrap();
        assert!(sink.committed);
        assert!(!sink.aborted);
        let first = 1.0f64.to_bits();
        let last = 4.0f64.to_bits();
        assert_eq!(
            sink.points,
            [
                (1000, first),
                (1000, first),
                (2000, first),
                (2000, first),
                (3000, first),
                (3000, first),
                (4000, last),
                (4000, last),
            ]
        );
        let samples = report.observations.statistics.samples;
        assert_eq!(samples.samples_read, 4);
        assert_eq!(samples.total_queryable_samples, 8);
        // Page reborrow retains the lookahead for its own tick instead of fetching it twice.
        assert_eq!(report.observations.samples_fetched, 4);
        provider.assert_closed();
        report.observations.assert_memory_released();
    }

    #[test]
    fn a_final_typed_hit_does_not_poll_the_provider_after_its_endpoint() {
        let control = Control::default();
        let engine = Engine::default();
        let request = QueryRequest::Range {
            start_ms: 1000,
            end_ms: 4000,
            step_ms: 1000,
        };
        for expression in [
            "counter_total",
            "abs(counter_total)",
            "timestamp(abs(counter_total))",
        ] {
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(4, 1, 1);
            provider.series[0].source.fail_page = Some(4);
            let report = query.collect_reported(&provider, request, &control);
            let result = report.result.unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(result.series[0].points.len(), 4);
            assert_eq!(report.observations.samples_fetched, 4);
            provider.assert_closed();
        }
    }

    #[test]
    fn a_sparse_value_selector_delivers_each_forward_point_once_without_seeking() {
        fn sample(i: usize) -> Sample {
            Sample {
                time_ms: [1000, 2000, 4000, 5000][i],
                ..counter(i)
            }
        }
        let control = Control::default();
        let query = Engine::default()
            .compile(
                b"abs(counter_total)",
                EngineOptions {
                    lookback_ms: 500,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let mut delivered = Vec::new();
        for page_size in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page_size, 1);
            provider.series[0].source.sample = sample;
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 5000,
                    step_ms: 4000,
                },
                &control,
            );
            let result = report.result.unwrap();
            let points = &result.series[0].points;
            assert_eq!(
                points.iter().map(|p| p.time_ms).collect::<Vec<_>>(),
                [1000, 5000]
            );
            delivered.push(report.observations.samples_fetched);
            provider.assert_closed();
        }
        // Delivered counts must not depend on the provider page size.
        assert!(
            delivered.windows(2).all(|pair| pair[0] == pair[1]),
            "{delivered:?}"
        );
    }

    #[test]
    fn histogram_map_errors_follow_the_completed_input_and_the_evaluation_clock() {
        use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};
        use crate::testing::samples::SampleValue;
        fn histogram<const BAD_AT: usize, const INDEX: i32>(i: usize) -> Sample {
            Sample {
                time_ms: (i as i64 + 1) * 1000,
                start_time_ms: 0,
                value: SampleValue::FloatHistogram(FloatHistogram {
                    schema: CUSTOM_BUCKETS_SCHEMA,
                    count: 1.0,
                    sum: 1.0,
                    positive_spans: Some(
                        vec![Span {
                            offset: if i == BAD_AT { INDEX } else { 0 },
                            length: 1,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![1.0].into()),
                    custom_values: Some(vec![1.0].into()),
                    ..Default::default()
                }),
            }
        }
        let control = Control::default();
        for expression in [
            "histogram_stdvar(counter_total)",
            "abs(histogram_stddev(counter_total))",
        ] {
            let query = Engine::default()
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            for failed_member in [None, Some(0), Some(1)] {
                let mut provider = FixtureProvider::new(3, 1, 2);
                // The first roster member fails arithmetic at 2s, the other at 1s.
                provider.series[0].source.sample = histogram::<1, 3>;
                provider.series[1].source.sample = histogram::<0, 2>;
                if let Some(i) = failed_member {
                    provider.series[i].source.fail_page = Some(2);
                }
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                    &control,
                );
                match (&report.result, failed_member) {
                    (
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(
                            StorageError::Provider(message),
                        ))),
                        Some(_),
                    ) => assert_eq!(&**message, b"injected page failure"),
                    (Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))), None) => {
                        assert_eq!(
                            &**message,
                            b"index 2 out of bounds for custom bounds of length 1"
                        )
                    }
                    other => panic!("unexpected histogram error priority: {other:?}"),
                }
                provider.assert_closed();
            }
        }
    }
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregate_parameter_windows_keep_their_first_matrix_and_move_their_range() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    // Go never preprocesses a parameter: the matrix is read at the first tick, and the
    // extrapolated range ends at each tick minus the offset that @ fixed at the first tick.
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    for (parameter, request, expected, info, statistics) in [
        (
            "rate(p[2s] @ 3)",
            range(3000, 5000, 1000),
            &[
                (3000, 0x3ff0_0000_0000_0000),
                (4000, 0x3ff0_0000_0000_0000),
                (5000, 0x3fd0_0000_0000_0000),
            ][..],
            true,
            (12, 10),
        ),
        (
            "rate(p[2s] @ 3)",
            QueryRequest::Instant { time_ms: 4000 },
            &[(4000, 0x3ff0_0000_0000_0000)][..],
            true,
            (4, 10),
        ),
        (
            "delta(p[2s] @ 2)",
            range(3000, 5000, 1000),
            &[
                (3000, 0x4010_0000_0000_0000),
                (4000, 0x4010_0000_0000_0000),
                (5000, 0x3ff0_0000_0000_0000),
            ][..],
            false,
            (12, 10),
        ),
        (
            "sum_over_time(p[2s] @ 3)",
            range(3000, 5000, 1000),
            &[
                (3000, 0x401c_0000_0000_0000),
                (4000, 0x401c_0000_0000_0000),
                (5000, 0x401c_0000_0000_0000),
            ][..],
            false,
            (12, 10),
        ),
    ] {
        let source = format!("quantile(scalar({parameter}) / 10, {body})");
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 3);
        provider.series[2].labels[0].1 = b"p".to_vec();
        provider.series[2].source.sample = p_sample;
        let (answer, work, account) = collect_with_account(&query, &provider, request);
        assert_eq!(answer.series.len(), 1, "{source}");
        assert_eq!(floats(&answer.series[0]), expected, "{source}");
        let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
        let expected_notes = if info {
            vec![AnnotationKind::PossibleNonCounter]
        } else {
            vec![]
        };
        assert_eq!(notes, expected_notes, "{source}");
        // Each tick counts the two window samples and one sample per body selector. Each read
        // counts once: the two window samples and the four samples of each body series.
        let samples = work.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            statistics,
            "{source}"
        );
        // The series share their counters: one cursor per body series, and one window reader
        // that later ticks replay.
        assert_eq!(
            provider.series[2]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            3,
            "{source}"
        );
        // The info note is result memory until the answer is dropped.
        drop(answer);
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregate_parameter_subqueries_fixed_with_at_keep_their_matrix_on_every_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    // Go reads the subquery's matrix at the first tick and calls the function on every tick;
    // a rate measures its range from each tick over the same points.
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    for (parameter, expected, info, statistics) in [
        (
            "scalar(sum_over_time(p[2s:500ms] @ 3)) / 100",
            [0x3ff1_9999_9999_999a; 3],
            false,
            (18, 11),
        ),
        (
            "scalar(rate(p[2s:500ms] @ 3)) / 10",
            [
                0x4000_0000_0000_0000,
                0x3ff4_0000_0000_0000,
                0x3fd0_0000_0000_0000,
            ],
            true,
            (18, 11),
        ),
        (
            "scalar(delta(p[2s:1s] @ 3)) / 10",
            [
                0x4000_0000_0000_0000,
                0x4000_0000_0000_0000,
                0x3fe0_0000_0000_0000,
            ],
            false,
            (12, 11),
        ),
    ] {
        let source = format!("quantile({parameter}, {body})");
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            provider.series[2].source.counters = Default::default();
            let (answer, work, account) =
                collect_with_account(&query, &provider, range(3000, 5000, 1000));
            // The inner subquery runs once: one read of p.
            assert_eq!(
                provider.series[2]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1,
                "{source}"
            );
            assert_eq!(answer.series.len(), 1, "{source}");
            assert_eq!(
                floats(&answer.series[0]),
                [3000, 4000, 5000]
                    .into_iter()
                    .zip(expected)
                    .collect::<Vec<_>>(),
                "{source}"
            );
            let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
            let expected_notes = if info {
                vec![AnnotationKind::PossibleNonCounter]
            } else {
                vec![]
            };
            assert_eq!(notes, expected_notes, "{source}");
            let samples = work.statistics.samples;
            assert_eq!(
                (samples.total_queryable_samples, samples.samples_read),
                statistics,
                "{source}"
            );
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    // The kept matrix does not delay a cancellation: it lands on a later tick.
    fn p_long(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float((index * index) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let request = range(3000, 202_000, 1000);
    for source in [
        format!("quantile(scalar(rate(p[2s:500ms] @ 3)) / 10, {body})"),
        format!("quantile(scalar(sum_over_time(p[2s:500ms] @ 3)) / 100, {body})"),
    ] {
        for page in [1, 17, 1024] {
            let engine = Engine::default();
            let query = engine
                .compile(
                    source.as_bytes(),
                    EngineOptions::default(),
                    &Control::default(),
                )
                .unwrap();
            let mut provider = FixtureProvider::new(400, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_long;
            // The kept matrix is one subquery window: the accounted peak does not grow with
            // the number of request ticks.
            let peak = |request| {
                let (answer, work) = collect(&query, &provider, request);
                assert!(!answer.series.is_empty(), "{source}");
                work.memory[MemoryKind::Workspace as usize].peak
            };
            assert_eq!(
                peak(range(3000, 5000, 1000)),
                peak(request),
                "{source}, page {page}"
            );
            let complete = query.collect_reported(&provider, request, &Control::default());
            assert!(complete.result.is_ok(), "{source}");
            let work = complete.observations.work;
            let samples = complete
                .observations
                .statistics
                .samples
                .total_queryable_samples;
            drop(complete);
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
            // A provider failure on a later tick, while the matrix is kept, releases it too.
            if page < 400 {
                provider.series[0].source.fail_position = Some(400 / page / 2);
                let account = engine.accounting.query();
                let report = query.collect_reported_in(&provider, request, &control, &account);
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(
                        EvaluationError::Storage(StorageError::Provider(message))
                    )) if message.as_ref() == b"injected page failure"),
                    "{source}, page {page}"
                );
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
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregated_anchored_and_smoothed_rates_use_their_extended_windows() {
    fn uneven(index: usize) -> Sample {
        let (time_ms, value) = [(500, 1.0), (1500, 2.0), (2500, 4.0), (3500, 5.0)][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    for (source, request, expected, statistics) in [
        (
            "sum(rate(counter_total[2s] anchored))",
            range(3000, 5000, 1000),
            &[
                (3000, 0x4008_0000_0000_0000),
                (4000, 0x4008_0000_0000_0000),
                (5000, 0x3ff0_0000_0000_0000),
            ][..],
            (22, 8),
        ),
        // The plain extrapolated rate sums to 2 here.
        (
            "sum(rate(counter_total[2s] anchored))",
            QueryRequest::Instant { time_ms: 4000 },
            &[(4000, 0x4008_0000_0000_0000)][..],
            (8, 8),
        ),
        (
            "sum(increase(counter_total[2s] smoothed))",
            range(3000, 5000, 1000),
            &[
                (3000, 0x4018_0000_0000_0000),
                (4000, 0x4010_0000_0000_0000),
                (5000, 0x3ff0_0000_0000_0000),
            ][..],
            (24, 8),
        ),
        (
            "sum(increase(counter_total[2s] smoothed))",
            QueryRequest::Instant { time_ms: 4000 },
            &[(4000, 0x4010_0000_0000_0000)][..],
            (8, 8),
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), options, &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        for series in &mut provider.series {
            series.source.sample = uneven;
        }
        let (answer, work) = collect(&query, &provider, request);
        assert!(answer.annotations.is_empty(), "{source}");
        assert_eq!(answer.series.len(), 1, "{source}");
        assert_eq!(floats(&answer.series[0]), expected, "{source}");
        // The same figures as the rate without the aggregation: each sample is read once.
        let samples = work.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            statistics,
            "{source}"
        );
        // One cursor for each of the two series, which share their counters.
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            2,
            "{source}"
        );
        drop(answer);
        work.assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregated_extended_windows_fixed_with_at_keep_their_extension() {
    fn uneven(index: usize) -> Sample {
        let (time_ms, value) = [(500, 1.0), (1500, 2.0), (2500, 4.0), (3500, 5.0)][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    // Without the modifier the same windows give 4, 8 and 1.
    for (source, value, statistics) in [
        (
            "sum(rate(counter_total[2s] anchored @ 3))",
            0x4008_0000_0000_0000,
            [(18, 6), (6, 6)],
        ),
        (
            "sum(increase(counter_total[2s] smoothed @ 3))",
            0x4018_0000_0000_0000,
            [(24, 8), (8, 8)],
        ),
        (
            "max(changes(counter_total[2s] anchored @ 3))",
            0x4000_0000_0000_0000,
            [(18, 6), (6, 6)],
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), options, &control)
            .unwrap();
        for (request, expected, statistics) in [
            (
                range(3000, 5000, 1000),
                &[(3000, value), (4000, value), (5000, value)][..],
                statistics[0],
            ),
            (
                QueryRequest::Instant { time_ms: 4000 },
                &[(4000, value)][..],
                statistics[1],
            ),
        ] {
            for page in [1, 17, 1024] {
                let mut provider = FixtureProvider::new(4, page, 2);
                for series in &mut provider.series {
                    series.source.sample = uneven;
                }
                let (answer, work) = collect(&query, &provider, request);
                assert!(answer.annotations.is_empty(), "{source}");
                assert_eq!(answer.series.len(), 1, "{source}");
                assert_eq!(floats(&answer.series[0]), expected, "{source}");
                let samples = work.statistics.samples;
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    statistics,
                    "{source}"
                );
                // One read of each series at the fixed time.
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    2,
                    "{source}"
                );
                drop(answer);
                work.assert_memory_released();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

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

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregations_of_windows_fixed_with_at_but_not_wrapped_call_their_function_on_every_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    // Go wraps neither an aggregation parameter nor an @-unsafe call such as predict_linear: it
    // reads the matrix at the first tick and calls the function on every tick, so a rate
    // measures its range, and predict_linear predicts, from each tick.
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    let rate = format!("quantile(scalar(sum(rate(p[2s] @ 3))) / 10, {body})");
    let predict = "sum(predict_linear(p[2s] @ 3, 1))".to_string();
    let info = &[AnnotationKind::PossibleNonCounter][..];
    for (source, request, expected, notes, statistics) in [
        (
            rate.clone(),
            range(3000, 5000, 1000),
            &[
                (3000, 0x3ff0_0000_0000_0000),
                (4000, 0x3ff0_0000_0000_0000),
                (5000, 0x3fd0_0000_0000_0000),
            ][..],
            info,
            (12, 10),
        ),
        // Ticks before the @ time call the function too.
        (
            rate.clone(),
            range(1000, 3000, 1000),
            &[
                (1000, 0x3ff0_0000_0000_0000),
                (2000, 0x3ff0_0000_0000_0000),
                (3000, 0x3fd0_0000_0000_0000),
            ][..],
            info,
            (12, 8),
        ),
        (
            rate.clone(),
            QueryRequest::Instant { time_ms: 4000 },
            &[(4000, 0x3ff0_0000_0000_0000)][..],
            info,
            (4, 10),
        ),
        (
            format!("quantile(scalar(max(sum_over_time(p[2s] @ 3))) / 100, {body})"),
            range(3000, 5000, 1000),
            &[
                (3000, 0x3fe6_6666_6666_6667),
                (4000, 0x3fe6_6666_6666_6667),
                (5000, 0x3fe6_6666_6666_6667),
            ][..],
            &[][..],
            (12, 10),
        ),
        // The anchored range leaves the matrix at the last tick: no sample, a NaN quantile.
        (
            format!("quantile(scalar(sum(rate(p[2s] anchored @ 3))) / 10, {body})"),
            range(3000, 5000, 1000),
            &[
                (3000, 0x3ff8_0000_0000_0000),
                (4000, 0x3fe0_0000_0000_0000),
                (5000, 0x7ff8_0000_0000_0001),
            ][..],
            &[
                AnnotationKind::PossibleNonCounter,
                AnnotationKind::InvalidQuantile,
            ][..],
            (15, 11),
        ),
        (
            predict.clone(),
            range(3000, 5000, 1000),
            &[
                (3000, 0x4014_0000_0000_0000),
                (4000, 0x4018_0000_0000_0000),
                (5000, 0x401c_0000_0000_0000),
            ][..],
            &[][..],
            (6, 2),
        ),
        (
            predict.clone(),
            range(1000, 3000, 1000),
            &[
                (1000, 0x4008_0000_0000_0000),
                (2000, 0x4010_0000_0000_0000),
                (3000, 0x4014_0000_0000_0000),
            ][..],
            &[][..],
            (6, 2),
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), options, &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            let (answer, work, account) = collect_with_account(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{source}");
            assert_eq!(floats(&answer.series[0]), expected, "{source}");
            let kinds: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
            assert_eq!(kinds.len(), notes.len(), "{source}");
            assert!(notes.iter().all(|kind| kinds.contains(kind)), "{source}");
            let samples = work.statistics.samples;
            assert_eq!(
                (samples.total_queryable_samples, samples.samples_read),
                statistics,
                "{source}"
            );
            // The series share their counters: one cursor per body series, and one window
            // reader, read once and replayed from memory on later ticks.
            let counters = &provider.series[2].source.counters;
            assert_eq!(
                counters.opened.load(Ordering::Relaxed),
                if source.starts_with("sum") { 1 } else { 3 },
                "{source}"
            );
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    // A provider failure on the second member's read, after the first member's first tick. The
    // first member is drained through the last tick before the error wins: its 2 samples on
    // each of the 3 ticks are the failure's units. They already count every tick, so they are
    // not multiplied by the tick count as the one value of a step-invariant window is.
    let query = engine
        .compile(
            b"quantile(scalar(sum(rate(counter_total[2s] @ 3))) / 10, p)",
            options,
            &control,
        )
        .unwrap();
    for page in [1, 17] {
        let mut provider = FixtureProvider::new(4, page, 3);
        provider.series[2].labels[0].1 = b"p".to_vec();
        provider.series[2].source.sample = p_sample;
        // The page that holds the window's sample at 3 s.
        provider.series[1].source.fail_position = Some(2 / page);
        let account = engine.accounting.query();
        let report =
            query.collect_reported_in(&provider, range(3000, 5000, 1000), &control, &account);
        assert!(
            matches!(&report.result, Err(ExecutionError::Evaluation(
                EvaluationError::Storage(StorageError::Provider(message))
            )) if message.as_ref() == b"injected page failure"),
            "page {page}"
        );
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            6,
            "page {page}"
        );
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
    drop(query);
    // The calls on later ticks stop when cancelled, and the kept windows do not grow with the
    // number of ticks.
    fn p_long(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float((index * index) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let request = range(3000, 202_000, 1000);
    for source in [
        format!("quantile(scalar(sum(rate(p[50s] @ 100))) / 10, {body})"),
        format!("quantile(scalar(sum(rate(p[50s] anchored @ 100))) / 10, {body})"),
        "sum(predict_linear(p[50s] @ 100, 1))".to_string(),
    ] {
        for page in [1, 17, 1024] {
            let engine = Engine::default();
            let query = engine
                .compile(source.as_bytes(), options, &Control::default())
                .unwrap();
            let mut provider = FixtureProvider::new(400, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_long;
            let peak = |request| {
                let (answer, work) = collect(&query, &provider, request);
                assert!(!answer.series.is_empty(), "{source}");
                [MemoryKind::Workspace, MemoryKind::ProviderHeld]
                    .map(|kind| work.memory[kind as usize].peak)
            };
            assert_eq!(
                peak(range(3000, 5000, 1000)),
                peak(request),
                "{source}, page {page}"
            );
            let complete = query.collect_reported(&provider, request, &Control::default());
            assert!(complete.result.is_ok(), "{source}");
            let work = complete.observations.work;
            let samples = complete
                .observations
                .statistics
                .samples
                .total_queryable_samples;
            drop(complete);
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
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn step_invariant_aggregates_evaluate_parameter_windows_once() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    // Go evaluates a step-invariant aggregation, parameter included, only at its first tick, so
    // k stays 2 there; on later ticks this rate parameter would move its range and give k 1.25.
    let k = "scalar(rate(p[2s] @ 3)) + 1";
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    let ones: &[&[(i64, u64)]] = &[&[
        (3000, 0x3ff0_0000_0000_0000),
        (4000, 0x3ff0_0000_0000_0000),
        (5000, 0x3ff0_0000_0000_0000),
    ]];
    let fours = [
        (3000, 0x4010_0000_0000_0000),
        (4000, 0x4010_0000_0000_0000),
        (5000, 0x4010_0000_0000_0000),
    ];
    for (source, request, expected) in [
        (format!("topk({k}, vector(1))"), range(3000, 5000, 1000), ones),
        (
            format!("topk({k}, counter_total @ 4)"),
            range(3000, 5000, 1000),
            &[&fours[..], &fours[..]][..],
        ),
        // The outer quantile owns the nested parameter.
        (
            format!("quantile(scalar(topk({k}, p)) / 10, vector(1))"),
            range(3000, 5000, 1000),
            ones,
        ),
        // A subquery between the aggregation and the window runs on the grid of that one tick.
        (
            "topk(scalar(last_over_time(rate(p[2s] @ 3)[1s:1s])) + 1, vector(1))".to_owned(),
            range(3000, 5000, 1000),
            ones,
        ),
        (
            "quantile(scalar(max_over_time(rate(p[2s] @ 3)[2s:1s])) / 10, counter_total @ 4)"
                .to_owned(),
            range(3000, 5000, 1000),
            &[&fours[..]][..],
        ),
        // An aggregation over the window below that subquery calls its function on every tick
        // of the subquery's clock, also on one request tick and for predict_linear.
        (
            "topk(scalar(max_over_time(sum(rate(p[2s] @ 3))[2s:1s])) + 1, vector(1))".to_owned(),
            range(3000, 5000, 1000),
            ones,
        ),
        (
            "topk(scalar(max_over_time(sum(rate(p[2s] @ 3))[2s:1s])) + 1, vector(1))".to_owned(),
            QueryRequest::Instant { time_ms: 4000 },
            &[&[(4000, 0x3ff0_0000_0000_0000)][..]][..],
        ),
        (
            "topk(scalar(max_over_time(sum(predict_linear(p[2s] @ 3, 1))[2s:1s])), counter_total @ 4)"
                .to_owned(),
            range(3000, 5000, 1000),
            &[&fours[..], &fours[..]][..],
        ),
        // One tick evaluates the parameter once, as Go does.
        (
            format!("topk({k}, vector(1))"),
            QueryRequest::Instant { time_ms: 4000 },
            &[&[(4000, 0x3ff0_0000_0000_0000)][..]][..],
        ),
        // Without a subquery the aggregation over the window shares its owner's single tick:
        // it is evaluated once and repeated, as Go does.
        (
            "topk(scalar(sum(rate(p[2s] @ 3))) + 1, vector(1))".to_owned(),
            range(3000, 5000, 1000),
            ones,
        ),
        // The same subquery in a parameter of an aggregation that is not step-invariant.
        (
            format!("quantile(scalar(max_over_time(rate(p[2s] @ 3)[2s:1s])) / 10, {body})"),
            range(3000, 5000, 1000),
            &[&[
                (3000, 0x3ff0_0000_0000_0000),
                (4000, 0x3ff0_0000_0000_0000),
                (5000, 0x3fd0_0000_0000_0000),
            ][..]][..],
        ),
        // Go evaluates the parameter of an aggregation that is not step-invariant at each tick.
        (
            format!("topk({k}, {body})"),
            range(3000, 5000, 1000),
            &[
                &[(3000, 0), (4000, 0)][..],
                &[
                    (3000, 0x4024_0000_0000_0000),
                    (4000, 0x4024_0000_0000_0000),
                    (5000, 0x4024_0000_0000_0000),
                ][..],
            ][..],
        ),
        (
            format!("quantile(scalar(topk({k}, p)) / 10, {body})"),
            range(3000, 5000, 1000),
            &[&[
                (3000, 0x4010_0000_0000_0000),
                (4000, 0x4020_0000_0000_0000),
                (5000, 0x4020_0000_0000_0000),
            ][..]][..],
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 3);
        provider.series[2].labels[0].1 = b"p".to_vec();
        provider.series[2].source.sample = p_sample;
        let (answer, _) = collect(&query, &provider, request);
        let series: Vec<_> = answer.series.iter().map(floats).collect();
        assert_eq!(series, expected, "{source}");
        // predict_linear needs no counter.
        let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
        let counter = !source.contains("predict_linear");
        assert_eq!(notes.len(), usize::from(counter), "{source}");
        assert!(
            notes.iter().all(|kind| *kind == AnnotationKind::PossibleNonCounter),
            "{source}"
        );
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregate_parameter_windows_ignore_an_unresolved_start_or_end() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    // Go resolves start() and end() while it preprocesses, which never visits a parameter:
    // there the window moves with the request as if it had no @.
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    for (parameter, expected, info, statistics) in [
        (
            "scalar(rate(p[2s] @ end())) / 10",
            [
                0x3ff8_0000_0000_0000,
                0x3ff0_0000_0000_0000,
                0x4010_0000_0000_0000,
            ],
            true,
            (12, 12),
        ),
        (
            "scalar(sum(increase(p[2s] @ start()))) / 100",
            [
                0x3fd3_3333_3333_3333,
                0x3fc9_9999_9999_999a,
                0x3fe9_9999_9999_999a,
            ],
            true,
            (12, 12),
        ),
        (
            "scalar(sum_over_time(p[2s] @ start())) / 100",
            [
                0x3fd9_9999_9999_999a,
                0x3fe6_6666_6666_6667,
                0x3ff3_3333_3333_3333,
            ],
            false,
            (12, 12),
        ),
    ] {
        let source = format!("quantile({parameter}, {body})");
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            provider.series[2].source.counters = Default::default();
            let (answer, work, account) =
                collect_with_account(&query, &provider, range(2000, 4000, 1000));
            // The moving window of the same query without @: one read of p.
            assert_eq!(
                provider.series[2]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1,
                "{source}"
            );
            assert_eq!(answer.series.len(), 1, "{source}");
            assert_eq!(
                floats(&answer.series[0]),
                [2000, 3000, 4000]
                    .into_iter()
                    .zip(expected)
                    .collect::<Vec<_>>(),
                "{source}"
            );
            let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
            let expected_notes = if info {
                vec![AnnotationKind::PossibleNonCounter]
            } else {
                vec![]
            };
            assert_eq!(notes, expected_notes, "{source}");
            let samples = work.statistics.samples;
            assert_eq!(
                (samples.total_queryable_samples, samples.samples_read),
                statistics,
                "{source}"
            );
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    // A step-invariant aggregation evaluates its parameter once, also through a subquery: Go
    // answers 1 and 4 at each tick.
    let ones = [2000, 3000, 4000].map(|time| (time, 0x3ff0_0000_0000_0000));
    let fours = [2000, 3000, 4000].map(|time| (time, 0x4010_0000_0000_0000));
    for (source, request, expected) in [
        (
            "topk(scalar(rate(p[2s] @ end())) + 1, vector(1))",
            range(2000, 4000, 1000),
            &ones[..],
        ),
        (
            "quantile(scalar(max_over_time(rate(p[2s] @ start())[2s:1s])) / 10, counter_total @ 4)",
            range(2000, 4000, 1000),
            &fours[..],
        ),
        (
            "topk(scalar(rate(p[2s] @ end())) + 1, vector(1))",
            QueryRequest::Instant { time_ms: 4000 },
            &[(4000, 0x3ff0_0000_0000_0000)][..],
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 3);
        provider.series[2].labels[0].1 = b"p".to_vec();
        provider.series[2].source.sample = p_sample;
        let (answer, _) = collect(&query, &provider, request);
        let series: Vec<_> = answer.series.iter().map(floats).collect();
        assert_eq!(series, [expected], "{source}");
        let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
        assert_eq!(notes, [AnnotationKind::PossibleNonCounter], "{source}");
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn timestamp_reads_the_step_time_unless_its_argument_is_a_selector() {
    // Go takes a sample's own time only when timestamp()'s argument is a selector (engine.go
    // 2167-2174); otherwise rangeEval gives it the step time (4916). Preprocessing strips the
    // parentheses of call arguments but never visits an aggregation parameter (4610-4613), and
    // it keeps a unary plus. m{instance=i} is i at 0s to 2s; p is at 0.5s and 1.5s, so the
    // quantile of m is timestamp/2. Expected values: Prometheus v0.315.0 through the oracle.
    fn m0(index: usize) -> Sample {
        m(index, 0.0)
    }
    fn m1(index: usize) -> Sample {
        m(index, 1.0)
    }
    fn m2(index: usize) -> Sample {
        m(index, 2.0)
    }
    fn m(index: usize, value: f64) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    fn p(index: usize) -> Sample {
        Sample {
            time_ms: 500 + index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(index as f64 + 1.0),
        }
    }
    let instant = QueryRequest::Instant { time_ms: 2000 };
    let (half, three_quarters, one) = (0.5f64.to_bits(), 0.75f64.to_bits(), 1f64.to_bits());
    let cases: [(&str, QueryRequest, &[(i64, u64)]); 6] = [
        (
            "quantile(scalar(timestamp((p)))/4, m)",
            instant,
            &[(2000, one)],
        ),
        (
            "quantile(scalar(timestamp((p)))/4, m)",
            range(1000, 2000, 1000),
            &[(1000, half), (2000, one)],
        ),
        (
            "quantile(scalar(timestamp((p @ 0.5)))/4, m)",
            range(1000, 2000, 1000),
            &[(1000, half), (2000, one)],
        ),
        (
            "quantile(scalar(timestamp(p))/4, m)",
            instant,
            &[(2000, three_quarters)],
        ),
        ("timestamp(+p)", instant, &[(2000, 2f64.to_bits())]),
        ("timestamp((p))", instant, &[(2000, 1.5f64.to_bits())]),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        for (source, request, expected) in cases {
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(3, page, 4);
            let samples: [fn(usize) -> Sample; 4] = [m0, m1, m2, p];
            for (index, member) in provider.series.iter_mut().enumerate() {
                member.labels[0].1 = if index == 3 { b"p" } else { b"m" }.to_vec();
                member.source.sample = samples[index];
            }
            provider.series[3].source.count = 2;
            let (answer, _, account) = collect_with_account(&query, &provider, request);
            let series: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(series, [expected], "{source}/{page}");
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits and messages: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn step_invariant_aggregates_evaluate_their_parameter_once_at_the_first_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    enum Expect {
        Series(
            &'static [&'static [(i64, u64)]],
            Option<(AnnotationKind, &'static str)>,
        ),
        Error(bool, &'static str),
    }
    const INF: u64 = 0x7ff0_0000_0000_0000;
    const FOUR: u64 = 0x4010_0000_0000_0000;
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    // p is 1, 3, 4 and 8 at 1s to 4s. `p < 4` has no sample from 3s on, so its scalar is NaN.
    for (source, request, expected) in [
        // Go warns with the first tick's quantile, 3, and not the largest one, 8.
        (
            "quantile(scalar(p), vector(1))",
            range(2000, 4000, 1000),
            Expect::Series(
                &[&[(2000, INF), (3000, INF), (4000, INF)]],
                Some((AnnotationKind::InvalidQuantile, "got 3 ")),
            ),
        ),
        // Inside a subquery the first tick is the subquery's first tick, 2s.
        (
            "max_over_time(quantile(scalar(p), vector(1))[2s:1s])",
            range(3000, 5000, 1000),
            Expect::Series(
                &[&[(3000, INF), (4000, INF), (5000, INF)]],
                Some((AnnotationKind::InvalidQuantile, "got 3 ")),
            ),
        ),
        // The NaN of later ticks is never evaluated.
        (
            "topk(scalar(p < 4), counter_total @ 4)",
            range(2000, 4000, 1000),
            Expect::Series(
                &[
                    &[(2000, FOUR), (3000, FOUR), (4000, FOUR)],
                    &[(2000, FOUR), (3000, FOUR), (4000, FOUR)],
                ],
                None,
            ),
        ),
        (
            "max_over_time(topk(scalar(p < 4), vector(1))[2s:1s])",
            range(3000, 5000, 1000),
            Expect::Series(
                &[&[
                    (3000, 0x3ff0_0000_0000_0000),
                    (4000, 0x3ff0_0000_0000_0000),
                    (5000, 0x3ff0_0000_0000_0000),
                ]],
                None,
            ),
        ),
        // time() is read at the first tick too: -0.5 keeps one series and needs no warning.
        (
            "limit_ratio(time() - 2.5, counter_total @ 4)",
            range(2000, 4000, 1000),
            Expect::Series(&[&[(2000, FOUR), (3000, FOUR), (4000, FOUR)]], None),
        ),
        // A parenthesized matrix is evaluated on one tick, where Go's rate fails its conversion.
        (
            "quantile(scalar(rate((p[2s]))), vector(1))",
            range(3000, 5000, 1000),
            Expect::Error(
                true,
                "unexpected error: interface conversion: parser.Expr is *parser.ParenExpr, not *parser.MatrixSelector",
            ),
        ),
        // Aggregations that are not step-invariant, and one tick, see every tick's parameter.
        (
            "topk(scalar(p < 4), counter_total)",
            range(2000, 4000, 1000),
            Expect::Error(false, "Parameter value is NaN"),
        ),
        (
            "quantile(scalar(p), counter_total)",
            range(2000, 4000, 1000),
            Expect::Series(
                &[&[(2000, INF), (3000, INF), (4000, INF)]],
                Some((AnnotationKind::InvalidQuantile, "got 8 ")),
            ),
        ),
        (
            "topk(scalar(p < 4), counter_total @ 4)",
            QueryRequest::Instant { time_ms: 3000 },
            Expect::Error(false, "Parameter value is NaN"),
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), options, &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            match &expected {
                Expect::Series(series, note) => {
                    let (answer, _) = collect(&query, &provider, request);
                    let actual: Vec<_> = answer.series.iter().map(floats).collect();
                    assert_eq!(actual, *series, "{source}");
                    let notes: Vec<_> = answer
                        .annotations
                        .iter()
                        .map(|note| (note.kind, std::str::from_utf8(note.message).unwrap()))
                        .collect();
                    match note {
                        Some((kind, text)) => {
                            assert_eq!(notes.len(), 1, "{source}");
                            assert_eq!(notes[0].0, *kind, "{source}");
                            assert!(notes[0].1.contains(text), "{source}: {}", notes[0].1);
                        }
                        None => assert!(notes.is_empty(), "{source}"),
                    }
                }
                Expect::Error(wrapped, text) => {
                    let report = query.collect_reported(&provider, request, &control);
                    let message = match (&report.result, wrapped) {
                        (
                            Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(
                                message,
                            ))),
                            true,
                        ) => &message[..],
                        (
                            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))),
                            false,
                        ) => &message[..],
                        (result, _) => panic!("{source}: unexpected result {result:?}"),
                    };
                    assert_eq!(message, text.as_bytes(), "{source}");
                    provider.assert_closed();
                }
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

// The parameter of a step-invariant aggregation is read once, whatever the number of ticks.
#[test]
fn step_invariant_aggregate_parameters_are_read_once_and_stop_when_cancelled() {
    fn p_sample(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float((index * index) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    // (total queryable samples, samples read) on 3 and on 200 ticks. The parameter of a
    // step-invariant aggregation is read once. Go evaluates it once as well, reads its samples
    // once, and counts the single evaluation's total at every step (`engine.go`,
    // `StepInvariantExpr`), as the engine did when it evaluated the parameter at every tick.
    for (source, short, long) in [
        (
            "topk(scalar(rate(p[2s] @ 3)) + 1, vector(1))".to_owned(),
            (6, 2),
            (400, 2),
        ),
        // The fixed vector argument counts its two samples at every tick as well.
        (
            "quantile(scalar(sum_over_time(p[5s] @ 50)) / 1e6, counter_total @ 100)".to_owned(),
            (21, 205),
            (1400, 205),
        ),
        (
            "max_over_time(topk(scalar(p) + 1, vector(1))[2s:1s])".to_owned(),
            (6, 2),
            (400, 2),
        ),
        // Answered alike when the parameter was evaluated at every tick: the same totals. A moving
        // parameter read its new samples at every tick then (13 and 210 samples read).
        (
            "topk(scalar(p), counter_total @ 4)".to_owned(),
            (9, 11),
            (600, 11),
        ),
        (
            "quantile(scalar(p) / 100, counter_total @ 4)".to_owned(),
            (9, 11),
            (600, 11),
        ),
        (
            "topk(scalar(p @ 2), counter_total @ 4)".to_owned(),
            (9, 10),
            (600, 10),
        ),
        // Not step-invariant: the window is read again on every tick.
        (
            format!("topk(scalar(rate(p[2s] @ 3)) + 1, {body})"),
            (12, 12),
            (800, 406),
        ),
    ] {
        for page in [1, 17, 1024] {
            let engine = Engine::default();
            let query = engine
                .compile(
                    source.as_bytes(),
                    EngineOptions::default(),
                    &Control::default(),
                )
                .unwrap();
            let mut provider = FixtureProvider::new(400, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            for (request, expected) in [
                (range(3000, 5000, 1000), short),
                (range(3000, 202_000, 1000), long),
            ] {
                let (answer, work, account) = collect_with_account(&query, &provider, request);
                let samples = work.statistics.samples;
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    expected,
                    "{source}, page {page}"
                );
                drop(answer);
                account.snapshot().assert_memory_released();
            }
            let request = range(3000, 202_000, 1000);
            let complete = query.collect_reported(&provider, request, &Control::default());
            assert!(complete.result.is_ok(), "{source}");
            let work = complete.observations.work;
            drop(complete);
            for remaining in [work / 4, work / 2, work * 3 / 4] {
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
                provider.assert_closed();
                drop(report);
                account.snapshot().assert_memory_released();
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
    // Interrupts inside the parameter's single evaluation: its 400-sample window is the only
    // storage the query reads, and it is read before the first tick of the vector argument.
    let parameter = "scalar(sum_over_time(p[400s] @ 400))";
    let source = format!("topk({parameter} - 79000, vector(1))");
    let request = range(3000, 202_000, 1000);
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let provider = || {
            let mut provider = FixtureProvider::new(400, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            provider
        };
        let alone = engine
            .compile(
                parameter.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let alone_work = alone
            .collect_reported(
                &provider(),
                QueryRequest::Instant { time_ms: 3000 },
                &Control::default(),
            )
            .observations
            .work;
        drop(alone);
        let query = engine
            .compile(
                source.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let (answer, work, account) = collect_with_account(&query, &provider(), request);
        let samples = work.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (80_000, 400),
            "page {page}"
        );
        drop(answer);
        account.snapshot().assert_memory_released();
        for remaining in [alone_work / 2, alone_work * 3 / 4] {
            let provider = provider();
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
                "page {page}, after {remaining}"
            );
            // The parameter's window was being read when the work limit was reached.
            assert!(report.observations.samples_fetched > 0, "page {page}");
            assert!(report.observations.work < work.work / 4, "page {page}");
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn maps_above_a_recomputed_step_invariant_input_apply_at_every_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let at = |value: u64| [1000, 2000, 3000].map(|time| (time, value));
    let two = at(0x4000_0000_0000_0000);
    let four = at(0x4010_0000_0000_0000);
    let six = at(0x4018_0000_0000_0000);
    let zero = at(0);
    let minus_one = at(0xbff0_0000_0000_0000);
    // Go evaluates each step-invariant expression once and repeats it. The engine recomputes an
    // aggregation over a number-literal input at every tick, so the map above it must too.
    for (source, expected) in [
        ("sum(vector(1)) * 2", &[&two[..]][..]),
        ("topk(2, vector(1)) * 2", &[&two[..]][..]),
        (
            "quantile(0.5, vector(1) or vector(2)) - 1",
            &[&zero[..]][..],
        ),
        ("-topk(2, vector(1))", &[&minus_one[..]][..]),
        ("sum(vector(1)) > 1", &[][..]),
        ("abs(sum(vector(1)) * 2) - 3", &[&minus_one[..]][..]),
        (
            r#"clamp_max(sum(vector(3)), scalar(counter_total{instance="0"} @ 2))"#,
            &[&two[..]][..],
        ),
        (r#"count_values("v", vector(1)) * 2"#, &[&two[..]][..]),
        (
            r#"label_replace(sum(vector(1)), "x", "y", "", "") * 2"#,
            &[&two[..]][..],
        ),
        // An aggregation over a binary operation, and a binary operation of aggregations.
        ("max(vector(1) + vector(2)) * 2", &[&six[..]][..]),
        ("(sum(vector(1)) + sum(vector(2))) * 2", &[&six[..]][..]),
        // The map inside a subquery, an aggregation and a binary operation.
        (
            "max_over_time((sum(vector(1)) * 2)[3s:1s])",
            &[&two[..]][..],
        ),
        ("sum(sum(vector(1)) * 2)", &[&two[..]][..]),
        (
            "sum(vector(1)) * 2 + on() group_left sum(counter_total)",
            &[&[
                (1000, 0x4010_0000_0000_0000),
                (2000, 0x4018_0000_0000_0000),
                (3000, 0x4020_0000_0000_0000),
            ][..]][..],
        ),
        // A binary operation keeps its output while both operands are fixed, so a map above it
        // repeats as well; a recomputed operand makes both recompute.
        ("(vector(1) or vector(2)) * 2", &[&two[..]][..]),
        (
            r#"(counter_total{instance="0"} @ 2 or vector(1)) * 2"#,
            &[&two[..], &four[..]][..],
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            let (answer, _, account) =
                collect_with_account(&query, &provider, range(1000, 3000, 1000));
            let series: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(series, expected, "{source}, page {page}");
            assert!(answer.annotations.is_empty(), "{source}");
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    // The map's operand is recomputed at every tick of a long request, and so is the map:
    // cancellation stops it on a later tick.
    let source = "sum(vector(1)) * 2 + on() group_left sum(counter_total)";
    let request = range(3000, 202_000, 1000);
    for page in [1, 17, 1024] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(400, page, 2);
        let complete = query.collect_reported(&provider, request, &Control::default());
        assert!(complete.result.is_ok(), "page {page}");
        let work = complete.observations.work;
        drop(complete);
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
                "page {page}"
            );
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn maps_above_a_binary_operation_follow_whether_its_operands_repeat() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let ticks = range(1000, 3000, 1000);
    let at = |value: u64| [1000, 2000, 3000].map(|time| (time, value));
    let one = at(0x3ff0_0000_0000_0000);
    let two = at(0x4000_0000_0000_0000);
    let four = at(0x4010_0000_0000_0000);
    let eighteen = at(0x4032_0000_0000_0000);
    let doubled = [
        (1000, 0x4034_0000_0000_0000),
        (2000, 0x4040_0000_0000_0000),
        (3000, 0x4046_0000_0000_0000),
    ];
    // A binary operation keeps its output only while both operand roots repeat theirs. An
    // operand root recomputed at every tick over a fixed leaf makes the binary recompute, so the
    // map above it must too; two repeating roots over recomputed leaves make it repeat, so the
    // map above it must not apply twice.
    for (source, request, expected) in [
        (
            "(sum(counter_total @ 3 * time()) + sum(counter_total @ 2)) * 2",
            ticks,
            &[&doubled[..]][..],
        ),
        (
            r#"-(sum(counter_total{instance="0"} @ 3 * time()) + sum(p @ 2))"#,
            ticks,
            &[&[
                (1000, 0xc018_0000_0000_0000),
                (2000, 0xc022_0000_0000_0000),
                (3000, 0xc028_0000_0000_0000),
            ][..]][..],
        ),
        (
            "abs(sum(hour(counter_total @ 3)) - count(p @ 2))",
            ticks,
            &[&one[..]][..],
        ),
        (
            r#"(counter_total{instance="0"} @ 3 * time() + on() group_left sum(counter_total @ 2)) > bool 7"#,
            ticks,
            &[&[
                (1000, 0),
                (2000, 0x3ff0_0000_0000_0000),
                (3000, 0x3ff0_0000_0000_0000),
            ][..]][..],
        ),
        (
            "sum((sum(counter_total @ 3 * time()) + sum(counter_total @ 2)) * 2)",
            ticks,
            &[&doubled[..]][..],
        ),
        (
            "max_over_time(((sum(counter_total @ 3 * time()) + sum(counter_total @ 2)) * 2)[2s:1s])",
            ticks,
            &[&doubled[..]][..],
        ),
        (
            "-(sum(counter_total @ 3 * time()) + sum(counter_total @ 2))",
            QueryRequest::Instant { time_ms: 2000 },
            &[&[(2000, 0xc030_0000_0000_0000)][..]][..],
        ),
        (
            "(absent(sum(vector(1)) > 5) + absent(vector(1) > 5)) * 2",
            ticks,
            &[&four[..]][..],
        ),
        (
            "(absent(sum(vector(1)) > 5) or absent(vector(1) > 5)) * 2",
            ticks,
            &[&two[..]][..],
        ),
        // Both operand roots repeat over fixed leaves: the binary and the map repeat.
        (
            "(sum(counter_total @ 3) + sum(p @ 2)) * 2",
            ticks,
            &[&eighteen[..]][..],
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            let (answer, _, account) = collect_with_account(&query, &provider, request);
            let series: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(series, expected, "{source}, page {page}");
            assert!(answer.annotations.is_empty(), "{source}");
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    // The binary now recomputes at every tick of a long request: cancellation stops it there.
    let source = "(sum(counter_total @ 3 * time()) + sum(counter_total @ 2)) * 2";
    let request = range(3000, 202_000, 1000);
    for page in [1, 17, 1024] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(400, page, 2);
        let complete = query.collect_reported(&provider, request, &Control::default());
        assert!(complete.result.is_ok(), "page {page}");
        let work = complete.observations.work;
        drop(complete);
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
                "page {page}"
            );
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn maps_above_a_step_invariant_absence_apply_at_every_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let ticks = range(1000, 3000, 1000);
    let at = |value: u64| [1000, 2000, 3000].map(|time| (time, value));
    let zero = at(0);
    let two = at(0x4000_0000_0000_0000);
    let three = at(0x4008_0000_0000_0000);
    let minus_one = at(0xbff0_0000_0000_0000);
    // The absence of a step-invariant argument is marked fixed, so a map above it rewrites its
    // row once and repeats it: the absence must repeat that row instead of writing a new one.
    for (source, request, expected) in [
        ("absent(nonexistent @ 3) == bool 2", ticks, &[&zero[..]][..]),
        ("absent(nonexistent @ 3) * 3", ticks, &[&three[..]][..]),
        (
            "-absent_over_time(nonexistent[2s] @ 3)",
            ticks,
            &[&minus_one[..]][..],
        ),
        (
            r#"label_replace(absent(nonexistent @ 3), "a", "b", "", "") + 1"#,
            ticks,
            &[&two[..]][..],
        ),
        (
            "sort(absent(nonexistent @ 3) * scalar(p @ 2))",
            ticks,
            &[&three[..]][..],
        ),
        (
            "max_over_time((absent(nonexistent @ 3) * 2)[2s:1s])",
            ticks,
            &[&two[..]][..],
        ),
        (
            r#"sum(absent(counter_total{instance="0"} @ 3 > 100) * 2)"#,
            ticks,
            &[&two[..]][..],
        ),
        (
            "absent(nonexistent @ 3) == bool 2",
            QueryRequest::Instant { time_ms: 2000 },
            &[&[(2000, 0)][..]][..],
        ),
        // Controls: a moving absence recomputes with its map; a present argument stays empty.
        ("absent(nonexistent) * 2", ticks, &[&two[..]][..]),
        ("absent(counter_total @ 3) * 2", ticks, &[][..]),
    ] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            let (answer, _, account) = collect_with_account(&query, &provider, request);
            let series: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(series, expected, "{source}, page {page}");
            assert!(answer.annotations.is_empty(), "{source}");
            drop(answer);
            account.snapshot().assert_memory_released();
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn maps_between_a_sort_and_a_window_fixed_with_at_apply_at_every_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    fn bucket<const RATE: usize>(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(((index + 1) * RATE) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let ticks = range(1000, 3000, 1000);
    let points = |values: [u64; 3]| {
        [1000, 2000, 3000]
            .into_iter()
            .zip(values)
            .collect::<Vec<_>>()
    };
    let product = points([
        0x4008_0000_0000_0000,
        0x4022_0000_0000_0000,
        0x4028_0000_0000_0000,
    ]);
    let clamped = points([
        0x3ff0_0000_0000_0000,
        0x4008_0000_0000_0000,
        0x4008_0000_0000_0000,
    ]);
    // A window fixed with @ is evaluated once. The maps above it up to the first moving one are
    // fixed too; a sort or another whole-vector operator above them must not shift that boundary
    // onto the moving map, which would then repeat its first answer.
    let floats_rows: [(&str, Vec<Vec<(i64, u64)>>); 10] = [
        (
            r#"sort(last_over_time(counter_total{instance="0"}[2s] @ 3) * scalar(p))"#,
            vec![product.clone()],
        ),
        (
            "sort_desc(clamp(last_over_time(counter_total[2s] @ 3), 0, scalar(p)))",
            vec![clamped.clone(), clamped.clone()],
        ),
        (
            r#"sort(sort_desc(round(last_over_time(counter_total{instance="0"}[2s] @ 3), scalar(p))))"#,
            vec![points([
                0x4008_0000_0000_0000,
                0x4008_0000_0000_0000,
                0x4010_0000_0000_0000,
            ])],
        ),
        (
            r#"label_replace(sort(last_over_time(counter_total{instance="0"}[2s] @ 3) * scalar(p)), "a", "b", "", "")"#,
            vec![product.clone()],
        ),
        (
            r#"sort(last_over_time(counter_total{instance="0"}[2s] @ 3) * scalar(p)) * 2"#,
            vec![points([
                0x4018_0000_0000_0000,
                0x4032_0000_0000_0000,
                0x4038_0000_0000_0000,
            ])],
        ),
        (
            r#"sort(clamp(label_replace(last_over_time(counter_total{instance="0"}[2s] @ 3), "a", "b", "", ""), 0, scalar(p)))"#,
            vec![clamped.clone()],
        ),
        // A sort below the moving map is step-invariant and stays fixed.
        (
            r#"sort(clamp(sort_desc(last_over_time(counter_total{instance="0"}[2s] @ end())), 0, scalar(p)))"#,
            vec![clamped.clone()],
        ),
        // Controls: a map by time(), an instant selector with @, and a moving window.
        (
            r#"sort(last_over_time(counter_total{instance="0"}[2s] @ 4 offset 1s) - time())"#,
            vec![points([0x4000_0000_0000_0000, 0x3ff0_0000_0000_0000, 0])],
        ),
        (
            r#"sort(counter_total{instance="0"} @ 3 * scalar(p))"#,
            vec![product.clone()],
        ),
        (
            r#"sort(last_over_time(counter_total{instance="0"}[2s]) * scalar(p))"#,
            vec![points([
                0x3ff0_0000_0000_0000,
                0x4018_0000_0000_0000,
                0x4028_0000_0000_0000,
            ])],
        ),
    ];
    // Classic buckets 1, 2, +Inf whose rates have the ratio 1:3:4, and the quantile p / 10.
    let bucket_rows: [(&str, Vec<Vec<(i64, u64)>>); 2] = [
        (
            "sort(histogram_quantile(scalar(p) / 10, rate(counter_total[2s] @ 3)))",
            vec![points([
                0x3fd9_9999_9999_999a,
                0x3ff1_9999_9999_999a,
                0x3ff4_cccc_cccc_cccd,
            ])],
        ),
        (
            "sort(histogram_quantile(scalar(p) / 10, rate(counter_total[2s] @ 3)) * 2)",
            vec![points([
                0x3fe9_9999_9999_999a,
                0x4001_9999_9999_999a,
                0x4004_cccc_cccc_cccd,
            ])],
        ),
    ];
    for (rows, buckets) in [(&floats_rows[..], false), (&bucket_rows[..], true)] {
        for (source, expected) in rows {
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            for page in [1, 17, 1024] {
                let mut provider = FixtureProvider::new(4, page, if buckets { 4 } else { 3 });
                if buckets {
                    let bounds: [(&[u8], fn(usize) -> Sample); 3] = [
                        (b"1", bucket::<1>),
                        (b"2", bucket::<3>),
                        (b"+Inf", bucket::<4>),
                    ];
                    for (series, (bound, sample)) in provider.series.iter_mut().zip(bounds) {
                        series.labels[1] = (b"le".to_vec(), bound.to_vec());
                        series.labels.sort_by(|a, b| a.0.cmp(&b.0));
                        series.source.sample = sample;
                    }
                }
                let p = provider.series.len() - 1;
                provider.series[p].labels[0].1 = b"p".to_vec();
                provider.series[p].source.sample = p_sample;
                let (answer, _, account) = collect_with_account(&query, &provider, ticks);
                let series: Vec<_> = answer.series.iter().map(floats).collect();
                assert_eq!(&series, expected, "{source}, page {page}");
                assert_eq!(
                    answer
                        .annotations
                        .iter()
                        .map(|annotation| annotation.kind)
                        .collect::<Vec<_>>(),
                    [AnnotationKind::SortInRangeQuery],
                    "{source}"
                );
                drop(answer);
                account.snapshot().assert_memory_released();
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
    // The moving map recomputes at every tick of a long request: cancellation stops it on a
    // later tick.
    let source = r#"sort(last_over_time(counter_total{instance="0"}[2s] @ 3) * scalar(p))"#;
    let request = range(3000, 202_000, 1000);
    for page in [1, 17, 1024] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(400, page, 2);
        provider.series[1].labels[0].1 = b"p".to_vec();
        let complete = query.collect_reported(&provider, request, &Control::default());
        assert!(complete.result.is_ok(), "page {page}");
        let work = complete.observations.work;
        drop(complete);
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
                "page {page}"
            );
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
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
        eprintln!("{{\"test\":\"computed replay\",\"source\":{source:?},\"overshoot\":{worst}}}");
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
        eprintln!("{{\"test\":\"aggregated window\",\"source\":{source:?},\"overshoot\":{worst}}}");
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
    eprintln!("{{\"test\":\"changing window\",\"source\":{source:?},\"overshoot\":{worst}}}");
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
        eprintln!("{{\"test\":\"range steps\",\"source\":{source:?},\"overshoot\":{worst}}}");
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
        eprintln!(
            "{{\"test\":\"half-interval steps\",\"source\":{source:?},\"overshoot\":{worst}}}"
        );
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
        eprintln!("{{\"test\":\"quantile sort\",\"source\":{source:?},\"overshoot\":{worst}}}");
        assert!(worst <= CANCELLATION_OVERSHOOT_BOUND, "{source}: {worst}");
    }
    engine.accounting.snapshot().assert_memory_released();
}
