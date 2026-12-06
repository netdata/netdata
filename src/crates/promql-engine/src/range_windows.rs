// SPDX-License-Identifier: GPL-3.0-or-later
//! State owned by one chronological range function.
use crate::{
    accounting::{AccountedBox, AccountedVec, AllocationContext, MemoryKind, QueryAccounting},
    evaluator::EvaluationError,
    execution::ExecutionError,
    matrix_reader::window_value,
    range_float::Point,
    range_reduce::{FoldError, FoldKind, Previous},
    range_rolling::{RollingOperator, WindowSchedule, WindowWork, Windows},
    statistics::{OwnedSamples, weight},
    storage::{Control, ControlStride, Interrupted, StorageError, TimeBounds},
    value::{SampleRef, SampleValueRef},
};
#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum WindowOperator {
    Rolling(RollingOperator),
    #[cfg(any(test, feature = "qualification"))]
    SmoothedSelector,
    Count,
    Present,
    Last,
    Select(FoldKind),
    Transitions {
        kind: FoldKind,
        start_timestamps: bool,
        histogram_resets: bool,
        anchored: bool,
    },
    Instant {
        counter: bool,
        start_timestamps: bool,
    },
}

// Each occupied window records its first stream position and the operator's initial state.
pub(crate) struct OccupiedWindows<T> {
    active: AccountedVec<(i64, u64, T)>,
    position: u64,
    next: i64,
}

impl<T: Copy> OccupiedWindows<T> {
    fn new(first: i64, account: &QueryAccounting) -> Self {
        Self {
            active: AccountedVec::new(account, MemoryKind::Workspace),
            position: 0,
            next: first,
        }
    }
    fn open_for_sample(
        &mut self,
        time: i64,
        last: i64,
        schedule: WindowSchedule,
        initial: T,
        control: &Control,
        work: &mut WindowWork,
    ) -> Result<(), Interrupted> {
        self.open_at_position(time, last, schedule, initial, control, work)?;
        self.position += u64::from(!self.active.is_empty());
        Ok(())
    }

    fn open_at_position(
        &mut self,
        time: i64,
        last: i64,
        schedule: WindowSchedule,
        initial: T,
        control: &Control,
        work: &mut WindowWork,
    ) -> Result<(), Interrupted> {
        schedule.open_for_sample(time, &mut self.next, last, control, |end| {
            self.active
                .push_with_capacity_hint((end, self.position, initial), schedule.max_windows);
        })?;
        work.max_windows = work.max_windows.max(self.active.len() as u64);
        Ok(())
    }
    #[allow(clippy::too_many_arguments)]
    fn select(
        &mut self,
        kind: FoldKind,
        candidate: T,
        value_of: impl Fn(T) -> f64,
        time: i64,
        last: i64,
        schedule: WindowSchedule,
        control: &Control,
        captures: &mut OwnedSamples,
        work: &mut WindowWork,
    ) -> Result<(), Interrupted> {
        if kind != FoldKind::First {
            let mut stride = ControlStride::new(control);
            let next = value_of(candidate);
            for (_, _, current) in self.active.iter_mut() {
                stride.tick()?;
                if kind.replaces_extremum(value_of(*current), next) {
                    *current = candidate;
                }
            }
        }
        let opened = self.open_for_sample(time, last, schedule, candidate, control, work);
        captures.resize(self.active.len() as u64);
        opened?;
        if kind != FoldKind::First {
            work.folds = work.folds.saturating_add(self.active.len() as u64);
        }
        Ok(())
    }
    fn tail_len(&self, limit: u64) -> u64 {
        self.active
            .first()
            .map_or(0, |(_, before, _)| (self.position - before).min(limit))
    }
    fn finish_before(
        &mut self,
        time: i64,
        control: &Control,
        mut emit: impl FnMut(i64, T, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let expired = self.active.partition_point(|(end, _, _)| *end < time);
        for (end, before, value) in self.active.drain(..expired) {
            control.check()?;
            emit(end, value, self.position - before)?;
        }
        Ok(())
    }
}

pub(crate) struct WeightedWindows<T = ()> {
    windows: OccupiedWindows<(u128, T)>,
    units: u128,
}

impl<T: Copy> WeightedWindows<T> {
    fn new(first: i64, account: &QueryAccounting) -> Self {
        Self {
            windows: OccupiedWindows::new(first, account),
            units: 0,
        }
    }

    fn receive_with(
        &mut self,
        sample: SampleRef<'_>,
        last: i64,
        schedule: WindowSchedule,
        initial: T,
        control: &Control,
        work: &mut WindowWork,
    ) -> Result<(), Interrupted> {
        self.windows.open_for_sample(
            sample.time_ms,
            last,
            schedule,
            (self.units, initial),
            control,
            work,
        )?;
        if let Some(&(end, _, _)) = self.windows.active.first() {
            // Overlapping windows retain the histogram representation from its first admission.
            self.units += u128::from(weight(window_value(sample.value, sample.time_ms, end)));
        }
        Ok(())
    }

    fn drain_states_before(
        &mut self,
        time: i64,
    ) -> impl ExactSizeIterator<Item = (i64, u64, u128, T)> + '_ {
        let expired = self
            .windows
            .active
            .partition_point(|(end, _, _)| *end < time);
        let seen = self.windows.position;
        let units = self.units;
        self.windows
            .active
            .drain(..expired)
            .map(move |(end, start, (before, state))| (end, seen - start, units - before, state))
    }
}

impl WeightedWindows {
    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        last: i64,
        schedule: WindowSchedule,
        control: &Control,
        work: &mut WindowWork,
    ) -> Result<(), Interrupted> {
        self.receive_with(sample, last, schedule, (), control, work)
    }

    fn drain_before(&mut self, time: i64) -> impl ExactSizeIterator<Item = (i64, u64, u128)> + '_ {
        self.drain_states_before(time)
            .map(|(end, count, units, ())| (end, count, units))
    }
}

pub(crate) enum FloatWindows {
    Rolling(Windows, RollingOperator),
    #[cfg(any(test, feature = "qualification"))]
    SmoothedSelector {
        windows: OccupiedWindows<Option<f64>>,
        previous: Option<(i64, f64)>,
    },
    Counts {
        windows: WeightedWindows,
        present: bool,
    },
    Last {
        windows: OccupiedWindows<()>,
        latest: f64,
    },
    Select {
        windows: OccupiedWindows<f64>,
        kind: FoldKind,
    },
    TimestampExtremum {
        windows: OccupiedWindows<(f64, i64)>,
        kind: FoldKind,
    },
    FirstTimestamp(WeightedWindows<i64>),
    LastTimestamp {
        windows: WeightedWindows,
        latest_float: Option<i64>,
        latest_histogram: Option<i64>,
    },
    Transitions {
        windows: OccupiedWindows<u128>,
        previous: Option<Previous>,
        failure: Option<AccountedBox<StorageError>>,
        units: u128,
        kind: FoldKind,
        start_timestamps: bool,
        histogram_resets: bool,
        anchored: bool,
    },
    Instant {
        windows: OccupiedWindows<()>,
        tail: [Point; 2],
        counter: bool,
        start_timestamps: bool,
    },
}

impl WindowOperator {
    pub(crate) fn open(self, first: i64, account: &QueryAccounting) -> FloatWindows {
        match self {
            Self::Rolling(kind) => FloatWindows::Rolling(Windows::new(account), kind),
            #[cfg(any(test, feature = "qualification"))]
            Self::SmoothedSelector => FloatWindows::SmoothedSelector {
                windows: OccupiedWindows::new(first, account),
                previous: None,
            },
            Self::Count | Self::Present => FloatWindows::Counts {
                windows: WeightedWindows::new(first, account),
                present: self == Self::Present,
            },
            Self::Last => FloatWindows::Last {
                windows: OccupiedWindows::new(first, account),
                latest: 0.,
            },
            Self::Select(FoldKind::TsFirst) => {
                FloatWindows::FirstTimestamp(WeightedWindows::new(first, account))
            }
            Self::Select(FoldKind::TsLast) => FloatWindows::LastTimestamp {
                windows: WeightedWindows::new(first, account),
                latest_float: None,
                latest_histogram: None,
            },
            Self::Select(kind @ (FoldKind::TsMin | FoldKind::TsMax)) => {
                FloatWindows::TimestampExtremum {
                    windows: OccupiedWindows::new(first, account),
                    kind,
                }
            }
            Self::Select(kind) => FloatWindows::Select {
                windows: OccupiedWindows::new(first, account),
                kind,
            },
            Self::Transitions {
                kind,
                start_timestamps,
                histogram_resets,
                anchored,
            } => FloatWindows::Transitions {
                windows: OccupiedWindows::new(first, account),
                previous: None,
                failure: None,
                units: 0,
                kind,
                start_timestamps,
                histogram_resets,
                anchored,
            },
            Self::Instant {
                counter,
                start_timestamps,
            } => FloatWindows::Instant {
                windows: OccupiedWindows::new(first, account),
                tail: [Point::default(); 2],
                counter,
                start_timestamps,
            },
        }
    }
}

impl FloatWindows {
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn receive(
        &mut self,
        sample: &SampleRef<'_>,
        ticks: TimeBounds,
        schedule: WindowSchedule,
        control: &Control,
        captures: &mut OwnedSamples,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        if sample.value.is_stale() {
            return Ok(());
        }
        let time = sample.time_ms;
        let last = ticks.end_ms;
        match (self, sample.value) {
            #[cfg(any(test, feature = "qualification"))]
            (Self::SmoothedSelector { windows, previous }, SampleValueRef::Float(value)) => {
                windows.open_for_sample(time, last, schedule, None, control, work)?;
                if windows.active.is_empty() {
                    return Ok(());
                }
                let lookback = schedule.width / 2;
                let first = previous.map_or(0, |(t, _)| {
                    windows
                        .active
                        .partition_point(|(end, _, _)| end - lookback <= t)
                });
                let mut stride = ControlStride::new(control);
                // This float is the first right neighbor for every center crossed since the last float.
                for (end, _, result) in &mut windows.active[first..] {
                    let center = *end - lookback;
                    if center > time {
                        break;
                    }
                    stride.tick()?;
                    let left = previous.filter(|(t, _)| *t > *end - schedule.width);
                    *result = crate::range_extended::smooth_float(center, left, time, value);
                    if result.is_some() {
                        captures.add(1);
                    }
                    work.folds = work.folds.saturating_add(1);
                }
                if previous.is_none() {
                    captures.add(1);
                }
                *previous = Some((time, value));
            }
            (Self::Rolling(w, kind), SampleValueRef::Float(value)) => {
                let enabled = matches!(
                    kind,
                    RollingOperator::Extrapolated {
                        start_timestamps: true,
                        ..
                    }
                );
                w.receive(
                    Point::from_sample(*sample, value, enabled),
                    ticks,
                    schedule,
                    *kind,
                    control,
                    captures,
                    work,
                )?
            }
            (Self::Counts { windows, .. }, _) => {
                windows.receive(*sample, last, schedule, control, work)?
            }
            (Self::Last { windows, latest }, SampleValueRef::Float(value)) => {
                windows.open_for_sample(time, last, schedule, (), control, work)?;
                *latest = value;
                captures.resize(windows.tail_len(1));
            }
            (
                Self::Instant {
                    windows,
                    tail,
                    start_timestamps,
                    ..
                },
                SampleValueRef::Float(value),
            ) => {
                windows.open_for_sample(time, last, schedule, (), control, work)?;
                if !windows.active.is_empty() {
                    tail[0] = tail[1];
                    tail[1] = Point::from_sample(*sample, value, *start_timestamps);
                }
                captures.resize(windows.tail_len(2));
            }
            (Self::Select { windows, kind }, SampleValueRef::Float(value)) => {
                windows.select(
                    *kind,
                    value,
                    |v| v,
                    time,
                    last,
                    schedule,
                    control,
                    captures,
                    work,
                )?;
            }
            (Self::TimestampExtremum { windows, kind }, SampleValueRef::Float(value)) => {
                windows.select(
                    *kind,
                    (value, time),
                    |p| p.0,
                    time,
                    last,
                    schedule,
                    control,
                    captures,
                    work,
                )?;
            }
            (Self::FirstTimestamp(windows), _) => {
                windows.receive_with(*sample, last, schedule, time, control, work)?;
            }
            (
                Self::LastTimestamp {
                    windows,
                    latest_float,
                    latest_histogram,
                },
                value,
            ) => {
                windows.receive(*sample, last, schedule, control, work)?;
                if time <= last {
                    if matches!(value, SampleValueRef::Float(_)) {
                        *latest_float = Some(time);
                    } else {
                        *latest_histogram = Some(time);
                    }
                }
            }
            (
                Self::Transitions {
                    windows,
                    previous,
                    failure,
                    units,
                    kind,
                    start_timestamps,
                    histogram_resets,
                    anchored,
                },
                value,
            ) if *kind == FoldKind::Changes
                || *histogram_resets
                || matches!(value, SampleValueRef::Float(_)) =>
            {
                if time > last {
                    return Ok(());
                }
                let end = match windows.active.first() {
                    Some((end, _, _)) => *end,
                    None if windows.next <= last => crate::range_rolling::first_window_tick(
                        time,
                        windows.next,
                        last,
                        schedule.step_ms,
                    ),
                    None => return Ok(()),
                };
                if time <= end - schedule.width {
                    return Ok(());
                }
                let value = window_value(value, time, end);
                let previous_time = previous.as_ref().map(Previous::time_ms);
                let before_pair = windows.position;
                if failure.is_none() {
                    if *anchored
                        && (time <= end - schedule.range_ns / 1_000_000
                            || previous_time.is_some_and(|p| p <= end - schedule.width))
                    {
                        // No tick can use this incoming pair. Keep the current sample as the new anchor.
                        *previous = None;
                    }
                    if previous.is_some() {
                        work.folds = work.folds.saturating_add(1);
                    }
                    match Previous::advance(
                        previous,
                        SampleRef { value, ..*sample },
                        *kind,
                        *start_timestamps,
                        control,
                        captures.accounting(),
                    ) {
                        Ok(changed) => windows.position += u64::from(changed),
                        // The reference finishes acquiring this window before evaluating its pairs.
                        Err(FoldError::Storage(error @ StorageError::Runtime { .. })) => {
                            *previous = None;
                            *failure = Some(AccountedBox::new(
                                error,
                                &AllocationContext::new(
                                    captures.accounting(),
                                    MemoryKind::Workspace,
                                ),
                            ));
                        }
                        Err(error) => return Err(crate::range_step::fold_error(error).into()),
                    }
                }
                // Ordinary windows exclude the pair entering their first member.
                windows.open_at_position(time, last, schedule, *units, control, work)?;
                if *anchored && failure.is_none() {
                    let width = schedule.range_ns / 1_000_000;
                    // Settle-before-receive keeps each open tick at or after this sample.
                    // The preceding live point identifies the prefix already holding an interior member.
                    let first = previous_time.map_or(0, |p| {
                        windows
                            .active
                            .partition_point(|(tick, _, _)| p > tick - width)
                    });
                    let mut stride = ControlStride::new(control);
                    for (tick, baseline, _) in &mut windows.active[first..] {
                        if time <= *tick - width {
                            break;
                        }
                        stride.tick()?;
                        *baseline = if previous_time.is_some_and(|p| p > *tick - schedule.width) {
                            before_pair
                        } else {
                            windows.position
                        };
                    }
                }
                *units += u128::from(weight(value));
            }
            _ => {
                return Err(
                    EvaluationError::Unsupported("streaming range needs a float series").into(),
                );
            }
        }
        Ok(())
    }

    pub(crate) fn finish_before(
        &mut self,
        time: i64,
        schedule: WindowSchedule,
        control: &Control,
        captures: &mut OwnedSamples,
        emit: &mut impl FnMut(i64, Option<f64>, u64, bool) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        match self {
            Self::Rolling(w, kind) => {
                w.finish_before(time, schedule, *kind, control, captures, emit)
            }
            Self::Counts { windows, present } => {
                for (end, count, units) in windows.drain_before(time) {
                    control.check()?;
                    let value = if *present { 1. } else { count as f64 };
                    emit(
                        end,
                        Some(value),
                        report_units(units, captures.accounting()),
                        false,
                    )?;
                }
                Ok(())
            }
            Self::Last { windows, latest } => {
                windows.finish_before(time, control, |end, (), count| {
                    emit(end, Some(*latest), count, false)
                })?;
                captures.resize(windows.tail_len(1));
                Ok(())
            }
            Self::Instant {
                windows,
                tail,
                counter,
                ..
            } => {
                // All windows closing before the next input share their last two present samples.
                windows.finish_before(time, control, |end, (), count| {
                    let value = if count >= 2 {
                        tail[0].instant_value(tail[1], *counter)
                    } else {
                        None
                    };
                    emit(end, value, count, false)
                })?;
                captures.resize(windows.tail_len(2));
                Ok(())
            }
            #[cfg(any(test, feature = "qualification"))]
            Self::SmoothedSelector { windows, previous } => {
                windows.finish_before(time, control, |end, result, count| {
                    let center = end - schedule.width / 2;
                    let carried =
                        previous.filter(|(t, _)| *t <= center && *t > end - schedule.width);
                    emit(
                        end,
                        result.or_else(|| carried.map(|(_, v)| v)),
                        count,
                        false,
                    )?;
                    if result.is_some() {
                        captures.resize(captures.units() - 1);
                    }
                    Ok(())
                })?;
                if windows.active.is_empty() {
                    *previous = None;
                    captures.resize(0);
                }
                Ok(())
            }
            Self::FirstTimestamp(windows) => {
                for (end, _, units, first) in windows.drain_states_before(time) {
                    control.check()?;
                    emit(
                        end,
                        Some(first as f64 / 1000.0),
                        report_units(units, captures.accounting()),
                        false,
                    )?;
                }
                Ok(())
            }
            Self::LastTimestamp {
                windows,
                latest_float,
                latest_histogram,
            } => {
                for (end, _, units) in windows.drain_before(time) {
                    control.check()?;
                    // Settle-before-receive bounds both timestamps above by this window's end.
                    let lower = end - schedule.width;
                    let value = crate::range_reduce::last_timestamp_seconds(
                        latest_float.filter(|t| *t > lower),
                        latest_histogram.filter(|t| *t > lower),
                    );
                    emit(
                        end,
                        Some(value),
                        report_units(units, captures.accounting()),
                        false,
                    )?;
                }
                Ok(())
            }
            Self::TimestampExtremum { windows, .. } => {
                windows.finish_before(time, control, |end, (_, selected), count| {
                    emit(end, Some(selected as f64 / 1000.0), count, false)?;
                    captures.resize(captures.units() - 1);
                    Ok(())
                })
            }
            Self::Select { windows, .. } => {
                windows.finish_before(time, control, |end, value, count| {
                    emit(end, Some(value), count, false)?;
                    captures.resize(captures.units() - 1);
                    Ok(())
                })
            }
            Self::Transitions {
                windows,
                previous,
                failure,
                units,
                anchored,
                ..
            } => {
                windows.finish_before(time, control, |end, before_units, transitions| {
                    if let Some(error) = failure.take() {
                        return Err(error.into_inner().into());
                    }
                    let productive = !*anchored
                        || previous
                            .as_ref()
                            .is_some_and(|p| p.time_ms() > end - schedule.range_ns / 1_000_000);
                    emit(
                        end,
                        productive.then_some(transitions as i64 as f64),
                        report_units(*units - before_units, captures.accounting()),
                        false,
                    )
                })?;
                if windows.active.is_empty() {
                    *previous = None;
                }
                Ok(())
            }
        }
    }

    pub(crate) fn read_units(&self, account: &QueryAccounting) -> u64 {
        match self {
            Self::Rolling(w, _) => w.seen,
            #[cfg(any(test, feature = "qualification"))]
            Self::SmoothedSelector { windows, .. } => windows.position,
            Self::Counts { windows, .. } | Self::LastTimestamp { windows, .. } => {
                report_units(windows.units, account)
            }
            Self::FirstTimestamp(windows) => report_units(windows.units, account),
            Self::TimestampExtremum { windows, .. } => windows.position,
            Self::Last { windows, .. } | Self::Instant { windows, .. } => windows.position,
            Self::Select { windows, .. } => windows.position,
            Self::Transitions { units, .. } => report_units(*units, account),
        }
    }
}

// Subtract wide stream positions before narrowing so a later short window keeps its own weight.
fn report_units(units: u128, account: &QueryAccounting) -> u64 {
    u64::try_from(units).unwrap_or_else(|_| {
        account.statistics_overflow();
        u64::MAX
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{accounting::EngineAccounting, value::SampleValueRef};

    #[test]
    fn only_a_timestamp_extremum_retains_its_sample_time() {
        fn payload<T>(_: &OccupiedWindows<T>) -> usize {
            std::mem::size_of::<T>()
        }
        let account = EngineAccounting::default().query();
        let ordinary = WindowOperator::Select(FoldKind::Min).open(0, &account);
        let timed = WindowOperator::Select(FoldKind::TsMin).open(0, &account);
        let FloatWindows::Select { windows, .. } = &ordinary else {
            unreachable!()
        };
        assert_eq!(payload(windows), std::mem::size_of::<f64>());
        let FloatWindows::TimestampExtremum { windows, .. } = &timed else {
            unreachable!()
        };
        assert_eq!(payload(windows), std::mem::size_of::<(f64, i64)>());
    }

    #[test]
    fn changes_compares_the_histogram_kept_when_each_sample_first_enters_a_window() {
        use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};
        let histogram = FloatHistogram {
            schema: CUSTOM_BUCKETS_SCHEMA,
            count: 3.,
            sum: 3.,
            zero_count: -0.0,
            positive_spans: Some(
                vec![Span {
                    offset: 0,
                    length: 2,
                }]
                .into(),
            ),
            positive_buckets: Some(vec![2., 1.].into()),
            custom_values: Some(vec![1., 2.].into()),
            ..Default::default()
        };
        let schedule = WindowSchedule {
            width: 3000,
            step_ms: 1000,
            range_ns: 3_000_000_000,
            max_windows: 3,
        };
        let control = Control::default();
        for (first, changed) in [(2000, 1.), (1900, 0.)] {
            let account = EngineAccounting::default().query();
            let mut captures = OwnedSamples::new(&account, 0);
            let mut windows = WindowOperator::Transitions {
                kind: FoldKind::Changes,
                start_timestamps: false,
                histogram_resets: false,
                anchored: false,
            }
            .open(2000, &account);
            let mut ticks = Vec::new();
            let mut emit = |end, value: Option<f64>, units, _| {
                ticks.push((end, value.unwrap(), units));
                Ok(())
            };
            for time_ms in [first, 2500] {
                windows
                    .finish_before(time_ms, schedule, &control, &mut captures, &mut emit)
                    .unwrap();
                let sample = SampleRef {
                    time_ms,
                    start_time_ms: 0,
                    value: SampleValueRef::FloatHistogram(histogram.as_ref()),
                };
                windows
                    .receive(
                        &sample,
                        TimeBounds {
                            start_ms: 2000,
                            end_ms: 5000,
                        },
                        schedule,
                        &control,
                        &mut captures,
                        &mut WindowWork::default(),
                    )
                    .unwrap();
            }
            windows
                .finish_before(5001, schedule, &control, &mut captures, &mut emit)
                .unwrap();
            assert_eq!(
                ticks,
                [
                    (2000, 0., 13),
                    (3000, changed, 26),
                    (4000, changed, 26),
                    (5000, 0., 13)
                ]
            );
            assert_eq!(windows.read_units(&account), 26);
            assert_eq!(account.current_samples(), 0);
            drop(windows);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn anchored_resets_skip_comparisons_between_discarded_histogram_anchors() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let schedule = WindowSchedule {
            step_ms: 1000,
            width: 6000,
            range_ns: 2_000_000_000,
            max_windows: 6,
        };
        let ticks = TimeBounds {
            start_ms: 6000,
            end_ms: 6000,
        };
        let mut windows = WindowOperator::Transitions {
            kind: FoldKind::Resets,
            start_timestamps: false,
            histogram_resets: true,
            anchored: true,
        }
        .open(6000, &account);
        let mut captures = OwnedSamples::new(&account, 0);
        let mut work = WindowWork::default();
        let mut units = 0;
        for (time_ms, count) in [(1000, 9.), (3000, 5.), (5000, 2.)] {
            let h = crate::histogram::FloatHistogram {
                count,
                ..Default::default()
            };
            let value = SampleValueRef::FloatHistogram(h.as_ref());
            units += weight(value);
            windows
                .receive(
                    &SampleRef {
                        time_ms,
                        start_time_ms: 0,
                        value,
                    },
                    ticks,
                    schedule,
                    &control,
                    &mut captures,
                    &mut work,
                )
                .unwrap();
            assert_eq!(work.folds, u64::from(time_ms == 5000));
        }
        let mut points = Vec::new();
        windows
            .finish_before(
                6001,
                schedule,
                &control,
                &mut captures,
                &mut |_, v, n, _| {
                    points.push((v, n));
                    Ok(())
                },
            )
            .unwrap();
        assert_eq!(points, [(Some(1.), units)]);
        drop((windows, captures));
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn a_checked_reset_error_surfaces_when_the_first_affected_window_completes() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let schedule = WindowSchedule {
            step_ms: 1000,
            width: 3000,
            range_ns: 3_000_000_000,
            max_windows: 3,
        };
        let mut captures = OwnedSamples::new(&account, 0);
        let mut windows = WindowOperator::Transitions {
            kind: FoldKind::Resets,
            start_timestamps: false,
            histogram_resets: true,
            anchored: false,
        }
        .open(2000, &account);
        let mut work = WindowWork::default();
        for time_ms in [1000, 1500] {
            windows
                .receive(
                    &SampleRef {
                        time_ms,
                        start_time_ms: 0,
                        value: SampleValueRef::Float(1.),
                    },
                    TimeBounds {
                        start_ms: 2000,
                        end_ms: 3000,
                    },
                    schedule,
                    &control,
                    &mut captures,
                    &mut work,
                )
                .unwrap();
        }
        // Model the checked comparison of the two present points without depending on a codec.
        let FloatWindows::Transitions {
            previous, failure, ..
        } = &mut windows
        else {
            unreachable!()
        };
        *previous = None;
        *failure = Some(AccountedBox::new(
            StorageError::Runtime {
                wrapped: false,
                message: b"modeled reset comparison".to_vec().into(),
            }
            .accounted(&account),
            &AllocationContext::new(&account, MemoryKind::Workspace),
        ));
        let mut emit = |_, _, _, _| panic!("the failed window published a point");
        windows
            .finish_before(2000, schedule, &control, &mut captures, &mut emit)
            .unwrap();
        let result = windows.finish_before(2001, schedule, &control, &mut captures, &mut emit);
        assert!(matches!(&result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Runtime {
                wrapped: false, message,
            }))) if &message[..] == b"modeled reset comparison"));
        drop((result, windows, captures));
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn a_start_timestamp_reset_belongs_only_to_windows_containing_both_endpoints() {
        let control = Control::default();
        let schedule = WindowSchedule {
            width: 3000,
            step_ms: 1000,
            range_ns: 3_000_000_000,
            max_windows: 3,
        };
        for (kind, start_timestamps, reset) in [
            (FoldKind::Changes, false, 0.),
            (FoldKind::Resets, false, 0.),
            (FoldKind::Resets, true, 1.),
        ] {
            let account = EngineAccounting::default().query();
            let mut captures = OwnedSamples::new(&account, 0);
            let mut windows = WindowOperator::Transitions {
                kind,
                start_timestamps,
                histogram_resets: false,
                anchored: false,
            }
            .open(2000, &account);
            let mut work = WindowWork::default();
            let mut actual = Vec::new();
            let mut emit = |end, value: Option<f64>, count, _| {
                actual.push((end, value.unwrap(), count));
                Ok(())
            };
            for (time_ms, start_time_ms) in [(1000, 200), (2000, 500), (3000, 2500), (8000, 0)] {
                windows
                    .finish_before(time_ms, schedule, &control, &mut captures, &mut emit)
                    .unwrap();
                if time_ms == 8000 {
                    assert_eq!(account.current_samples(), 0);
                }
                let sample = SampleRef {
                    time_ms,
                    start_time_ms,
                    value: SampleValueRef::Float(4.),
                };
                windows
                    .receive(
                        &sample,
                        TimeBounds {
                            start_ms: 2000,
                            end_ms: 9000,
                        },
                        schedule,
                        &control,
                        &mut captures,
                        &mut work,
                    )
                    .unwrap();
                assert_eq!(account.current_samples(), 1);
            }
            windows
                .finish_before(9001, schedule, &control, &mut captures, &mut emit)
                .unwrap();
            assert_eq!(
                actual,
                [
                    (2000, 0., 2),
                    (3000, reset, 3),
                    (4000, reset, 2),
                    (5000, 0., 1),
                    (8000, 0., 1),
                    (9000, 0., 1)
                ]
            );
            assert_eq!(account.current_samples(), 0);
            assert_eq!(work.max_windows, 3);
            drop(windows);
            account.snapshot().assert_memory_released();
        }
    }
}
