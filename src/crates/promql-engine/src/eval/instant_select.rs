// SPDX-License-Identifier: GPL-3.0-or-later
// Prefix replay derives from pinned MemoizedSeriesIterator and vectorSelectorSingle; see NOTICE.
use crate::{
    base::accounting::QueryAccounting,
    model::value::{SampleRef, SampleValueRef},
    storage::{Control, CursorAction, Interrupted, SelectorSpan, StorageError, TimeBounds},
};

#[derive(Clone, Copy)]
pub(crate) struct InstantWindow {
    pub(crate) lookup_ms: i64,
    pub(crate) lookback_ms: i64,
    pub(crate) delta_ms: i64,
    pub(crate) data_bounds: TimeBounds,
    pub(crate) unit_weight: bool,
}
impl InstantWindow {
    pub(crate) fn for_selector(
        lookup_ms: i64,
        lookback_ms: i64,
        span: SelectorSpan,
        data_bounds: TimeBounds,
        source_clock: bool,
    ) -> Self {
        Self {
            lookup_ms,
            lookback_ms,
            delta_ms: span
                .scan_width(lookback_ms)
                .wrapping_sub(i64::from(source_clock)),
            data_bounds,
            unit_weight: source_clock,
        }
    }

    #[cfg(test)]
    pub(crate) fn single(lookup_ms: i64, lookback_ms: i64, data_bounds: TimeBounds) -> Self {
        Self {
            lookup_ms,
            lookback_ms,
            delta_ms: lookback_ms,
            data_bounds,
            unit_weight: false,
        }
    }
}

pub(crate) struct SelectedPoint<T>(Point<T>);

pub(crate) struct ResumePoint<T> {
    value: T,
    time_ms: i64,
    units: u64,
    interval_ms: i64,
}
impl<T> ResumePoint<T> {
    fn from_selected(point: SelectedPoint<T>) -> Self {
        let Point {
            time_ms,
            value,
            units,
            interval_ms,
            ..
        } = point.0;
        Self {
            value,
            time_ms,
            units,
            interval_ms,
        }
    }
    fn into_point(self) -> Point<T> {
        Point {
            time_ms: self.time_ms,
            start_time_ms: 0,
            stale: false,
            value: self.value,
            units: self.units,
            interval_ms: self.interval_ms,
        }
    }
    pub(crate) fn parts(&self) -> (i64, i64, &T) {
        (self.time_ms, 0, &self.value)
    }
    pub(crate) fn into_value(self) -> T {
        self.value
    }
    pub(crate) fn units(&self) -> u64 {
        self.units
    }
}

pub(crate) struct ProjectedSeed<T> {
    point: Option<ResumePoint<T>>,
    last_time_ms: i64,
    seek_on_resume: bool,
}
impl<T> ProjectedSeed<T> {
    pub(crate) fn selected(&self) -> Option<&ResumePoint<T>> {
        self.point.as_ref()
    }
    /// Move the selected value into a tick vector while retaining resume metadata.
    pub(crate) fn take_selected(&mut self) -> Option<ResumePoint<T>> {
        self.point.take()
    }
    pub(crate) fn restore_selected(&mut self, point: ResumePoint<T>) {
        debug_assert!(self.point.is_none());
        self.point = Some(point);
    }
}

struct ScheduledOutcome<T> {
    selected: Option<SelectedPoint<T>>,
    last_time_ms: i64,
    seek_on_resume: bool,
}

struct Seed<T> {
    lookup_ms: i64,
    value: ProjectedSeed<T>,
}

type Selected<T> = Option<(i64, i64, T)>;

/// Drive the reference selector's logical Next, forward Seek and Stop operations.
pub(crate) trait ScheduledInput<E> {
    fn walk(
        self,
        bounds: TimeBounds,
        seek: Option<i64>,
        control: &Control,
        account: &QueryAccounting,
        visit: impl for<'a> FnMut(SampleRef<'a>, i64) -> Result<CursorAction, E>,
    ) -> Result<std::ops::ControlFlow<()>, E>;
}

pub(crate) trait Projector {
    /// Statistics decoders can change state even when the current future point is not elected.
    const ACCESS_UNSELECTED: bool = true;
    type Value;
    type Error: From<StorageError> + From<Interrupted>;
    fn moved(&mut self) {}
    fn clear(&mut self) {}
    fn sample_units(&self, _: &Self::Value, source: SampleValueRef<'_>) -> u64 {
        crate::base::statistics::weight(source)
    }
    fn project(
        &mut self,
        value: SampleValueRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self::Value, Self::Error>;
    fn project_with(
        &mut self,
        value: SampleValueRef<'_>,
        work: crate::histogram::work::HistogramWork<'_>,
    ) -> Result<Self::Value, Self::Error> {
        self.project(value, work.control(), work.account())
    }
}
impl<P: Projector> Projector for &mut P {
    const ACCESS_UNSELECTED: bool = P::ACCESS_UNSELECTED;
    type Value = P::Value;
    type Error = P::Error;
    fn moved(&mut self) {
        (**self).moved();
    }
    fn clear(&mut self) {
        (**self).clear();
    }
    fn sample_units(&self, value: &Self::Value, source: SampleValueRef<'_>) -> u64 {
        (**self).sample_units(value, source)
    }
    fn project(
        &mut self,
        value: SampleValueRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self::Value, Self::Error> {
        (**self).project(value, control, account)
    }
    fn project_with(
        &mut self,
        value: SampleValueRef<'_>,
        work: crate::histogram::work::HistogramWork<'_>,
    ) -> Result<Self::Value, Self::Error> {
        (**self).project_with(value, work)
    }
}
pub(crate) struct Plain<F>(pub(crate) F);
impl<T, E, F> Projector for Plain<F>
where
    E: From<StorageError> + From<Interrupted>,
    F: FnMut(SampleValueRef<'_>) -> Result<T, E>,
{
    type Value = T;
    type Error = E;
    fn project(
        &mut self,
        value: SampleValueRef<'_>,
        _: &Control,
        _: &QueryAccounting,
    ) -> Result<T, E> {
        self.0(value)
    }
}
struct Point<T> {
    time_ms: i64,
    start_time_ms: i64,
    stale: bool,
    value: T,
    units: u64,
    interval_ms: i64,
}
impl<T> Point<T> {
    fn valid_ref(&self, lookup_ms: i64, window: InstantWindow) -> Option<&Self> {
        let lookback_ms = window.lookback_ms.max(self.interval_ms);
        (self.time_ms != i64::MIN
            && self.time_ms > lookup_ms.wrapping_sub(lookback_ms)
            && !self.stale)
            .then_some(self)
    }
    fn valid(self, lookup_ms: i64, window: InstantWindow) -> Option<Self> {
        self.valid_ref(lookup_ms, window).is_some().then_some(self)
    }
    fn tuple(self) -> (i64, i64, T) {
        (self.time_ms, self.start_time_ms, self.value)
    }
}
fn access_with<P: Projector>(
    projector: &mut P,
    sample: SampleRef<'_>,
    interval_ms: i64,
    work: crate::histogram::work::HistogramWork<'_>,
    unit_weight: bool,
) -> Result<Point<P::Value>, P::Error> {
    let value = projector.project_with(sample.value, work)?;
    let units = if unit_weight {
        1
    } else {
        projector.sample_units(&value, sample.value)
    };
    Ok(Point {
        time_ms: sample.time_ms,
        start_time_ms: sample.start_time_ms,
        stale: sample.value.is_stale(),
        value,
        units,
        interval_ms,
    })
}

trait ScheduleRow {
    fn check(&self, control: &Control, cancellation_only: bool) -> Result<(), Interrupted>;
    fn work(&self, account: &QueryAccounting, amount: u64);
    fn access<P: Projector>(
        &self,
        projector: &mut P,
        sample: SampleRef<'_>,
        interval_ms: i64,
        control: &Control,
        account: &QueryAccounting,
        unit_weight: bool,
    ) -> Result<Point<P::Value>, P::Error>;
}

impl ScheduleRow for crate::eval::series::Row<'_> {
    // The walk owns the checks: each delivered point checks as it is read, and a lookup
    // that re-uses its held point checks once (`eval/series/scheduled.rs`). A check here
    // would repeat them.
    fn check(&self, _control: &Control, _cancellation_only: bool) -> Result<(), Interrupted> {
        Ok(())
    }
    fn work(&self, _account: &QueryAccounting, amount: u64) {
        self.work(amount);
    }
    fn access<P: Projector>(
        &self,
        projector: &mut P,
        sample: SampleRef<'_>,
        interval_ms: i64,
        _control: &Control,
        _account: &QueryAccounting,
        unit_weight: bool,
    ) -> Result<Point<P::Value>, P::Error> {
        let point = access_with(
            projector,
            sample,
            interval_ms,
            crate::histogram::work::HistogramWork::streaming(self),
            unit_weight,
        )?;
        if !point.stale {
            self.samples_read(point.units);
        }
        Ok(point)
    }
}

#[allow(clippy::too_many_arguments)]
pub(crate) fn visit_once_with<P: Projector>(
    series: impl ScheduledInput<P::Error>,
    window: InstantWindow,
    row: &crate::eval::series::Row,
    projector: &mut P,
    seed: Option<(i64, ProjectedSeed<P::Value>)>,
) -> Result<ProjectedSeed<P::Value>, P::Error> {
    scheduled(
        series,
        window,
        row.control,
        row.account,
        row,
        projector,
        seed.map(|(lookup_ms, seed)| Seed {
            lookup_ms,
            value: seed,
        }),
    )
    .map(|outcome| ProjectedSeed {
        point: outcome.selected.map(ResumePoint::from_selected),
        last_time_ms: outcome.last_time_ms,
        seek_on_resume: outcome.seek_on_resume,
    })
}

#[allow(clippy::too_many_arguments)]
pub(crate) fn visit_selected_with<P: Projector>(
    series: impl ScheduledInput<P::Error>,
    window: InstantWindow,
    row: &crate::eval::series::Row,
    projector: &mut P,
) -> Result<Selected<P::Value>, P::Error> {
    scheduled(
        series,
        window,
        row.control,
        row.account,
        row,
        projector,
        None,
    )
    .map(|outcome| outcome.selected.map(|point| point.0.tuple()))
}

/// One lookup at `window.lookup_ms`; a seed resumes the walk where the previous lookup of the same reader paused.
#[allow(clippy::too_many_arguments)]
fn scheduled<P: Projector, R: ScheduleRow>(
    series: impl ScheduledInput<P::Error>,
    window: InstantWindow,
    control: &Control,
    account: &QueryAccounting,
    schedule_row: &R,
    mut projector: P,
    seed: Option<Seed<P::Value>>,
) -> Result<ScheduledOutcome<P::Value>, P::Error> {
    let lookup_ms = window.lookup_ms;
    let mut last_time = i64::MIN;
    let mut previous = None::<Point<P::Value>>;
    let mut selected = None;
    let mut initial = true;
    let mut initial_seek = None;
    let bounds = if let Some(seed) = seed {
        schedule_row.check(control, false)?;
        let bounds = if window.delta_ms < 0 || seed.lookup_ms >= window.lookup_ms {
            None
        } else {
            seed.lookup_ms.checked_add(1).map(|next| TimeBounds {
                start_ms: window.data_bounds.start_ms.max(next),
                end_ms: window.data_bounds.end_ms,
            })
        }
        .ok_or(StorageError::Invalid("invalid instant continuation bounds"))?;
        // The completed prior lookup owns the predecessor and its physical pause position.
        let state = seed.value;
        last_time = state.last_time_ms;
        if state.seek_on_resume {
            let lower = lookup_ms.wrapping_sub(window.delta_ms);
            if lower > last_time {
                schedule_row.check(control, false)?;
                schedule_row.work(account, 1);
                initial_seek = Some(lower);
            }
        }
        initial = false;
        previous = state.point.map(ResumePoint::into_point);
        if initial_seek.is_some() {
            previous = None;
            projector.clear();
        }
        bounds
    } else {
        window.data_bounds
    };
    let outcome = series.walk(
        bounds,
        initial_seek,
        control,
        account,
        |sample, interval_ms| {
            projector.moved();
            if !initial {
                last_time = sample.time_ms;
            }
            initial = false;
            schedule_row.check(control, true)?;
            schedule_row.work(account, 1);
            let lower = lookup_ms.wrapping_sub(window.delta_ms);
            if lower > last_time {
                previous = None;
                if lower > sample.time_ms {
                    projector.clear();
                    return Ok(CursorAction::Seek(lower));
                }
                last_time = sample.time_ms;
            }
            if last_time < lookup_ms {
                // Release the old buffer before projecting its replacement.
                previous = None;
                previous = Some(schedule_row.access(
                    &mut projector,
                    sample,
                    interval_ms,
                    control,
                    account,
                    window.unit_weight,
                )?);
                return Ok(CursorAction::Next);
            }
            let future = sample.time_ms > lookup_ms;
            let current = if future && !P::ACCESS_UNSELECTED {
                None
            } else {
                if !future && !P::ACCESS_UNSELECTED {
                    // This point supersedes the predecessor.
                    drop(previous.take());
                }
                Some(schedule_row.access(
                    &mut projector,
                    sample,
                    interval_ms,
                    control,
                    account,
                    window.unit_weight,
                )?)
            };
            selected = if future {
                previous
                    .take()
                    .and_then(|point| point.valid(lookup_ms, window))
            } else {
                current.filter(|point| !point.stale)
            };
            Ok(CursorAction::Stop)
        },
    )?;
    if outcome.is_continue() {
        // Successful EOF preserves the memoized predecessor; errors never reach fallback.
        schedule_row.check(control, false)?;
        schedule_row.work(account, 1);
        selected = previous
            .take()
            .and_then(|point| point.valid(lookup_ms, window));
    }
    Ok(ScheduledOutcome {
        selected: selected.map(SelectedPoint),
        last_time_ms: last_time,
        seek_on_resume: outcome.is_break(),
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::samples::{Sample, SampleValue};
    use crate::{
        base::accounting::{EngineAccounting, MemoryKind},
        eval::execution::ExecutionError,
        histogram::FloatHistogram,
        model::result::OwnedValue,
        model::value::STALE_NAN_BITS,
        storage::Interrupted,
        testing::test_storage::{GeneratedSeries, counter, interrupt_after_units},
    };
    use std::sync::atomic::Ordering;

    fn bounds(end_ms: i64) -> TimeBounds {
        TimeBounds {
            start_ms: 0,
            end_ms,
        }
    }

    #[test]
    fn grouped_resume_point_preserves_only_required_state() {
        let point = Point {
            time_ms: 17,
            start_time_ms: 99,
            stale: false,
            value: 23_u64,
            units: 3,
            interval_ms: 500,
        };
        let resume = ResumePoint::from_selected(SelectedPoint(point));
        assert_eq!(resume.parts(), (17, 0, &23));
        assert_eq!(resume.units(), 3);
        assert_eq!(resume.interval_ms, 500);
        let restored = resume.into_point();
        assert_eq!(restored.time_ms, 17);
        assert_eq!(restored.start_time_ms, 0);
        assert!(!restored.stale);
        assert_eq!(restored.value, 23);
        assert_eq!(restored.units, 3);
        assert_eq!(restored.interval_ms, 500);
    }
    /// One lookup through the product's input and row (`eval/series/scheduled.rs`).
    fn select<T>(
        series: &GeneratedSeries,
        window: InstantWindow,
        control: &Control,
        account: &QueryAccounting,
        project: impl FnMut(SampleValueRef<'_>) -> Result<T, ExecutionError>,
    ) -> Result<Selected<T>, StorageError> {
        crate::eval::series::select_scheduled(series, window, control, account, Plain(project))
    }
    fn owned(
        series: &GeneratedSeries,
        lookup_ms: i64,
        lookback_ms: i64,
        data_bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<(i64, i64, OwnedValue)>, StorageError> {
        select(
            series,
            InstantWindow::single(lookup_ms, lookback_ms, data_bounds),
            control,
            account,
            |value| {
                Ok(OwnedValue::copy_from_checked(
                    value,
                    control,
                    account,
                    MemoryKind::Workspace,
                )?)
            },
        )
    }
    fn assert_closed(series: &GeneratedSeries, account: &QueryAccounting) {
        assert_eq!(series.counters.active.load(Ordering::Relaxed), 0);
        assert_eq!(
            series.counters.opened.load(Ordering::Relaxed),
            series.counters.closed.load(Ordering::Relaxed)
        );
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn exclusive_lookback_and_available_bounds_do_not_select_future_points() {
        for page_size in [1, 17, 1024] {
            let account = EngineAccounting::default().query();
            let series = GeneratedSeries::new(20, page_size, counter);
            let control = Control::default();
            for (lookup, lookback, available, expected) in [
                (1500, 500, bounds(20_000), None),
                (1500, 501, bounds(20_000), Some((1000, 1.0))),
                (2000, 1, bounds(20_000), Some((2000, 2.0))),
                (20_000, 20_000, bounds(2999), Some((2000, 2.0))),
                (20_000, 10_000, bounds(2999), None),
            ] {
                let actual = owned(&series, lookup, lookback, available, &control, &account)
                    .unwrap()
                    .map(|(time, _, value)| {
                        let OwnedValue::Float(value) = value else {
                            panic!("expected float")
                        };
                        (time, value)
                    });
                assert_eq!(actual, expected);
            }
            assert_closed(&series, &account);
        }
    }

    fn mixed(index: usize) -> Sample {
        let value = match index {
            0 => SampleValue::FloatHistogram(FloatHistogram::default()),
            1 => SampleValue::Float(4.0),
            2 => SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            3 => SampleValue::FloatHistogram(FloatHistogram {
                sum: f64::from_bits(STALE_NAN_BITS),
                ..FloatHistogram::default()
            }),
            _ => SampleValue::Float(f64::from_bits(0xfff8_0000_0000_1234)),
        };
        Sample {
            time_ms: 1000 * (index as i64 + 1),
            start_time_ms: 71,
            value,
        }
    }

    #[test]
    fn stale_points_clear_prior_values_and_histograms_can_be_projected_without_copying() {
        for page_size in [1, 17, 1024] {
            let account = EngineAccounting::default().query();
            let series = GeneratedSeries::new(5, page_size, mixed);
            let control = Control::default();
            for (lookup, expected) in [
                (1000, Some((1000, 71, true))),
                (2000, Some((2000, 71, false))),
                (3000, None),
                (4000, None),
                (5000, Some((5000, 71, false))),
            ] {
                let actual = select(
                    &series,
                    InstantWindow::single(lookup, 10_000, bounds(5000)),
                    &control,
                    &account,
                    |value| {
                        assert_eq!(
                            account.snapshot().memory[MemoryKind::Workspace as usize].current,
                            0
                        );
                        Ok(!matches!(value, SampleValueRef::Float(_)))
                    },
                )
                .unwrap();
                assert_eq!(actual, expected);
            }
            let (_, _, value) = owned(&series, 5000, 10_000, bounds(5000), &control, &account)
                .unwrap()
                .unwrap();
            let OwnedValue::Float(value) = value else {
                panic!("expected float")
            };
            assert_eq!(value.to_bits(), 0xfff8_0000_0000_1234);
            assert_closed(&series, &account);
        }
    }

    fn histogram(index: usize) -> Sample {
        Sample {
            time_ms: index as i64,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                positive_buckets: Some(vec![index as f64; 64].into()),
                ..FloatHistogram::default()
            }),
        }
    }

    #[test]
    fn replacing_owned_histograms_retains_a_constant_number_of_projections() {
        for page_size in [1, 17, 1024] {
            let account = EngineAccounting::default().query();
            let series = GeneratedSeries::new(100, page_size, histogram);
            let mut retained_size = 0;
            let control = Control::default();
            let selected = select(
                &series,
                InstantWindow::single(99, 100, bounds(99)),
                &control,
                &account,
                |value| {
                    let before = account.snapshot().memory[MemoryKind::Workspace as usize].current;
                    assert!(before <= retained_size);
                    let value = OwnedValue::copy_from_checked(
                        value,
                        &control,
                        &account,
                        MemoryKind::Workspace,
                    )?;
                    retained_size =
                        account.snapshot().memory[MemoryKind::Workspace as usize].current - before;
                    Ok(value)
                },
            )
            .unwrap()
            .unwrap();
            assert!(matches!(selected.2, OwnedValue::Histogram(_)));
            let memory = account.snapshot().memory[MemoryKind::Workspace as usize];
            assert!(memory.current > 0);
            drop(selected);
            assert_closed(&series, &account);
        }
    }

    #[test]
    fn retained_peaks_are_independent_of_history_length() {
        for page_size in [1, 17, 1024] {
            let mut previous = None;
            for count in [2048, 100_000] {
                let account = EngineAccounting::default().query();
                let series = GeneratedSeries::new(count, page_size, counter);
                let end = count as i64 * 1000;
                let selected = owned(
                    &series,
                    end,
                    end,
                    bounds(end),
                    &Control::default(),
                    &account,
                )
                .unwrap()
                .unwrap();
                assert_eq!(selected.0, end);
                drop(selected);
                assert_eq!(series.counters.peak.load(Ordering::Relaxed), 1);
                let observations = account.snapshot();
                let peaks = [
                    MemoryKind::Workspace,
                    MemoryKind::ProviderHeld,
                    MemoryKind::BorrowedView,
                ]
                .map(|kind| observations.memory[kind as usize].peak);
                if let Some(previous) = previous {
                    assert_eq!(peaks, previous);
                }
                previous = Some(peaks);
                assert_closed(&series, &account);
            }
        }
    }

    #[test]
    fn page_failure_and_mid_read_cancellation_release_projection_and_cursor() {
        for cancelled in [false, true] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let mut series = GeneratedSeries::new(10_000, 17, histogram);
            if !cancelled {
                series.fail_page = Some(3);
            }
            let (result, _) = interrupt_after_units(&control, 8192, || {
                owned(&series, 10_000, 10_001, bounds(10_000), &control, &account)
            });
            if cancelled {
                assert!(matches!(
                    result,
                    Err(StorageError::Interrupted(Interrupted::Cancelled))
                ));
            } else {
                assert!(matches!(result, Err(StorageError::Provider(_))));
            }
            drop(result);
            assert!(series.counters.next_calls.load(Ordering::Relaxed) > 1);
            assert_closed(&series, &account);
        }
    }

    #[test]
    fn exact_endpoint_does_not_read_an_armed_terminal_failure() {
        for page_size in [1, 17, 1024] {
            let account = EngineAccounting::default().query();
            let mut series = GeneratedSeries::new(1, page_size, counter);
            series.fail_page = Some(1);
            let selected = owned(
                &series,
                1000,
                1000,
                bounds(2000),
                &Control::default(),
                &account,
            )
            .unwrap()
            .unwrap();
            let OwnedValue::Float(value) = selected.2 else {
                panic!("expected the exact endpoint float")
            };
            assert_eq!((selected.0, selected.1, value), (1000, 0, 1.0));
            assert_eq!(series.counters.next_calls.load(Ordering::Relaxed), 1);
            assert_closed(&series, &account);
        }
    }

    #[test]
    fn required_future_and_eof_failures_precede_predecessor_fallback() {
        for count in [1, 2] {
            let account = EngineAccounting::default().query();
            let mut series = GeneratedSeries::new(count, 1, counter);
            series.fail_page = Some(1);
            let result = owned(
                &series,
                1500,
                2000,
                bounds(2000),
                &Control::default(),
                &account,
            );
            let Err(StorageError::Provider(bytes)) = result else {
                panic!("a required raw read error must precede the eligible predecessor")
            };
            assert_eq!(&*bytes, b"injected page failure");
            assert_eq!(series.counters.next_calls.load(Ordering::Relaxed), 2);
            drop(bytes);
            assert_closed(&series, &account);
        }
    }

    #[test]
    fn cancellation_inside_one_large_histogram_projection_releases_every_owner() {
        fn large_histogram(_: usize) -> Sample {
            Sample {
                time_ms: 0,
                start_time_ms: 0,
                value: SampleValue::FloatHistogram(FloatHistogram {
                    positive_buckets: Some(vec![1.0; 100_000].into()),
                    ..FloatHistogram::default()
                }),
            }
        }
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let series = GeneratedSeries::new(1, 1, large_histogram);
        let (result, _) = interrupt_after_units(&control, 8192, || {
            owned(&series, 0, 1000, bounds(1000), &control, &account)
        });
        assert!(matches!(
            result,
            Err(StorageError::Interrupted(Interrupted::Cancelled))
        ));
        let work = account.snapshot().work;
        assert!((8192..100_000).contains(&work));
        assert_eq!(series.counters.next_calls.load(Ordering::Relaxed), 1);
        drop(result);
        assert_closed(&series, &account);
    }
}
