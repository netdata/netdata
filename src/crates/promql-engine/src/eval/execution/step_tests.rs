// SPDX-License-Identifier: GPL-3.0-or-later
//! Whole queries whose maps, windows and annotations take part in several steps. Expected values: the pinned
//! Prometheus with the same data.
use super::*;
use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram};
use crate::model::result::{CollectedResult, OwnedValue};
use crate::testing::{
    samples::{Sample, SampleValue},
    test_storage::{FixtureProvider, counter},
};

const INSTANT: QueryRequest = QueryRequest::Instant { time_ms: 10_000 };
const RANGE: QueryRequest = QueryRequest::Range {
    start_ms: 8000,
    end_ms: 10_000,
    step_ms: 1000,
};

fn native(index: usize, schema: i32) -> Sample {
    let count = (index + 1) as f64;
    Sample {
        time_ms: (index as i64 + 1) * 1000,
        start_time_ms: 0,
        value: SampleValue::FloatHistogram(FloatHistogram {
            schema,
            count,
            sum: count,
            ..FloatHistogram::default()
        }),
    }
}

/// At n seconds, for n from 1 to 11: `m` and `p` have the value n, `blend` a float where n is odd and a histogram where
/// it is even, `size` a histogram with custom buckets.
fn provider(page: usize) -> FixtureProvider {
    fn blend(index: usize) -> Sample {
        if index.is_multiple_of(2) {
            counter(index)
        } else {
            native(index, 0)
        }
    }
    fn size(index: usize) -> Sample {
        native(index, CUSTOM_BUCKETS_SCHEMA)
    }
    let mut provider = FixtureProvider::new(11, page, 4);
    let samples: [fn(usize) -> Sample; 4] = [blend, counter, counter, size];
    let names: [&[u8]; 4] = [b"blend", b"m", b"p", b"size"];
    for ((series, name), sample) in provider.series.iter_mut().zip(names).zip(samples) {
        series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
        series.source.counters = Default::default();
        series.source.sample = sample;
    }
    provider
}

/// Calls `check` with the answer of a query, at three page sizes, and the samples that count for the query.
fn evaluate(source: &str, request: QueryRequest, check: impl Fn(&CollectedResult, u64)) {
    for page in [1, 17, 1024] {
        let provider = provider(page);
        let engine = Engine::default();
        let options = EngineOptions {
            lookback_ms: 1000,
            ..EngineOptions::default()
        };
        let control = Control::default();
        let query = engine
            .compile(source.as_bytes(), options, &control)
            .unwrap();
        let (result, observations) = query
            .collect(&provider, request, &control)
            .unwrap_or_else(|error| panic!("{source}: {error:?}"));
        check(
            &result,
            observations.statistics.samples.total_queryable_samples,
        );
        provider.assert_closed();
        drop((result, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

fn floats(result: &CollectedResult) -> Vec<(i64, f64)> {
    result
        .series
        .iter()
        .flat_map(|series| series.points.iter())
        .map(|point| match point.value {
            OwnedValue::Float(value) => (point.time_ms, value),
            _ => panic!("expected float"),
        })
        .collect()
}

#[test]
fn a_map_over_a_fixed_window_reads_its_fixed_parameter_once() {
    // The window has two samples and the parameter one. Each counts at every step.
    for (source, value) in [
        ("last_over_time(m[2s] @ 5) + scalar(p @ 3)", 8.0),
        ("clamp_max(last_over_time(m[2s] @ 5), scalar(p @ 3))", 3.0),
        ("sum(last_over_time(m[2s] @ 5) + scalar(p @ 3))", 8.0),
    ] {
        evaluate(source, RANGE, |result, samples| {
            assert_eq!(
                floats(result),
                [(8000, value), (9000, value), (10_000, value)],
                "{source}"
            );
            assert_eq!(samples, 9, "{source}");
        });
    }
}

fn notes(result: &CollectedResult) -> Vec<String> {
    let mut notes: Vec<_> = result
        .annotations
        .iter()
        .map(|note| String::from_utf8(note.message.to_vec()).unwrap())
        .collect();
    notes.sort_unstable();
    notes
}

fn incompatible(right: &str, position: &str) -> String {
    format!(
        "PromQL info: incompatible sample types encountered for binary operator \"</\": float </ {right} ({position})"
    )
}

#[test]
fn a_scalar_operation_keeps_the_last_incompatible_element_of_each_step() {
    let both = |position| {
        vec![
            incompatible("float", position),
            incompatible("histogram", position),
        ]
    };
    for (source, request, expected) in [
        // The type of the element changes from step to step.
        ("1 </ blend", RANGE, both("1:1")),
        ("1 </ last_over_time(blend[1s])", RANGE, both("1:1")),
        ("max_over_time((1 </ blend)[3s:1s])", INSTANT, both("1:16")),
        // `blend` is the last of two series.
        ("1 </ (m or on(__name__) blend)", RANGE, both("1:1")),
        // One step has one annotation. At 10 s `blend` is a histogram. In the last query `m` comes after it.
        (
            "1 </ blend",
            INSTANT,
            vec![incompatible("histogram", "1:1")],
        ),
        (
            "1 </ {__name__=~\"blend|m\"}",
            RANGE,
            vec![incompatible("float", "1:1")],
        ),
    ] {
        evaluate(source, request, |result, _| {
            assert!(result.series.is_empty(), "{source}");
            assert_eq!(notes(result), expected, "{source} {request:?}");
        });
    }
}

#[test]
fn a_map_that_moves_applies_to_a_fixed_input_under_every_parent() {
    let histogram = |position| vec![incompatible("histogram", position)];
    for (source, request, value, samples, expected) in [
        (
            "absent(last_over_time(m[1s] @ 5) + time())",
            RANGE,
            None,
            3,
            vec![],
        ),
        (
            "absent(day_of_week(last_over_time(m[1s] @ 5)))",
            RANGE,
            None,
            3,
            vec![],
        ),
        ("absent(m @ 5 > time())", RANGE, Some(1.0), 3, vec![]),
        (
            "time() </ last_over_time(blend[1s] @ 4)",
            RANGE,
            None,
            33,
            histogram("1:1"),
        ),
        (
            "absent(time() </ last_over_time(blend[1s] @ 4))",
            INSTANT,
            Some(1.0),
            11,
            histogram("1:8"),
        ),
    ] {
        evaluate(source, request, |result, total| {
            let times: &[i64] = match request {
                QueryRequest::Instant { .. } => &[10_000],
                _ => &[8000, 9000, 10_000],
            };
            let points: Vec<_> = times
                .iter()
                .filter_map(|&time| value.map(|value| (time, value)))
                .collect();
            assert_eq!(floats(result), points, "{source}");
            assert_eq!(
                (notes(result), total),
                (expected.clone(), samples),
                "{source}"
            );
        });
    }
}

#[test]
fn the_matrix_of_a_subquery_keeps_every_histogram_field() {
    // 0 / 0: Go divides the zero count of custom buckets too, and only its `Copy` clears the field.
    for source in ["(size / 0)[2s:1s]", "(size / 0 or m)[2s:1s]"] {
        evaluate(source, INSTANT, |result, _| {
            let [series] = &result.series[..] else {
                panic!("{source}: one series");
            };
            let times: Vec<_> = series
                .points
                .iter()
                .map(|point| {
                    let OwnedValue::Histogram(histogram) = &point.value else {
                        panic!("{source}: expected histogram");
                    };
                    let histogram = histogram.as_ref();
                    assert_eq!(histogram.schema, CUSTOM_BUCKETS_SCHEMA);
                    assert_eq!(
                        (histogram.count, histogram.sum),
                        (f64::INFINITY, f64::INFINITY)
                    );
                    assert!(histogram.zero_count.is_nan(), "{source}");
                    point.time_ms
                })
                .collect();
            assert_eq!(times, [9000, 10_000], "{source}");
        });
    }
}

#[test]
fn an_annotation_of_a_function_over_a_subquery_points_at_the_start_of_the_query() {
    let mixed = |position| {
        format!(
            "PromQL warning: encountered a mix of histograms and floats for metric name \"blend\" ({position})"
        )
    };
    let ignored = |position| {
        format!(
            "PromQL info: ignored histograms in a range containing both floats and histograms for metric name \"blend\" ({position})"
        )
    };
    for (source, expected) in [
        ("sum(sum_over_time(blend[5s:1s]))", vec![mixed("1:1")]),
        ("abs(rate(blend[5s:1s]))", vec![mixed("1:1")]),
        ("m or max_over_time(blend[5s:1s])", vec![ignored("1:1")]),
        ("m or predict_linear(blend[5s:1s], 1)", vec![ignored("1:1")]),
        // Go takes the position of the first argument, here the parameter.
        (
            "m or quantile_over_time(0.5, blend[5s:1s])",
            vec![ignored("1:25")],
        ),
        // A stored range has its own position.
        ("m or sum_over_time(blend[5s])", vec![mixed("1:20")]),
    ] {
        evaluate(source, INSTANT, |result, _| {
            assert_eq!(notes(result), expected, "{source}");
        });
    }
}

#[test]
fn of_equal_annotations_the_one_of_the_part_evaluated_last_stays() {
    // Prometheus evaluates each operand over the whole range before the operation.
    for (source, request, position) in [
        // At the last step only the left operand has both kinds of samples.
        (
            "sum_over_time(blend[2s]) + sum_over_time(blend[2s] offset -2s)",
            RANGE,
            "1:42",
        ),
        (
            "(m + scalar(sum_over_time(blend[2s]))) + sum_over_time(blend[2s])",
            INSTANT,
            "1:56",
        ),
        // A function comes after its arguments, but before the operation on its result.
        (
            "sum_over_time(blend[3s:1s]) * scalar(sum_over_time(blend[2s]))",
            INSTANT,
            "1:52",
        ),
    ] {
        evaluate(source, request, |result, _| {
            let mixed = "PromQL warning: encountered a mix of histograms and floats for metric name \"blend\"";
            let notes: Vec<_> = notes(result)
                .into_iter()
                .filter(|note| note.starts_with(mixed))
                .collect();
            assert_eq!(notes, [format!("{mixed} ({position})")], "{source}");
        });
    }
    // The part around the other one comes last.
    for (source, note) in [
        (
            "predict_linear(blend[3s:1s], scalar(sum(predict_linear(blend[2s], 1))))",
            "PromQL info: ignored histograms in a range containing both floats and histograms for metric name \"blend\" (1:1)",
        ),
        (
            r#"sum(label_replace({__name__=~"m|size"}, "id", "$1", "__name__", "(.*)") * scalar(sum({__name__=~"m|size"})))"#,
            "PromQL warning: encountered a mix of histograms and floats for aggregation (1:5)",
        ),
    ] {
        evaluate(source, INSTANT, |result, _| {
            assert_eq!(notes(result), [note], "{source}");
        });
    }
}

#[test]
fn a_range_function_over_a_subquery_reads_copies_of_its_histograms() {
    // The zero count of the custom buckets is NaN or -0 at each step. No copy has it, so nothing changes, also not at
    // the end of the window.
    for source in [
        "changes((size / 0)[3s:1s])",
        "changes((-(size @ 5))[3s:1s])",
        "resets((size / 0)[3s:1s])",
    ] {
        evaluate(source, RANGE, |result, _| {
            assert_eq!(
                floats(result),
                [(8000, 0.0), (9000, 0.0), (10_000, 0.0)],
                "{source}"
            );
        });
    }
}

#[test]
fn a_failed_read_below_a_scalar_operation_returns_its_error() {
    // Only the last series has a point at 4 s. When its read fails, the group finishes the earlier series, so the
    // operation sees earlier steps again.
    fn at(second: usize) -> Sample {
        let mut sample = counter(second);
        sample.time_ms = second as i64 * 1000;
        sample
    }
    fn sparse(index: usize) -> Sample {
        at(index + usize::from(index > 3))
    }
    let mut failures = 0;
    for (page, position) in [1, 2, 17]
        .into_iter()
        .flat_map(|page| (0..7).map(move |position| (page, position)))
    {
        let mut provider = FixtureProvider::new(7, page, 3);
        let samples: [(usize, fn(usize) -> Sample); 3] =
            [(6, sparse), (4, |index| sparse(index + 2)), (7, at)];
        for ((series, id), (count, sample)) in provider
            .series
            .iter_mut()
            .zip([b"1", b"2", b"3"])
            .zip(samples)
        {
            series.labels = vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (b"id".to_vec(), id.to_vec()),
            ];
            series.source.count = count;
            series.source.sample = sample;
        }
        provider.series[2].source.fail_position = Some(position);
        let request = QueryRequest::Range {
            start_ms: 2000,
            end_ms: 6000,
            step_ms: 500,
        };
        let control = Control::default();
        let query = Engine::default()
            .compile(
                b"1 >/ sum_over_time(m[2s])",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        match query.collect(&provider, request, &control) {
            Ok((result, _)) => assert!(floats(&result).is_empty()),
            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(
                _,
            )))) => {
                failures += 1;
            }
            Err(error) => panic!("page {page}, position {position}: {error:?}"),
        }
    }
    assert!(failures > 0);
}
