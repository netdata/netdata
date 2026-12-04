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
#[cfg(any(test, feature = "qualification"))]
use crate::{
    annotations::AnnotationKind,
    range_rates::{InstantPoint, RateOutput},
    range_reduce::SelectedEndpoint,
    range_step::Output,
    result::OwnedValue,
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

#[cfg(any(test, feature = "qualification"))]
pub(crate) struct HistogramMemberships {
    memberships: WeightedWindows,
    // The newest histogram supplies the time and source start of every active singleton.
    latest: (i64, i64),
    // The statistics iterator may infer the opening sample's hint from outside this window.
    first_hints: Option<AccountedBox<AccountedVec<u8>>>,
}

#[cfg(any(test, feature = "qualification"))]
impl HistogramMemberships {
    fn drain_before(
        &mut self,
        time: i64,
    ) -> impl Iterator<Item = (i64, u64, u128, Option<u8>)> + '_ {
        let windows = self.memberships.drain_before(time);
        let mut hints = self.first_hints.as_mut().map(|h| h.drain(..windows.len()));
        windows.map(move |(tick, count, units)| {
            (
                tick,
                count,
                units,
                hints
                    .as_mut()
                    .map(|h| h.next().expect("one hint per opening")),
            )
        })
    }
}

#[cfg(any(test, feature = "qualification"))]
#[derive(Clone, Copy)]
pub(crate) struct HistogramWindow {
    pub(crate) tick: i64,
    pub(crate) count: u64,
    pub(crate) last_member: i64,
    pub(crate) needs_replay: bool,
    pub(crate) first_hint: Option<u8>,
}

#[cfg(any(test, feature = "qualification"))]
impl HistogramWindow {
    fn new(
        tick: i64,
        count: u64,
        latest: (i64, i64),
        first_hint: Option<u8>,
        operator: Option<WindowOperator>,
        schedule: WindowSchedule,
    ) -> Self {
        Self {
            tick,
            count,
            last_member: latest.0,
            first_hint,
            needs_replay: match operator {
                Some(WindowOperator::SmoothedSelector) => true,
                Some(WindowOperator::Rolling(op)) => {
                    op.needs_histogram_pass(count, tick, schedule, latest)
                }
                _ => false,
            },
        }
    }
}

/// Each moving consumer owns its active memberships and the values needed at expiry.
#[cfg(any(test, feature = "qualification"))]
pub(crate) enum MovingWindows {
    Fold {
        values: FloatWindows,
        histograms: Option<AccountedBox<HistogramMemberships>>,
        replay_histograms: bool,
    },
    Selected {
        windows: WeightedWindows,
        values: EndpointValues,
        accepts_histograms: bool,
    },
    Instant {
        windows: WeightedWindows,
        pair: [Option<InstantPoint>; 2],
        counter: bool,
        start_timestamps: bool,
        accepts_histograms: bool,
    },
}

#[cfg(any(test, feature = "qualification"))]
pub(crate) enum EndpointValues {
    Last(SelectedEndpoint),
    First {
        runs: AccountedVec<(i64, SelectedEndpoint)>,
        head: usize,
    },
}

#[cfg(any(test, feature = "qualification"))]
impl MovingWindows {
    pub(crate) fn new(
        operator: WindowOperator,
        first: i64,
        account: &QueryAccounting,
        accepts_histograms: bool,
    ) -> Self {
        match operator {
            WindowOperator::Last | WindowOperator::Select(FoldKind::First) => Self::Selected {
                windows: WeightedWindows::new(first, account),
                values: if operator == WindowOperator::Last {
                    EndpointValues::Last(SelectedEndpoint::default())
                } else {
                    EndpointValues::First {
                        runs: AccountedVec::new(account, MemoryKind::Workspace),
                        head: 0,
                    }
                },
                accepts_histograms,
            },
            WindowOperator::Instant {
                counter,
                start_timestamps,
            } => Self::Instant {
                windows: WeightedWindows::new(first, account),
                pair: [None, None],
                counter,
                start_timestamps,
                accepts_histograms,
            },
            _ => Self::Fold {
                values: operator.open(first, account),
                histograms: None,
                replay_histograms: accepts_histograms,
            },
        }
    }

    pub(crate) fn receive(
        &mut self,
        sample: &SampleRef<'_>,
        ticks: crate::storage::TimeBounds,
        schedule: WindowSchedule,
        control: &Control,
        captures: &mut OwnedSamples,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let last = ticks.end_ms;
        if let Self::Selected {
            accepts_histograms, ..
        }
        | Self::Instant {
            accepts_histograms, ..
        } = self
        {
            if sample.value.is_stale() || sample.time_ms > last {
                return Ok(());
            }
            if !*accepts_histograms && !matches!(sample.value, SampleValueRef::Float(_)) {
                return Err(
                    EvaluationError::Unsupported("streaming range needs a float series").into(),
                );
            }
        }
        let (values, histograms, replay_histograms) = match self {
            Self::Fold {
                values,
                histograms,
                replay_histograms,
            } => (values, histograms, *replay_histograms),
            Self::Selected {
                windows, values, ..
            } => {
                let occupied = windows.windows.active.len();
                windows.receive(*sample, last, schedule, control, work)?;
                if let Some(&(last_tick, _, _)) = windows.windows.active.last() {
                    match values {
                        EndpointValues::Last(value) => {
                            value.update(
                                FoldKind::Last,
                                *sample,
                                control,
                                captures.accounting(),
                            )?;
                        }
                        EndpointValues::First { runs, .. }
                            if windows.windows.active.len() > occupied =>
                        {
                            // All windows opened by this sample have the same first value.
                            let mut value = SelectedEndpoint::default();
                            value.update(
                                FoldKind::First,
                                *sample,
                                control,
                                captures.accounting(),
                            )?;
                            runs.push((last_tick, value));
                        }
                        EndpointValues::First { .. } => {}
                    }
                }
                return Ok(());
            }
            Self::Instant {
                windows,
                pair,
                start_timestamps,
                ..
            } => {
                windows.receive(*sample, last, schedule, control, work)?;
                if let Some(&(end, _, _)) = windows.windows.active.first() {
                    let expired = pair[0].take();
                    pair[0] = pair[1].take();
                    let retained = u64::from(pair[0].as_ref().is_some_and(InstantPoint::is_float));
                    captures.resize(retained);
                    let value = window_value(sample.value, sample.time_ms, end);
                    let latest = InstantPoint::capture(
                        SampleRef { value, ..*sample },
                        *start_timestamps,
                        expired,
                        control,
                        captures.accounting(),
                    )?;
                    captures.resize(retained + u64::from(latest.is_float()));
                    pair[1] = Some(latest);
                }
                return Ok(());
            }
        };
        if !matches!(sample.value, SampleValueRef::Float(_))
            && (replay_histograms
                || matches!(
                    values,
                    FloatWindows::TimestampExtremum { .. }
                        | FloatWindows::Select {
                            kind: FoldKind::Min | FoldKind::Max,
                            ..
                        }
                        | FloatWindows::Rolling(
                            _,
                            RollingOperator::Numeric(FoldKind::Stdvar | FoldKind::Stddev)
                        )
                ))
        {
            if !sample.value.is_stale() && sample.time_ms <= last {
                let windows = histograms.get_or_insert_with(|| {
                    // Skip grid ticks already examined before this series first supplied a histogram.
                    let first = crate::range_rolling::first_window_tick(
                        sample.time_ms,
                        ticks.start_ms,
                        last,
                        schedule.step_ms,
                    );
                    let account = captures.accounting();
                    AccountedBox::new(
                        HistogramMemberships {
                            memberships: WeightedWindows::new(first, account),
                            latest: (sample.time_ms, sample.start_time_ms),
                            first_hints: None,
                        },
                        &AllocationContext::new(account, MemoryKind::Workspace),
                    )
                });
                windows.latest = (sample.time_ms, sample.start_time_ms);
                windows
                    .memberships
                    .receive(*sample, last, schedule, control, work)?;
            }
            return Ok(());
        }
        values.receive(sample, ticks, schedule, control, captures, work)
    }

    pub(crate) fn remember_header_hint(&mut self, hint: u8, account: &QueryAccounting) {
        if let Self::Fold {
            histograms: Some(histograms),
            replay_histograms: true,
            ..
        } = self
        {
            let len = histograms.memberships.windows.active.len();
            let hints = histograms.first_hints.get_or_insert_with(|| {
                let context = AllocationContext::new(account, MemoryKind::Workspace);
                AccountedBox::new(AccountedVec::new_in(Some(&context)), &context)
            });
            hints.resize(len, hint);
        }
    }

    fn histogram_fold(&self) -> Option<(WindowOperator, Option<i64>)> {
        let Self::Fold {
            values,
            replay_histograms: true,
            ..
        } = self
        else {
            return None;
        };
        Some(match values {
            FloatWindows::Rolling(floats, kind) => {
                (WindowOperator::Rolling(*kind), floats.last_open_tick())
            }
            FloatWindows::SmoothedSelector { windows, .. } => (
                WindowOperator::SmoothedSelector,
                windows.active.last().map(|w| w.0),
            ),
            _ => return None,
        })
    }

    pub(crate) fn histogram_operator(&self) -> Option<WindowOperator> {
        self.histogram_fold().map(|(operator, _)| operator)
    }

    pub(crate) fn first_histogram_window(
        &self,
        schedule: WindowSchedule,
    ) -> Option<HistogramWindow> {
        let Self::Fold {
            histograms: Some(histograms),
            ..
        } = self
        else {
            return None;
        };
        // The newest live float belongs to every occupied histogram tick through its last window.
        let active = &histograms.memberships.windows.active;
        let (kind, last_float_end) = self.histogram_fold()?;
        let first = last_float_end.map_or(0, |last| {
            active.partition_point(|(tick, _, _)| *tick <= last)
        });
        active.get(first).map(|&(tick, before, _)| {
            HistogramWindow::new(
                tick,
                histograms.memberships.windows.position - before,
                histograms.latest,
                histograms.first_hints.as_ref().map(|h| h[first]),
                Some(kind),
                schedule,
            )
        })
    }

    pub(crate) fn finish_before(
        &mut self,
        time: i64,
        schedule: WindowSchedule,
        control: &Control,
        captures: &mut OwnedSamples,
        account: &QueryAccounting,
        emit: &mut impl FnMut(
            i64,
            Option<SampleValueRef<'_>>,
            u64,
            &[Option<AnnotationKind>],
        ) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.finish_with_replay(
            time,
            schedule,
            control,
            captures,
            account,
            &mut |_| unreachable!("histogram arithmetic requires a completed forward visit"),
            emit,
        )
    }

    #[allow(clippy::too_many_arguments)]
    pub(crate) fn finish_with_replay(
        &mut self,
        time: i64,
        schedule: WindowSchedule,
        control: &Control,
        captures: &mut OwnedSamples,
        account: &QueryAccounting,
        replay: &mut impl FnMut(HistogramWindow) -> Result<Output, ExecutionError>,
        emit: &mut impl FnMut(
            i64,
            Option<SampleValueRef<'_>>,
            u64,
            &[Option<AnnotationKind>],
        ) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let histogram_operator = self.histogram_operator();
        let (values, histograms) = match self {
            Self::Fold {
                values, histograms, ..
            } => (values, histograms),
            Self::Selected {
                windows, values, ..
            } => {
                for (tick, _, units) in windows.drain_before(time) {
                    control.check()?;
                    let value = match values {
                        EndpointValues::Last(value) => value.value(),
                        EndpointValues::First { runs, head } => runs[*head].1.value(),
                    };
                    emit(tick, Some(value), report_units(units, account), &[])?;
                    if let EndpointValues::First { runs, head } = values
                        && tick == runs[*head].0
                    {
                        // Release the payload on its last tick and compact the descriptors in batches.
                        runs[*head].1 = SelectedEndpoint::default();
                        *head += 1;
                        if *head >= runs.len() - *head {
                            runs.drain(..*head);
                            *head = 0;
                        }
                    }
                }
                if let EndpointValues::Last(value) = values
                    && windows.windows.active.is_empty()
                {
                    *value = SelectedEndpoint::default();
                }
                return Ok(());
            }
            Self::Instant {
                windows,
                pair,
                counter,
                ..
            } => {
                let last_tick = windows.windows.active.last().map(|w| w.0);
                for (tick, count, units) in windows.drain_before(time) {
                    control.check()?;
                    // A later window may contain only the newest of the retained pair.
                    let result = if count >= 2 {
                        let [Some(first), Some(last)] = pair else {
                            unreachable!("two members require two endpoints")
                        };
                        first.evaluate(last, *counter, Some(tick) == last_tick, control, account)?
                    } else {
                        RateOutput::default()
                    };
                    emit(
                        tick,
                        result.value.as_ref().map(OwnedValue::as_ref),
                        report_units(units, account),
                        &result.annotations,
                    )?;
                }
                let live = windows.windows.tail_len(2);
                if live < 2 {
                    pair[0] = None;
                    if live == 0 {
                        pair[1] = None;
                    }
                    captures.resize(u64::from(
                        pair[1].as_ref().is_some_and(InstantPoint::is_float),
                    ));
                }
                return Ok(());
            }
        };
        let float_notes = |overlap| -> &'static [Option<AnnotationKind>] {
            if overlap {
                &[Some(AnnotationKind::StartTimeOverlap)]
            } else {
                &[]
            }
        };
        let Some(histograms) = histograms else {
            return values.finish_before(
                time,
                schedule,
                control,
                captures,
                &mut |end, value, units, overlap| {
                    emit(
                        end,
                        value.map(SampleValueRef::Float),
                        units,
                        float_notes(overlap),
                    )
                },
            );
        };
        let latest = histograms.latest;
        let mut histograms = histograms.drain_before(time).peekable();
        // Drain in tick order; the final call emits histogram-only windows after the last float.
        let mut complete = |float: Option<(i64, Option<f64>, u64, bool)>| {
            while let Some((tick, count, weight, hint)) =
                histograms.next_if(|(tick, _, _, _)| float.is_none_or(|(end, _, _, _)| *tick < end))
            {
                control.check()?;
                let units = report_units(weight, account);
                let window =
                    HistogramWindow::new(tick, count, latest, hint, histogram_operator, schedule);
                if window.needs_replay {
                    let result = replay(window)?;
                    emit(
                        tick,
                        result.value.as_ref().map(OwnedValue::as_ref),
                        units,
                        &result.annotations,
                    )?;
                } else {
                    emit(tick, None, units, &[])?;
                }
            }
            if let Some((end, value, units, overlap)) = float {
                if let Some((_, _, weight, _)) = histograms.next_if(|(tick, _, _, _)| *tick == end)
                {
                    let (value, note) = if histogram_operator.is_some() {
                        (None, AnnotationKind::MixedFloatsHistograms)
                    } else {
                        (
                            value.map(SampleValueRef::Float),
                            AnnotationKind::HistogramIgnoredInMixedRange,
                        )
                    };
                    emit(
                        end,
                        value,
                        report_units(u128::from(units) + weight, account),
                        &[Some(note)],
                    )?;
                } else {
                    emit(
                        end,
                        value.map(SampleValueRef::Float),
                        units,
                        float_notes(overlap),
                    )?;
                }
            }
            Ok(())
        };
        values.finish_before(
            time,
            schedule,
            control,
            captures,
            &mut |end, value, units, overlap| complete(Some((end, value, units, overlap))),
        )?;
        complete(None)
    }

    pub(crate) fn read_units(&self, account: &QueryAccounting) -> u64 {
        match self {
            Self::Selected { windows, .. } | Self::Instant { windows, .. } => {
                report_units(windows.units, account)
            }
            Self::Fold {
                values, histograms, ..
            } => {
                let units = values.read_units(account);
                histograms.as_ref().map_or(units, |h| {
                    report_units(u128::from(units) + h.memberships.units, account)
                })
            }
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
