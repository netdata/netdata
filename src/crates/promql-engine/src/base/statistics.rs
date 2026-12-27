// SPDX-License-Identifier: GPL-3.0-or-later
//! Execution phases and float-equivalent sample units are independent of fetched pages.
use crate::{
    base::accounting::QueryAccounting, histogram::CUSTOM_BUCKETS_SCHEMA,
    model::value::SampleValueRef,
};
use std::time::Duration;

/// Where the time of a query went. The names are those of `stats` in the Prometheus HTTP API.
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub struct Timings {
    /// With the sort of the result.
    pub eval_total_time: Duration,
    pub result_sort_time: Duration,
    pub query_preparation_time: Duration,
    pub inner_eval_time: Duration,
    /// With the sort of the result.
    pub exec_total_time: Duration,
}

/// The samples of a query. A histogram counts as several.
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub struct Samples {
    /// Each sample counts for each step that uses it.
    pub total_queryable_samples: u64,
    /// A function over a window counts each sample once, also when windows overlap. A plain selector counts the sample
    /// that it selects at each step.
    pub samples_read: u64,
    /// The most samples that the query held at a time, by the rules of Prometheus.
    pub peak_samples: u64,
}

/// The statistics of a query, as Prometheus defines them.
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub struct Statistics {
    pub timings: Timings,
    pub samples: Samples,
}

pub(crate) struct PrimaryProgress<'a> {
    account: &'a QueryAccounting,
    base: u64,
    publish: std::cell::Cell<bool>,
    private: bool,
    units: std::cell::Cell<u64>,
    failure: std::cell::Cell<Option<u64>>,
}

impl<'a> PrimaryProgress<'a> {
    pub(crate) fn new(account: &'a QueryAccounting, base: u64, publish: bool) -> Self {
        Self {
            account,
            base,
            publish: std::cell::Cell::new(publish),
            private: false,
            units: std::cell::Cell::new(0),
            failure: std::cell::Cell::new(None),
        }
    }

    pub(crate) fn add(&self, units: u64) {
        let mut next = self.units.get();
        add_units(&mut next, units, self.account);
        self.units.set(next);
        if self.publish.get() {
            let mut total = self.base;
            add_units(&mut total, next, self.account);
            self.publish_total(total);
        }
    }

    pub(crate) fn units(&self) -> u64 {
        self.units.get()
    }

    pub(crate) fn set_publish(&self, publish: bool) {
        self.publish.set(publish);
    }

    pub(crate) fn keep_private(&mut self) {
        self.private = true;
    }

    pub(crate) fn publish_total(&self, units: u64) {
        if !self.private {
            self.account.queryable_samples(units);
        }
    }

    pub(crate) fn fail(&self, units: u64) {
        self.failure.set(Some(units));
        self.publish_total(units);
    }

    pub(crate) fn failure(&self) -> Option<u64> {
        self.failure.get()
    }
}

#[derive(Clone, Copy)]
#[repr(usize)]
pub(crate) enum Phase {
    Evaluation,
    Preparation,
    Inner,
    Execution,
}

pub(crate) const PHASES: usize = 4;

impl Timings {
    pub(crate) fn add(&mut self, phase: Phase, elapsed: Duration) {
        let field = match phase {
            Phase::Evaluation => &mut self.eval_total_time,
            Phase::Preparation => &mut self.query_preparation_time,
            Phase::Inner => &mut self.inner_eval_time,
            Phase::Execution => &mut self.exec_total_time,
        };
        *field = field.saturating_add(elapsed);
    }
}

fn len<T>(slice: Option<&[T]>) -> u64 {
    slice.map_or(0, |slice| slice.len() as u64)
}

fn histogram_weight(lengths: [u64; 5]) -> u64 {
    // Pinned Go AMD64 FloatHistogram.Size(), with the HPoint timestamp and two float fields per unit.
    lengths.into_iter().fold(176_u64, |bytes, length| {
        bytes.saturating_add(length.saturating_mul(8))
    }) / 16
}

pub(crate) fn histogram_header_weight() -> u64 {
    histogram_weight([0; 5])
}

pub(crate) fn numeric_input_weight(value: SampleValueRef<'_>, headers_only: bool) -> u64 {
    // Numeric range functions observe a histogram's presence. The stats iterator
    // charges its bucket-free representation when a parent requests headers.
    if headers_only && !matches!(value, SampleValueRef::Float(_)) {
        histogram_header_weight()
    } else {
        weight(value)
    }
}

pub(crate) fn weight(value: SampleValueRef<'_>) -> u64 {
    match value {
        SampleValueRef::Float(_) => 1,
        SampleValueRef::FloatHistogram(value) => histogram_weight([
            len(value.positive_spans),
            len(value.negative_spans),
            len(value.positive_buckets),
            len(value.negative_buckets),
            len(value.custom_values),
        ]),
        SampleValueRef::IntegerHistogram(value) => {
            let custom = value.schema == CUSTOM_BUCKETS_SCHEMA;
            histogram_weight([
                len(value.positive_spans),
                if custom { 0 } else { len(value.negative_spans) },
                len(value.positive_buckets),
                if custom {
                    0
                } else {
                    len(value.negative_buckets)
                },
                if custom { len(value.custom_values) } else { 0 },
            ])
        }
    }
}

pub(crate) fn add_units(total: &mut u64, units: u64, account: &QueryAccounting) {
    if let Some(next) = total.checked_add(units) {
        *total = next;
    } else {
        *total = u64::MAX;
        account.statistics_overflow();
    }
}

pub(crate) fn repeated_units(units: u64, copies: i64, account: &QueryAccounting) -> u64 {
    units.checked_mul(copies.max(0) as u64).unwrap_or_else(|| {
        account.statistics_overflow();
        u64::MAX
    })
}

#[derive(Debug)]
pub(crate) struct OwnedSamples {
    account: QueryAccounting,
    units: u64,
}

impl OwnedSamples {
    pub(crate) fn new(account: &QueryAccounting, units: u64) -> Self {
        let mut samples = Self {
            account: account.clone(),
            units: 0,
        };
        samples.resize(units);
        #[cfg(test)]
        crate::testing::test_storage::sample_owner_created(account);
        samples
    }

    pub(crate) fn resize(&mut self, units: u64) {
        let previous = self.units;
        self.account.resize_samples(previous, units);
        self.units = units;
        #[cfg(test)]
        crate::testing::test_storage::sample_owner_resized(&self.account, previous, units);
    }

    pub(crate) fn add(&mut self, units: u64) {
        let mut next = self.units;
        add_units(&mut next, units, &self.account);
        self.resize(next);
    }

    pub(crate) fn units(&self) -> u64 {
        self.units
    }

    pub(crate) fn copy(&self) -> Self {
        Self::new(self.accounting(), self.units)
    }

    pub(crate) fn accounting(&self) -> &QueryAccounting {
        &self.account
    }

    pub(crate) fn absorb(&mut self, mut source: Self) {
        let units = source.units();
        source.resize(0);
        self.add(units);
    }
}

impl Drop for OwnedSamples {
    fn drop(&mut self) {
        self.resize(0);
    }
}

pub(crate) fn hold_float(
    account: &QueryAccounting,
    value: SampleValueRef<'_>,
) -> Option<OwnedSamples> {
    matches!(value, SampleValueRef::Float(_)).then(|| OwnedSamples::new(account, 1))
}

#[derive(Debug)]
pub(crate) struct ValueParts {
    pub(crate) value: crate::model::result::OwnedValue,
    pub(crate) float_samples: Option<OwnedSamples>,
}

impl std::ops::Deref for ValueParts {
    type Target = crate::model::result::OwnedValue;

    fn deref(&self) -> &Self::Target {
        &self.value
    }
}

impl ValueParts {
    pub(crate) fn new(value: crate::model::result::OwnedValue, account: &QueryAccounting) -> Self {
        Self {
            float_samples: hold_float(account, value.as_ref()),
            value,
        }
    }

    /// From here on the sample counts for the answer, which gets it next. In both, it would count twice.
    pub(crate) fn hand_over(&mut self) {
        self.float_samples = None;
        if let crate::model::result::OwnedValue::Histogram(histogram) = &mut self.value {
            histogram.hand_over();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::samples::IntegerHistogram;
    use crate::{
        base::accounting::QueryAccounting,
        histogram::{FloatHistogram, Span},
    };

    #[test]
    fn weights_use_admitted_slice_lengths_and_conversion_fields() {
        let spans = [Span {
            offset: 0,
            length: 4,
        }];
        let buckets = [1.0, 2.0, 3.0, 4.0];
        let source = FloatHistogram::default();
        let mut value = source.as_ref();
        assert_eq!(weight(SampleValueRef::FloatHistogram(value)), 11);
        value.positive_spans = Some(&spans);
        value.positive_buckets = Some(&buckets);
        assert_eq!(weight(SampleValueRef::FloatHistogram(value)), 13);
        value.negative_spans = Some(&spans);
        assert_eq!(weight(SampleValueRef::FloatHistogram(value)), 14);
        let integer = IntegerHistogram {
            positive_spans: Some(spans.to_vec()),
            positive_buckets: Some(vec![1, 1, 1, 1]),
            negative_spans: Some(spans.to_vec()),
            negative_buckets: Some(vec![1, 1, 1, 1]),
            custom_values: Some(vec![1.0, 2.0].into()),
            ..Default::default()
        };
        assert_eq!(
            weight(SampleValueRef::IntegerHistogram(integer.as_ref())),
            16
        );
        let mut custom = integer.as_ref();
        custom.schema = CUSTOM_BUCKETS_SCHEMA;
        assert_eq!(weight(SampleValueRef::IntegerHistogram(custom)), 14);
    }

    #[test]
    fn held_samples_follow_their_owners_and_isolate_queries() {
        let first = QueryAccounting::default();
        let second = QueryAccounting::default();
        let mut a = OwnedSamples::new(&first, 13);
        let b = OwnedSamples::new(&first, 1);
        assert_eq!(first.snapshot().statistics.samples.peak_samples, 14);
        a.resize(11);
        let c = OwnedSamples::new(&second, 2);
        assert_eq!(second.snapshot().statistics.samples.peak_samples, 2);
        drop((a, b, c));
        assert_eq!(first.current_samples(), 0);
        assert_eq!(second.current_samples(), 0);
        assert_eq!(first.snapshot().statistics.samples.peak_samples, 14);
    }

    #[test]
    fn transfers_preserve_peaks_and_unwind_releases_owned_values() {
        let account = QueryAccounting::default();
        let mut buffer = OwnedSamples::new(&account, 2);
        let point = OwnedSamples::new(&account, 1);
        let peak = account.snapshot().statistics.samples.peak_samples;
        buffer.absorb(point);
        assert_eq!(account.current_samples(), 3);
        assert_eq!(account.snapshot().statistics.samples.peak_samples, peak);
        let outcome = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            let _point = ValueParts::new(crate::model::result::OwnedValue::Float(42.0), &account);
            let _buffer = buffer;
            panic!("injected owned-value unwind");
        }));
        assert!(outcome.is_err());
        assert_eq!(account.current_samples(), 0);
        assert_eq!(account.snapshot().statistics.samples.peak_samples, 4);
    }

    #[test]
    fn an_instant_selection_releases_its_sample_and_its_reader() {
        use crate::{
            eval::instant_select::InstantWindow,
            storage::{Control, TimeBounds},
            testing::test_storage::{GeneratedSeries, counter},
        };
        for page in [1, 17, 1024] {
            let account = QueryAccounting::default();
            let control = Control::default();
            let source = GeneratedSeries::new(1024, page, counter);
            let bounds = TimeBounds {
                start_ms: 0,
                end_ms: 1_024_000,
            };
            let point = crate::eval::instant_statistics::select(
                &source,
                100_000,
                InstantWindow::single(100_000, 1, bounds),
                0,
                &control,
                &account,
            )
            .unwrap();
            assert!(point.is_some());
            assert_eq!(account.current_samples(), 1);
            drop(point);
            assert_eq!(account.current_samples(), 0);
            assert_eq!(
                source
                    .counters
                    .active
                    .load(std::sync::atomic::Ordering::Relaxed),
                0
            );
        }
    }

    #[derive(Default)]
    struct Discard {
        committed: Option<Statistics>,
    }

    impl crate::model::result::OutputSink for Discard {
        fn begin(&mut self, _: crate::model::result::OutputHeader) {}

        fn chunk(
            &mut self,
            _: crate::model::result::OutputChunk<'_>,
        ) -> Result<(), crate::eval::execution::ExecutionError> {
            Ok(())
        }

        fn commit(
            &mut self,
            observations: &crate::base::accounting::QueryObservations,
        ) -> Result<(), crate::eval::execution::ExecutionError> {
            self.committed = Some(observations.statistics);
            Ok(())
        }

        fn final_identity(
            &mut self,
            _: usize,
            _: usize,
            _: crate::storage::LabelsRef<'_>,
        ) -> Result<(), crate::eval::execution::ExecutionError> {
            unreachable!("no delayed name")
        }
    }

    #[test]
    fn primary_logical_windows_exclude_output_replay_and_compose_subqueries() {
        use crate::{
            eval::execution::{CompiledQuery, EngineOptions, QueryRequest},
            storage::Control,
            testing::test_storage::FixtureProvider,
        };
        let instant = QueryRequest::Instant { time_ms: 3000 };
        let range = QueryRequest::Range {
            start_ms: 3000,
            end_ms: 5000,
            step_ms: 1000,
        };
        // Pinned engine.go:1919,2010-2063,2410,2617,2643 define primary window/invariant attribution.
        let cases = [
            ("42", instant, 0),
            ("\"text\"", instant, 0),
            ("sum(counter_total)", instant, 2),
            ("sum(counter_total)", range, 6),
            ("counter_total[3s]", instant, 6),
            ("sum(rate(counter_total[3s]))", instant, 6),
            ("sum(rate(counter_total[3s]))", range, 18),
            ("sum(abs(counter_total @ 3))", range, 6),
            ("sum(counter_total @ 3 + counter_total @ 4)", range, 12),
            ("sum(counter_total @ 3 + scalar(vector(time())))", range, 6),
            ("sum(rate(counter_total[3s] @ 3))", range, 18),
            ("sum_over_time(counter_total @ 3 [3s:1s] @ 3)", range, 18),
            ("counter_total[3s:1s]", instant, 6),
            ("sum_over_time(counter_total[3s:1s])", instant, 6),
            ("sum_over_time(counter_total[3s:1s])", range, 18),
            (
                "sum_over_time(sum_over_time(counter_total[2s:1s])[3s:1s])",
                instant,
                6,
            ),
        ];
        for page in [1, 17, 1024] {
            for (source, request, expected) in cases {
                let control = Control::default();
                let provider = FixtureProvider::new(20, page, 2);
                let query =
                    CompiledQuery::compile(source.as_bytes(), EngineOptions::default(), &control)
                        .unwrap();
                let account = QueryAccounting::default();
                let mut sink = Discard::default();
                let report =
                    query.execute_reported_in(&provider, request, &control, &mut sink, &account);
                assert!(report.result.is_ok(), "{source}: {:?}", report.result);
                let stats = report.observations.statistics;
                assert_eq!(
                    stats.samples.total_queryable_samples, expected,
                    "{source}, page{page}"
                );
                if expected == 0 {
                    assert_eq!(stats.samples.samples_read, 0);
                } else {
                    assert!(stats.samples.samples_read > 0);
                }
                assert!(stats.timings.exec_total_time >= stats.timings.eval_total_time);
                assert!(stats.timings.eval_total_time >= stats.timings.inner_eval_time);
                assert!(stats.timings.eval_total_time >= stats.timings.query_preparation_time);
                assert_eq!(sink.committed, Some(stats));
                assert!(sink.committed.is_some());
                assert_eq!(account.current_samples(), 0, "{source}");
                provider.assert_closed();
            }
        }
    }

    #[test]
    fn the_samples_of_an_answer_count_until_the_query_ends() {
        use crate::{
            eval::execution::{CompiledQuery, EngineOptions, QueryRequest},
            storage::Control,
            testing::test_storage::FixtureProvider,
        };
        let control = Control::default();
        let provider = FixtureProvider::new(20, 17, 2);
        let query =
            CompiledQuery::compile(b"counter_total", EngineOptions::default(), &control).unwrap();
        let account = QueryAccounting::default();
        let report = query.collect_in(
            &provider,
            QueryRequest::Range {
                start_ms: 3000,
                end_ms: 5000,
                step_ms: 1000,
            },
            &control,
            &account,
        );
        assert!(report.result.is_ok());
        assert!(report.observations.statistics.samples.peak_samples >= 6);
        assert_eq!(account.current_samples(), 0);
        provider.assert_closed();
    }
}
