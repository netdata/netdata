// SPDX-License-Identifier: GPL-3.0-or-later
//! A selector sees only the samples in its own range, also where the evaluator looks up a later or an earlier time
//! and another selector of the query makes the storage scope wider. Expected values: the pinned Prometheus, whose
//! oracle serves the range of a selector as a TSDB does.
use super::*;
use crate::histogram::FloatHistogram;
use crate::model::result::OwnedValue;
use crate::testing::{
    samples::{Sample, SampleValue},
    test_storage::{FixtureProvider, counter},
};

const EMPTY: &[(i64, f64)] = &[];

fn range(start_ms: i64, end_ms: i64, step_ms: i64) -> QueryRequest {
    QueryRequest::Range {
        start_ms,
        end_ms,
        step_ms,
    }
}

/// `m` has the value n at n seconds, for n from 1 to `count`; `p` too.
fn provider(count: usize, page: usize) -> FixtureProvider {
    let mut provider = FixtureProvider::new(count, page, 2);
    for (series, name) in provider.series.iter_mut().zip([b"m", b"p"]) {
        series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
        series.source.counters = Default::default();
    }
    provider
}

/// The points of the only series of the answer, the samples that count for the query, and the number of notes.
fn answer(
    provider: &FixtureProvider,
    source: &str,
    request: QueryRequest,
    lookback_ms: i64,
) -> (Vec<(i64, f64)>, u64, usize) {
    let engine = Engine::default();
    let mut options = EngineOptions {
        lookback_ms,
        ..EngineOptions::default()
    };
    options.parser.experimental_functions = true;
    let control = Control::default();
    let query = engine
        .compile(source.as_bytes(), options, &control)
        .unwrap();
    let (result, observations) = query.collect(provider, request, &control).unwrap();
    let notes = result.annotations.iter().count();
    assert!(result.series.len() <= 1, "{source}");
    let points = result
        .series
        .iter()
        .flat_map(|series| series.points.iter())
        .map(|point| match point.value {
            OwnedValue::Float(value) => (point.time_ms, value),
            _ => panic!("expected float"),
        })
        .collect();
    provider.assert_closed();
    drop((result, query));
    engine.accounting.snapshot().assert_memory_released();
    (
        points,
        observations.statistics.samples.total_queryable_samples,
        notes,
    )
}

#[test]
fn a_fixed_parameter_finds_no_sample_after_its_own_time() {
    // The lookup of the parameter moves with the step, and the last time its selector can read does not.
    fn from_eight_seconds(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 8) * 1000,
            ..counter(index)
        }
    }
    let request = range(8000, 10_000, 1000);
    for page in [1, 17, 1024] {
        let mut provider = provider(3, page);
        for series in &mut provider.series {
            series.source.sample = from_eight_seconds;
        }
        for source in [
            "quantile(scalar(m @ 8), m)",
            "quantile(scalar(info(p @ 8)), m)",
        ] {
            let (points, samples, notes) = answer(&provider, source, request, 300_000);
            assert_eq!(
                points,
                [(8000, 1.0), (9000, 2.0), (10_000, 3.0)],
                "{source}"
            );
            assert_eq!((samples, notes), (6, 0), "{source}");
        }
    }
}

#[test]
fn a_fixed_parameter_that_moves_past_the_query_leaves_its_later_samples_unread() {
    // The lookups of the parameter are at 10 s and 17 s. The samples at 15 s and 16 s are in the bounds of the query and
    // after the range of the parameter; the second lookup is after both.
    fn late_histogram(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 15) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: 1.0,
                sum: 1.0,
                zero_count: 1.0,
                ..FloatHistogram::default()
            }),
        }
    }
    for page in [1, 17, 1024] {
        let mut provider = provider(2, page);
        for series in &mut provider.series {
            series.source.sample = late_histogram;
        }
        let (points, samples, notes) = answer(
            &provider,
            "quantile(scalar(sum(m @ 10)), m)",
            range(9000, 16_000, 7000),
            300,
        );
        // The parameter without a value and the ignored histograms give one note each.
        assert_eq!((points.as_slice(), samples, notes), (EMPTY, 11, 2));
    }
}

#[test]
fn a_timestamp_with_a_fixed_time_and_an_offset_does_not_look_past_its_range() {
    for page in [1, 17, 1024] {
        let provider = provider(10, page);
        for (source, request, lookback_ms, expected) in [
            // timestamp() looks up 9 s, and m has a sample there. The range of the selector is 9501 to 10000 ms, after
            // the sample; with the other offset it ends at 8 s, before it. The other m reads the sample.
            (
                "timestamp(m @ 9 offset -1s) + m",
                range(8000, 10_000, 1000),
                500,
                EMPTY,
            ),
            (
                "timestamp(m @ 9 offset 1s) + m",
                QueryRequest::Instant { time_ms: 10_000 },
                500,
                EMPTY,
            ),
            (
                "timestamp(m @ 9 offset 1s) + m",
                QueryRequest::Instant { time_ms: 10_000 },
                2500,
                &[(10_000, 18.0)],
            ),
            (
                "sort_desc(clamp(timestamp(m @ 4 offset 1s), 0, scalar(p)))",
                QueryRequest::Instant { time_ms: 10_000 },
                2500,
                &[(10_000, 3.0)],
            ),
        ] {
            let (points, _, notes) = answer(&provider, source, request, lookback_ms);
            assert_eq!(
                (points.as_slice(), notes),
                (expected, 0),
                "{source} {request:?}"
            );
        }
    }
}

#[test]
fn a_provider_cursor_opens_with_the_range_of_its_selector() {
    for page in [1, 17, 1024] {
        let provider = provider(10, page);
        let (points, _, notes) = answer(
            &provider,
            "m + scalar(p @ 3 offset 1s) + scalar(sum_over_time(p[2s] @ 9))",
            range(5000, 7000, 1000),
            1500,
        );
        assert_eq!(points, [(5000, 24.0), (6000, 25.0), (7000, 26.0)]);
        assert_eq!(notes, 0);
        let bounds = |index: usize| {
            let mut bounds: Vec<_> = provider.series[index]
                .source
                .counters
                .bounds
                .lock()
                .unwrap()
                .iter()
                .map(|bounds| (bounds.start_ms, bounds.end_ms))
                .collect();
            bounds.sort_unstable();
            bounds.dedup();
            bounds
        };
        assert_eq!(bounds(0), [(3501, 7000)]);
        assert_eq!(bounds(1), [(501, 2000), (7001, 9000)]);
    }
}
