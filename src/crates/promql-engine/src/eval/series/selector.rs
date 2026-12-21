// SPDX-License-Identifier: GPL-3.0-or-later
//! Instant selection on a prepared clock over one chronological series.
use super::{CursorSource, Row, SeriesReader, SeriesSource, Vector, open_cursor};
use crate::{
    base::accounting::{MemoryKind, QueryAccounting},
    base::statistics::{self, ValueParts},
    eval::execution::ExecutionError,
    model::result::OwnedValue,
    model::value::SampleRef,
    storage::{Control, SelectorSpan, Series, StorageError, TimeBounds},
};

#[derive(Clone, Copy)]
pub(crate) struct SelectorSchedule {
    pub(crate) start_ms: i64,
    pub(crate) end_ms: i64,
    pub(crate) step_ms: i64,
    pub(crate) lookback_ms: i64,
}

/// Smoothing classifies every live point in the widened window before choosing its brackets.
pub(crate) fn smooth_once(
    series: &impl Series,
    input: crate::functions::range::float::RateInput,
    statistics_only: bool,
    row: &mut Row,
) -> Result<crate::functions::range::rates::RateOutput, ExecutionError> {
    let account = row.account;
    let interval = super::MatrixInterval::new(input.window.start_ms, input.window.end_ms);
    let bounds = input
        .data_bounds
        .expect("prepared smoothed selector bounds");
    let mut smooth = crate::functions::range::extended::ForwardSmooth::new(input, account);
    let mut neighbors = crate::functions::range::extended::SmoothNeighbors::default();
    let Some(reader) = super::visit_extended_once(
        series,
        bounds,
        interval,
        statistics_only,
        row,
        |sample, row| {
            row.samples_read(statistics::weight(sample.value));
            smooth.capture_neighbors(&mut neighbors, sample, row)
        },
    )?
    else {
        return Ok(crate::functions::range::rates::RateOutput::default());
    };
    let result = smooth.finish_captured(row, neighbors)?;
    reader.release(row)?;
    Ok(result)
}

pub(crate) enum SelectorValue<'a> {
    Borrowed(crate::model::value::SampleValueRef<'a>),
    Owned(ValueParts),
}

impl SelectorValue<'_> {
    pub(crate) fn as_ref(&self) -> crate::model::value::SampleValueRef<'_> {
        match self {
            Self::Borrowed(value) => *value,
            Self::Owned(value) => value.value.as_ref(),
        }
    }
}

pub(crate) struct SelectorPoint<'a> {
    pub(crate) time_ms: i64,
    pub(crate) start_time_ms: i64,
    pub(crate) value: SelectorValue<'a>,
}

impl<'a> From<SampleRef<'a>> for SelectorPoint<'a> {
    fn from(point: SampleRef<'a>) -> Self {
        Self {
            time_ms: point.time_ms,
            start_time_ms: point.start_time_ms,
            value: SelectorValue::Borrowed(point.value),
        }
    }
}

#[cfg(test)]
impl SelectorPoint<'_> {
    fn as_ref(&self) -> SampleRef<'_> {
        SampleRef {
            time_ms: self.time_ms,
            start_time_ms: self.start_time_ms,
            value: self.value.as_ref(),
        }
    }
}

#[derive(Default)]
pub(crate) struct FullValue;

impl crate::eval::instant_select::Projector for FullValue {
    // A validated future value has no decoder history. Copy it only when the selector needs it.
    const ACCESS_UNSELECTED: bool = false;
    type Value = ValueParts;
    type Error = ExecutionError;

    fn project(
        &mut self,
        value: crate::model::value::SampleValueRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<ValueParts, ExecutionError> {
        Ok(ValueParts::new(
            OwnedValue::from_sample_checked(value, control, account, MemoryKind::Workspace)?,
            account,
        ))
    }
    fn project_with(
        &mut self,
        value: crate::model::value::SampleValueRef<'_>,
        work: crate::histogram::work::HistogramWork<'_>,
    ) -> Result<ValueParts, ExecutionError> {
        Ok(ValueParts::new(
            OwnedValue::from_sample_with(value, work.account(), MemoryKind::Workspace, work)?,
            work.account(),
        ))
    }
}

#[derive(Default)]
pub(crate) struct HeaderValue(crate::histogram::stats::StatisticsDecoder);

impl crate::eval::instant_select::Projector for HeaderValue {
    type Value = ValueParts;
    type Error = ExecutionError;

    fn moved(&mut self) {
        self.0.moved();
    }
    fn clear(&mut self) {
        self.0.clear();
    }
    fn sample_units(&self, value: &ValueParts, _: crate::model::value::SampleValueRef<'_>) -> u64 {
        statistics::weight(value.as_ref())
    }
    fn project(
        &mut self,
        value: crate::model::value::SampleValueRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<ValueParts, ExecutionError> {
        self.project_with(
            value,
            crate::histogram::work::HistogramWork::new(control, account),
        )
    }
    fn project_with(
        &mut self,
        value: crate::model::value::SampleValueRef<'_>,
        work: crate::histogram::work::HistogramWork<'_>,
    ) -> Result<ValueParts, ExecutionError> {
        FullValue.project_with(self.0.project_with(value, work)?.as_ref(), work)
    }
}

/// Run a value selector at the logical iterator positions required by its lookup clock, in one walk
/// through the product's input and row.
#[cfg(test)]
pub(crate) fn scan_projected<S: SeriesSource>(
    mut reader: SeriesReader<S>,
    schedule: SelectorSchedule,
    span: SelectorSpan,
    statistics_only: bool,
    control: &Control,
    account: &QueryAccounting,
    mut emit: impl FnMut(i64, SelectorPoint<'_>, u64) -> Result<(), ExecutionError>,
) -> Result<(), ExecutionError> {
    schedule.validate()?;
    let _observation = control.observe(account);
    let window = schedule.window(span, reader.bounds);
    let next = schedule.next_ticks();
    let mut selected =
        |tick, point: Option<(i64, i64, crate::model::value::SampleValueRef<'_>)>| {
            if let Some((time_ms, start_time_ms, value)) = point {
                emit(
                    tick,
                    SelectorPoint {
                        time_ms,
                        start_time_ms,
                        value: SelectorValue::Borrowed(value),
                    },
                    statistics::weight(value),
                )?;
            }
            Ok::<(), ExecutionError>(())
        };
    // The final value becomes publishable only once the source has successfully finished.
    let mut earlier = |tick, point: Option<(i64, i64, crate::model::value::SampleValueRef<'_>)>| {
        if tick != schedule.end_ms {
            selected(tick, point)?;
        }
        Ok(false)
    };
    let mut row = Row::new(control, account);
    row.begin()?;
    if statistics_only {
        let last = crate::eval::series::visit_scheduled_row(
            &mut reader,
            window,
            &mut row,
            crate::eval::instant_statistics::ScheduledProjection::<ExecutionError>::default(),
            next,
            |lookup, value| earlier(lookup, value.map(|(t, st, value)| (t, st, value.as_ref()))),
        );
        reader.sync_resources();
        row.end();
        let last = last?;
        selected(
            schedule.end_ms,
            last.as_ref()
                .map(|(t, st, value)| (*t, *st, value.as_ref())),
        )?;
    } else {
        let last = crate::eval::series::visit_scheduled_row(
            &mut reader,
            window,
            &mut row,
            FullValue,
            next,
            |time, point| earlier(time, point.map(|(t, st, value)| (t, st, value.as_ref()))),
        );
        reader.sync_resources();
        row.end();
        if let Some((time_ms, start_time_ms, value)) = last? {
            let units = statistics::weight(value.value.as_ref());
            // Transfer the final projection to its consumer once the input has succeeded.
            emit(
                schedule.end_ms,
                SelectorPoint {
                    time_ms,
                    start_time_ms,
                    value: SelectorValue::Owned(value),
                },
                units,
            )?;
        }
    }
    control.check()?;
    Ok(())
}

impl SelectorSchedule {
    #[cfg(test)]
    fn window(
        self,
        span: SelectorSpan,
        data_bounds: TimeBounds,
    ) -> crate::eval::instant_select::InstantWindow {
        crate::eval::instant_select::InstantWindow::for_selector(
            self.start_ms,
            self.end_ms,
            self.lookback_ms,
            span,
            data_bounds,
            false,
        )
    }

    #[cfg(test)]
    fn next_ticks(self) -> impl FnMut() -> Result<Option<i64>, StorageError> {
        let mut tick = self.start_ms;
        move || {
            let next = tick.checked_add(self.step_ms).filter(|t| *t <= self.end_ms);
            if let Some(time) = next {
                tick = time;
            }
            Ok(next)
        }
    }

    fn validate(self) -> Result<(), StorageError> {
        if self.start_ms > self.end_ms || self.step_ms <= 0 || self.lookback_ms < 0 {
            return Err(StorageError::Invalid("invalid selector schedule"));
        }
        Ok(())
    }
}

/// Direct clock functions visit each stored series at a tick before advancing the query clock.
pub(crate) struct ClockMember<S: SeriesSource> {
    reader: SeriesReader<S>,
    lookback_ms: i64,
    latest: Option<ClockPoint>,
    next_sample_ms: Option<i64>,
    exhausted: bool,
}

struct ClockPoint {
    time_ms: i64,
    start_time_ms: i64,
    lookback_ms: i64,
    used: bool,
    _sample: statistics::OwnedSamples,
}

pub(crate) fn open_clock_member<'a, S: Series>(
    series: &'a S,
    bounds: TimeBounds,
    schedule: SelectorSchedule,
    control: &Control,
    account: &'a QueryAccounting,
) -> Result<ClockMember<CursorSource<S::Vector<'a>>>, ExecutionError> {
    schedule.validate()?;
    Ok(ClockMember::at(
        open_cursor(series, bounds, control, account)?,
        schedule.lookback_ms,
    ))
}

fn within_lookback(time_ms: i64, tick: i64, lookback_ms: i64) -> bool {
    tick == time_ms
        || tick
            .checked_sub(time_ms)
            .is_some_and(|age| age > 0 && age < lookback_ms)
}

fn clock_sample(time_ms: i64, start_time_ms: i64) -> SampleRef<'static> {
    SampleRef {
        time_ms,
        start_time_ms,
        value: crate::model::value::SampleValueRef::Float(0.0),
    }
}

#[derive(Default)]
struct ClockProjection;
impl crate::eval::instant_select::Projector for ClockProjection {
    type Value = ();
    type Error = ExecutionError;
    fn project(
        &mut self,
        _value: crate::model::value::SampleValueRef<'_>,
        _control: &Control,
        _account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        Ok(())
    }
}

impl<S: SeriesSource> ClockMember<S> {
    pub(crate) fn at(reader: SeriesReader<S>, lookback_ms: i64) -> Self {
        Self {
            reader,
            lookback_ms,
            latest: None,
            next_sample_ms: None,
            exhausted: false,
        }
    }

    /// A fixed lookup can fall outside its offset storage span. Its scheduled seek still observes
    /// the initial page and needs EOF when the lookup lies past the stored endpoint.
    pub(crate) fn fixed_point(
        mut self,
        tick: i64,
        span: SelectorSpan,
        row: &mut Row,
    ) -> Result<Option<SampleRef<'static>>, ExecutionError> {
        let control = row.control;
        let account = row.account;
        let _observation = control.observe(account);
        let window = crate::eval::instant_select::InstantWindow::for_selector(
            tick,
            tick,
            self.lookback_ms,
            span,
            self.reader.bounds,
            true,
        );
        let selected = crate::eval::series::visit_selected_row(
            &mut self.reader,
            window,
            row,
            &mut ClockProjection,
        )?;
        Ok(selected.map(|(time, start, ())| clock_sample(time, start)))
    }

    pub(crate) fn sync_resources(&mut self) {
        self.reader.sync_resources();
    }

    pub(crate) fn visit(
        &mut self,
        tick: i64,
        row: &mut Row,
        mut emit: impl FnMut(i64, SampleRef<'_>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let control = row.control;
        let account = row.account;
        let _observation = control.observe(account);
        let bounds = self.reader.bounds;
        if tick >= bounds.start_ms
            && !self.exhausted
            && self.next_sample_ms.is_none_or(|next| tick >= next)
        {
            let through = tick.min(bounds.end_ms);
            while let Some(point) = self.reader.next_until(through, row)? {
                let sample = point.sample;
                self.latest = None;
                let lookback_ms = self
                    .lookback_ms
                    .max(i64::from(point.rollup_interval_s) * 1000);
                if !sample.value.is_stale() && within_lookback(sample.time_ms, tick, lookback_ms) {
                    // A direct clock consumes one sample and never inspects its buckets.
                    self.latest = Some(ClockPoint {
                        time_ms: sample.time_ms,
                        start_time_ms: sample.start_time_ms,
                        lookback_ms,
                        used: false,
                        _sample: statistics::OwnedSamples::new(account, 1),
                    });
                }
                if sample.time_ms == through {
                    // An exact hit completes this tick without acquiring a successor that cannot be used.
                    break;
                }
            }
            let endpoint = self.reader.endpoint();
            self.next_sample_ms = endpoint.next_sample_ms;
            self.exhausted = endpoint.exhausted;
            self.reader.release(through.saturating_add(1), row)?;
        }
        row.work(1);
        if let Some(point) = &mut self.latest {
            if within_lookback(point.time_ms, tick, point.lookback_ms) {
                if !point.used {
                    row.samples_read(1);
                    point.used = true;
                }
                emit(tick, clock_sample(point.time_ms, point.start_time_ms), 1)?;
            } else {
                self.latest = None;
            }
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::eval::series::{Point, Row, checked_point};
    use crate::{
        base::accounting::EngineAccounting,
        eval::series::computed_floats,
        histogram::{IntegerHistogram, Span},
        model::value::{STALE_NAN_BITS, Sample, SampleValue, SampleValueRef},
        plan::rules::EvaluationError,
        storage::{CursorNext, Interrupted, ProviderResources},
        testing::test_storage::{GeneratedSeries, counter},
    };
    use std::{
        cell::{Cell, RefCell},
        sync::atomic::Ordering,
    };

    fn bounds(start_ms: i64, end_ms: i64) -> TimeBounds {
        TimeBounds { start_ms, end_ms }
    }

    #[test]
    fn projected_smoothing_uses_the_retained_lower_endpoint_for_reset_inference() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut row = Row::new(&control, &account);
        let series = GeneratedSeries::new(3, 1, |index| {
            let count = [10.0, 8.0, 4.0][index];
            Sample {
                time_ms: 3_000 + i64::try_from(index).unwrap() * 1_000,
                value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                    count,
                    zero_count: count,
                    ..Default::default()
                }),
                ..counter(index)
            }
        });
        let input = crate::functions::range::extended::smooth_input(
            5_000,
            1_000_000_000,
            Some(bounds(3_000, 6_000)),
        );
        let result = smooth_once(&series, input, true, &mut row).unwrap();
        let Some(OwnedValue::Histogram(histogram)) = result.value.as_ref() else {
            panic!("expected exact native result");
        };
        // The 4s point is decoder history outside (4s,6s]. Its count of 8
        // makes the drop to 4 at 5s a reset, even though 5s is the only member.
        assert_eq!(
            histogram.as_ref().reset_hint,
            crate::histogram::COUNTER_RESET
        );
        assert_eq!(histogram.as_ref().count, 4.0);
        drop(result);
        account.snapshot().assert_memory_released();
    }

    fn schedule(start_ms: i64, end_ms: i64, step_ms: i64, lookback_ms: i64) -> SelectorSchedule {
        SelectorSchedule {
            start_ms,
            end_ms,
            step_ms,
            lookback_ms,
        }
    }

    fn scan_series(
        series: &GeneratedSeries,
        bounds: TimeBounds,
        schedule: SelectorSchedule,
        control: &Control,
        account: &QueryAccounting,
        mut emit: impl FnMut(i64, SampleRef<'_>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        scan_projected(
            open_cursor(series, bounds, control, account)?,
            schedule,
            series.native_selector_span(),
            false,
            control,
            account,
            |tick, point, units| emit(tick, point.as_ref(), units),
        )
    }

    fn scan_computed<S: SeriesSource>(
        schedule: SelectorSchedule,
        control: &Control,
        account: &QueryAccounting,
        open: impl FnOnce() -> Result<SeriesReader<S>, StorageError>,
        mut emit: impl FnMut(i64, SampleRef<'_>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        scan_projected(
            open()?,
            schedule,
            SelectorSpan::default(),
            false,
            control,
            account,
            |tick, point, units| emit(tick, point.as_ref(), units),
        )
    }

    fn float_bits(sample: SampleRef<'_>) -> (i64, i64, u64) {
        let SampleValueRef::Float(value) = sample.value else {
            panic!("expected a float");
        };
        (sample.time_ms, sample.start_time_ms, value.to_bits())
    }

    #[test]
    fn lookback_excludes_its_left_edge_and_includes_exact_matches() {
        for page_size in [1, 17, 1024] {
            let series = GeneratedSeries::new(3, page_size, counter);
            for (tick, age, expected) in [
                (1500, 500, None),
                (1500, 501, Some(1000)),
                (2000, 0, Some(2000)),
            ] {
                let account = EngineAccounting::default().query();
                let mut selected = Vec::new();
                scan_series(
                    &series,
                    bounds(999, 3000),
                    schedule(tick, tick, 1, age),
                    &Control::default(),
                    &account,
                    |at, point, units| {
                        assert_eq!((at, units), (tick, 1));
                        selected.push(point.time_ms);
                        Ok(())
                    },
                )
                .unwrap();
                assert_eq!(selected, Vec::from_iter(expected));
                // The row charges each point it accesses, a predecessor the lookback then excludes too.
                assert_eq!(account.snapshot().statistics.samples.samples_read, 1);
                account.snapshot().assert_memory_released();
            }
            assert_eq!(series.counters.opened.load(Ordering::Relaxed), 3);
            assert_eq!(series.counters.closed.load(Ordering::Relaxed), 3);
        }
    }

    struct TierSource<'a> {
        pages: &'a [Sample],
        intervals: &'a [u32],
        releases: &'a RefCell<Vec<i64>>,
        next_at: i64,
        replay_at: i64,
    }

    impl SeriesSource for TierSource<'_> {
        type Owner = crate::storage::TrackResources;
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }

        fn next_point(
            &mut self,
            bounds: TimeBounds,
            _row: &mut Row,
        ) -> Result<CursorNext<'_>, ExecutionError> {
            let index = self
                .pages
                .partition_point(|page| page.time_ms < self.next_at);
            let Some(page) = self.pages.get(index) else {
                return Ok(CursorNext::End);
            };
            if page.time_ms > bounds.end_ms {
                return Ok(CursorNext::BeforeNext);
            }
            self.next_at = page.time_ms.saturating_add(1);
            Ok(CursorNext::Point(Point {
                sample: page.as_ref(),
                rollup_interval_s: self.intervals[index],
            }))
        }

        fn release(&mut self, from_ms: i64, _: &mut Row) -> Result<(), ExecutionError> {
            // Record the inclusive release boundary that this exclusive lower bound replaces.
            self.releases.borrow_mut().push(from_ms.saturating_sub(1));
            self.next_at = from_ms;
            self.replay_at = from_ms;
            Ok(())
        }

        fn window(&mut self, first_ms: i64, _: &mut Row) -> Result<(), ExecutionError> {
            self.replay_at = first_ms;
            Ok(())
        }

        fn window_next(
            &mut self,
            until_ms: i64,
            _: &mut Row,
        ) -> Result<CursorNext<'_>, ExecutionError> {
            let index = self
                .pages
                .partition_point(|page| page.time_ms < self.replay_at);
            let Some(page) = self.pages.get(index) else {
                return Ok(CursorNext::End);
            };
            if page.time_ms > until_ms {
                return Ok(CursorNext::End);
            }
            self.replay_at = page.time_ms.saturating_add(1);
            Ok(CursorNext::Point(Point {
                sample: page.as_ref(),
                rollup_interval_s: self.intervals[index],
            }))
        }
    }

    #[test]
    fn the_newest_sample_owns_its_rollup_lookback() {
        let account = EngineAccounting::default().query();
        let pages = [counter(0), counter(1)];
        let intervals = [3600, 1];
        let releases = RefCell::new(Vec::new());
        let reader = SeriesReader::new(
            TierSource {
                pages: &pages,
                intervals: &intervals,
                releases: &releases,
                next_at: 999,
                replay_at: 999,
            },
            bounds(999, 3500),
            &account,
        )
        .unwrap();
        let mut selected = Vec::new();
        scan_projected(
            reader,
            schedule(1500, 3500, 500, 300),
            SelectorSpan {
                first_ms: 999,
                widest_ms: 3_600_000,
            },
            false,
            &Control::default(),
            &account,
            |tick, point, units| {
                selected.push((tick, point.as_ref().time_ms, units));
                Ok(())
            },
        )
        .unwrap();
        assert_eq!(
            selected,
            [(1500, 1000, 1), (2000, 2000, 1), (2500, 2000, 1)]
        );
        // The row charges each access; the point at 2000 is accessed again for the lookup at 2500.
        assert_eq!(account.snapshot().statistics.samples.samples_read, 3);
        assert_eq!(*releases.borrow(), [1000, 2000, 3500]);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn stale_values_clear_predecessors_and_late_samples_do_not_fill_gaps() {
        const NAN_BITS: u64 = 0xfff8_0000_0000_1234;
        fn sample(index: usize) -> Sample {
            let (time_ms, value) = match index {
                0 => (1000, SampleValue::Float(-0.0)),
                1 => (2000, SampleValue::Float(f64::from_bits(STALE_NAN_BITS))),
                2 => (3000, SampleValue::Float(f64::from_bits(NAN_BITS))),
                3 => (
                    5000,
                    SampleValue::IntegerHistogram(IntegerHistogram {
                        sum: f64::from_bits(STALE_NAN_BITS),
                        ..Default::default()
                    }),
                ),
                4 => (7000, SampleValue::Float(9.0)),
                _ => (11_000, SampleValue::Float(42.0)),
            };
            Sample {
                time_ms,
                start_time_ms: 71,
                value,
            }
        }
        for page_size in [1, 17, 1024] {
            let series = GeneratedSeries::new(6, page_size, sample);
            let account = EngineAccounting::default().query();
            let mut selected = Vec::new();
            scan_series(
                &series,
                bounds(0, 8000),
                schedule(0, 8000, 1000, 2100),
                &Control::default(),
                &account,
                |tick, point, units| {
                    assert_eq!(units, 1);
                    selected.push((tick, float_bits(point)));
                    Ok(())
                },
            )
            .unwrap();
            assert_eq!(
                selected,
                [
                    (1000, (1000, 71, (-0.0f64).to_bits())),
                    (3000, (3000, 71, NAN_BITS)),
                    (4000, (3000, 71, NAN_BITS)),
                    (7000, (7000, 71, 9.0f64.to_bits())),
                    (8000, (7000, 71, 9.0f64.to_bits())),
                ]
            );
            let observed = account.snapshot();
            // The row charges each access of a live point; one walk accesses a point again for each
            // later lookup it still serves.
            assert_eq!(observed.statistics.samples.samples_read, 6);
            assert_eq!(observed.samples_fetched, 5);
            observed.assert_memory_released();
        }
    }

    struct ComputedSamples<'a> {
        samples: &'a [Sample],
        replay: usize,
    }

    impl SeriesSource for ComputedSamples<'_> {
        type Owner = crate::storage::TrackResources;
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }

        fn next_point(
            &mut self,
            bounds: TimeBounds,
            _row: &mut Row,
        ) -> Result<CursorNext<'_>, ExecutionError> {
            let index = self
                .samples
                .partition_point(|sample| sample.time_ms < bounds.start_ms);
            let Some(sample) = self.samples.get(index) else {
                return Ok(CursorNext::End);
            };
            if sample.time_ms > bounds.end_ms {
                return Ok(CursorNext::BeforeNext);
            }
            Ok(CursorNext::Point(checked_point(sample.as_ref(), 0)?))
        }

        fn release(&mut self, _: i64, _: &mut Row) -> Result<(), ExecutionError> {
            Ok(())
        }

        fn window(&mut self, first_ms: i64, _: &mut Row) -> Result<(), ExecutionError> {
            self.replay = self
                .samples
                .partition_point(|sample| sample.time_ms < first_ms);
            Ok(())
        }

        fn window_next(
            &mut self,
            until_ms: i64,
            _: &mut Row,
        ) -> Result<CursorNext<'_>, ExecutionError> {
            let Some(sample) = self.samples.get(self.replay) else {
                return Ok(CursorNext::End);
            };
            if sample.time_ms > until_ms {
                return Ok(CursorNext::End);
            }
            self.replay += 1;
            Ok(CursorNext::Point(checked_point(sample.as_ref(), 0)?))
        }
    }

    #[test]
    fn computed_histograms_preserve_provenance_and_lease_one_candidate() {
        let histograms: Vec<_> = (1..=4)
            .map(|index| Sample {
                time_ms: index * 2,
                start_time_ms: 81,
                value: SampleValue::IntegerHistogram(IntegerHistogram {
                    count: index as u64 + 2,
                    sum: index as f64,
                    positive_spans: Some(vec![Span {
                        offset: 0,
                        length: 2,
                    }]),
                    positive_buckets: Some(vec![1, index]),
                    ..Default::default()
                }),
            })
            .collect();
        let account = EngineAccounting::default().query();
        let reader = SeriesReader::new(
            ComputedSamples {
                samples: &histograms,
                replay: 0,
            },
            bounds(1, 10),
            &account,
        )
        .unwrap();
        let weight = statistics::weight(histograms[0].as_ref().value);
        let mut selected = Vec::new();
        scan_computed(
            schedule(2, 10, 1, 2),
            &Control::default(),
            &account,
            || Ok(reader),
            |tick, sample, units| {
                let SampleValueRef::FloatHistogram(histogram) = sample.value else {
                    panic!("expected an owned float histogram view");
                };
                assert_eq!(units, weight);
                assert_eq!(sample.start_time_ms, 81);
                assert_eq!(histogram.sum, (tick / 2) as f64);
                assert_eq!(
                    histogram.positive_buckets,
                    Some(&[1.0, (1 + tick / 2) as f64][..])
                );
                selected.push((tick, sample.time_ms, histogram.count as i64));
                Ok(())
            },
        )
        .unwrap();
        assert_eq!(
            selected,
            [
                (2, 2, 3),
                (3, 2, 3),
                (4, 4, 4),
                (5, 4, 4),
                (6, 6, 5),
                (7, 6, 5),
                (8, 8, 6),
                (9, 8, 6)
            ]
        );
        let observed = account.snapshot();
        // Each histogram is accessed at its own tick and again as the predecessor of the next one.
        assert_eq!(observed.statistics.samples.samples_read, 8 * weight);
        assert_eq!(observed.statistics.samples.peak_samples, weight);
        assert_eq!(observed.samples_fetched, 0);
        observed.assert_memory_released();
    }

    #[test]
    fn terminal_errors_and_callback_cancellation_release_the_reader_and_candidate() {
        fn histogram(_: usize) -> Sample {
            Sample {
                time_ms: 1000,
                start_time_ms: 81,
                value: SampleValue::IntegerHistogram(IntegerHistogram {
                    count: 3,
                    ..Default::default()
                }),
            }
        }
        for cancel in [false, true] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let mut series = GeneratedSeries::new(1, 1, histogram);
            series.fail_terminal = !cancel;
            let mut ticks = Vec::new();
            let result = scan_series(
                &series,
                bounds(0, 1500),
                schedule(1000, 1500, 500, 1000),
                &control,
                &account,
                |tick, _, _| {
                    ticks.push(tick);
                    if cancel {
                        control.cancellation.cancel();
                    }
                    Ok(())
                },
            );
            if cancel {
                assert!(matches!(
                    result,
                    Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                        Interrupted::Cancelled
                    )))
                ));
                // The row polls at each delivered point, not between two lookups of one walk: the final
                // lookup is published before the cancellation is seen.
                assert_eq!(ticks, [1000, 1500]);
            } else {
                assert!(matches!(
                    result,
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Provider(_)
                    )))
                ));
                // Only the earlier exact tick can be staged before the terminal provider error.
                assert_eq!(ticks, [1000]);
            }
            drop(result);
            assert_eq!(series.counters.closed.load(Ordering::Relaxed), 1);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn stored_exact_endpoint_never_seeks_or_polls_the_successor() {
        const COUNT: usize = 33;
        let last = (COUNT as i64) * 1000;
        for page_size in [1, 17, 1024] {
            let mut series = GeneratedSeries::new(COUNT, page_size, counter);
            series.seek_index = Some(|_| panic!("a consuming selector requested a seek"));
            series.fail_page = Some(COUNT.div_ceil(page_size));
            let account = EngineAccounting::default().query();
            let mut seen = 0;
            scan_series(
                &series,
                bounds(0, last + 500),
                schedule(1000, last, 1000, 1000),
                &Control::default(),
                &account,
                |tick, point, units| {
                    let expected = counter(seen);
                    assert_eq!((tick, units), (expected.time_ms, 1));
                    assert_eq!(float_bits(point), float_bits(expected.as_ref()));
                    seen += 1;
                    Ok(())
                },
            )
            .unwrap();
            assert_eq!(seen, COUNT);
            assert_eq!(account.snapshot().samples_fetched, COUNT as u64);
            assert_eq!(series.counters.closed.load(Ordering::Relaxed), 1);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn computed_selector_keeps_the_same_peak_for_short_and_long_inputs() {
        const STEP: i64 = 60_000;
        let peaks = [4, 32_768].map(|count| {
            let account = EngineAccounting::default().query();
            let last = count * STEP;
            let input = bounds(0, last + STEP);
            let mut seen = 0;
            scan_computed(
                schedule(STEP, last, STEP, 0),
                &Control::default(),
                &account,
                || {
                    let mut index = 1;
                    computed_floats(input, 1, &account, move |span, _, emit| {
                        while index <= count + 1 {
                            let time = index * STEP;
                            index += 1;
                            if (span.start_ms..=span.end_ms).contains(&time) {
                                emit(time, time - 71, index as f64 - 1.0)?;
                                break;
                            }
                        }
                        Ok(())
                    })
                },
                |tick, point, units| {
                    seen += 1;
                    assert_eq!((tick, units), (seen * STEP, 1));
                    assert_eq!(
                        float_bits(point),
                        (tick, tick - 71, (seen as f64).to_bits())
                    );
                    Ok(())
                },
            )
            .unwrap();
            assert_eq!(seen, count);
            let observed = account.snapshot();
            assert_eq!(observed.statistics.samples.samples_read, count as u64);
            observed.assert_memory_released();
            (
                observed.statistics.samples.peak_samples,
                observed.memory[MemoryKind::Workspace as usize].peak,
            )
        });
        let fixed_slot = std::mem::size_of::<crate::functions::range::float::Point>() as u64;
        // The retained ring slot and the selector's owned projection coexist at each tick.
        assert_eq!(peaks, [(2, fixed_slot); 2]);
    }

    #[test]
    fn computed_selector_requires_successful_production_at_the_endpoint() {
        for (tick, failed, expected) in [
            (1000, false, Some(1000)),
            (1500, false, Some(1000)),
            (1000, true, None),
            (1500, true, None),
        ] {
            let account = EngineAccounting::default().query();
            let input = bounds(0, 2000);
            let mut seen = Vec::new();
            let result = scan_computed(
                schedule(tick, tick, 1, 501),
                &Control::default(),
                &account,
                || {
                    let mut produced = false;
                    computed_floats(input, 1, &account, move |_, _, emit| {
                        if !produced {
                            produced = true;
                            emit(1000, 71, -0.0)?;
                        }
                        if failed {
                            return Err(StorageError::Invalid("computed terminal failure").into());
                        }
                        Ok(())
                    })
                },
                |at, point, units| {
                    assert_eq!((at, units), (tick, 1));
                    assert_eq!(float_bits(point), (1000, 71, (-0.0f64).to_bits()));
                    seen.push(point.time_ms);
                    Ok(())
                },
            );
            if failed {
                assert!(matches!(
                    result,
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Invalid("computed terminal failure")
                    )))
                ));
            } else {
                result.unwrap();
            }
            assert_eq!(seen, Vec::from_iter(expected));
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn computed_selector_stops_its_producer_on_callback_cancellation() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let input = bounds(1000, 3000);
        let produced = Cell::new(0);
        let produced_count = &produced;
        let mut seen = Vec::new();
        let result = scan_computed(
            schedule(1000, 3000, 1000, 1000),
            &control,
            &account,
            || {
                let mut next = 1000;
                computed_floats(input, 1, &account, move |span, _, emit| {
                    if next <= 3000 {
                        let time = next;
                        next += 1000;
                        if (span.start_ms..=span.end_ms).contains(&time) {
                            produced_count.set(produced_count.get() + 1);
                            emit(time, 71, time as f64)?;
                        }
                    }
                    Ok(())
                })
            },
            |tick, _, _| {
                seen.push(tick);
                control.cancellation.cancel();
                Ok(())
            },
        );
        assert!(matches!(
            result,
            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                Interrupted::Cancelled
            )))
        ));
        assert_eq!(seen, [1000]);
        // The row polls at the next delivered point, so the producer makes one more before it stops.
        assert_eq!(produced.get(), 2);
        account.snapshot().assert_memory_released();
    }
}
