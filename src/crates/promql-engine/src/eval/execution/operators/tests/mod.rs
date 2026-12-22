// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;
use crate::testing::samples::{Sample, SampleValue};
use crate::{
    model::result::{OutputChunk, OwnedValue},
    model::value::STALE_NAN_BITS,
    testing::test_storage::FixtureProvider,
};
use std::sync::atomic::Ordering;

mod absence;
mod aggregate_parameters;
mod aggregates;
mod binary;
mod cancellation;
mod extended_windows;
mod histograms;
mod info;
mod label_calls;
mod moving_windows;
mod nesting;
mod pointwise_maps;
mod reference;
mod selector_clocks;
mod selector_groups;
mod sorting;
mod subqueries;
mod window_errors;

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
