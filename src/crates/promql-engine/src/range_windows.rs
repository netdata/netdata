// SPDX-License-Identifier: GPL-3.0-or-later
//! State owned by one chronological float range function for one series.
use crate::{
    accounting::{AccountedVec, MemoryKind, QueryAccounting},
    execution::ExecutionError,
    range_float::Point,
    range_reduce::FoldKind,
    range_rolling::{RollingOperator, WindowSchedule, WindowWork, Windows},
    statistics::OwnedSamples,
    storage::{Control, ControlStride, Interrupted},
    value::SampleRef,
};

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum WindowOperator {
    Rolling(RollingOperator),
    Count,
    Present,
    Last,
    Extremum(FoldKind),
    Instant {
        counter: bool,
        start_timestamps: bool,
    },
}

// A count needs only its end and initial stream position. An extremum also keeps one float.
pub(crate) struct OccupiedWindows<T> {
    active: AccountedVec<(i64, u64, T)>,
    seen: u64,
    next: i64,
}

impl<T: Copy> OccupiedWindows<T> {
    fn new(first: i64, account: &QueryAccounting) -> Self {
        Self {
            active: AccountedVec::new(account, MemoryKind::Workspace),
            seen: 0,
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
        schedule.open_for_sample(time, &mut self.next, last, control, |end| {
            self.active
                .push_with_capacity_hint((end, self.seen, initial), schedule.max_windows);
        })?;
        work.max_windows = work.max_windows.max(self.active.len() as u64);
        self.seen += u64::from(!self.active.is_empty());
        Ok(())
    }
    fn tail_len(&self, limit: u64) -> u64 {
        self.active
            .first()
            .map_or(0, |(_, before, _)| (self.seen - before).min(limit))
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
            emit(end, value, self.seen - before)?;
        }
        Ok(())
    }
}

pub(crate) enum FloatWindows {
    Rolling(Windows, RollingOperator),
    Counts {
        windows: OccupiedWindows<()>,
        present: bool,
    },
    Last {
        windows: OccupiedWindows<()>,
        latest: f64,
    },
    Extremum {
        windows: OccupiedWindows<f64>,
        kind: FoldKind,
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
            Self::Rolling(kind) => FloatWindows::Rolling(Windows::new(first, account), kind),
            Self::Count | Self::Present => FloatWindows::Counts {
                windows: OccupiedWindows::new(first, account),
                present: self == Self::Present,
            },
            Self::Last => FloatWindows::Last {
                windows: OccupiedWindows::new(first, account),
                latest: 0.,
            },
            Self::Extremum(kind) => FloatWindows::Extremum {
                windows: OccupiedWindows::new(first, account),
                kind,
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
        sample: SampleRef<'_>,
        value: f64,
        last: i64,
        schedule: WindowSchedule,
        control: &Control,
        captures: &mut OwnedSamples,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let time = sample.time_ms;
        match self {
            Self::Rolling(w, kind) => {
                w.receive(time, value, last, schedule, *kind, control, captures, work)?
            }
            Self::Counts { windows, .. } => {
                windows.open_for_sample(time, last, schedule, (), control, work)?
            }
            Self::Last { windows, latest } => {
                windows.open_for_sample(time, last, schedule, (), control, work)?;
                *latest = value;
                captures.resize(windows.tail_len(1));
            }
            Self::Instant {
                windows,
                tail,
                start_timestamps,
                ..
            } => {
                windows.open_for_sample(time, last, schedule, (), control, work)?;
                if !windows.active.is_empty() {
                    tail[0] = tail[1];
                    tail[1] = Point::from_sample(sample, value, *start_timestamps);
                }
                captures.resize(windows.tail_len(2));
            }
            Self::Extremum { windows, kind } => {
                let mut stride = ControlStride::new(control);
                for (_, _, current) in windows.active.iter_mut() {
                    stride.tick()?;
                    if kind.replaces_extremum(*current, value) {
                        *current = value;
                    }
                }
                let opened = windows.open_for_sample(time, last, schedule, value, control, work);
                captures.resize(windows.active.len() as u64);
                opened?;
                work.folds = work.folds.saturating_add(windows.active.len() as u64);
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
        emit: &mut impl FnMut(i64, Option<f64>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        match self {
            Self::Rolling(w, kind) => {
                w.finish_before(time, schedule, *kind, control, captures, emit)
            }
            Self::Counts { windows, present } => {
                windows.finish_before(time, control, |end, (), count| {
                    emit(end, Some(if *present { 1. } else { count as f64 }), count)
                })
            }
            Self::Last { windows, latest } => {
                windows.finish_before(time, control, |end, (), count| {
                    emit(end, Some(*latest), count)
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
                    emit(end, value, count)
                })?;
                captures.resize(windows.tail_len(2));
                Ok(())
            }
            Self::Extremum { windows, .. } => {
                windows.finish_before(time, control, |end, value, count| {
                    emit(end, Some(value), count)?;
                    captures.resize(captures.units() - 1);
                    Ok(())
                })
            }
        }
    }

    pub(crate) fn seen(&self) -> u64 {
        match self {
            Self::Rolling(w, _) => w.seen,
            Self::Counts { windows, .. }
            | Self::Last { windows, .. }
            | Self::Instant { windows, .. } => windows.seen,
            Self::Extremum { windows, .. } => windows.seen,
        }
    }
}
