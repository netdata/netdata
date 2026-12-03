// SPDX-License-Identifier: GPL-3.0-or-later
//! State owned by one chronological range function with float output.
use crate::{
    accounting::{AccountedVec, MemoryKind, QueryAccounting},
    evaluator::EvaluationError,
    execution::ExecutionError,
    matrix_reader::window_value,
    range_float::Point,
    range_reduce::FoldKind,
    range_rolling::{RollingOperator, WindowSchedule, WindowWork, Windows},
    statistics::{OwnedSamples, weight},
    storage::{Control, ControlStride, Interrupted},
    value::{SampleRef, SampleValueRef},
};

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum WindowOperator {
    Rolling(RollingOperator),
    Count,
    Present,
    Last,
    Select(FoldKind),
    Transitions {
        kind: FoldKind,
        start_timestamps: bool,
    },
    Instant {
        counter: bool,
        start_timestamps: bool,
    },
}

// Each occupied window records its first stream position and the operator's initial state.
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
        windows: OccupiedWindows<u128>,
        read_units: u128,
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
    Transitions {
        windows: OccupiedWindows<i64>,
        previous: Option<Point>,
        total: i64,
        kind: FoldKind,
        start_timestamps: bool,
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
                read_units: 0,
                present: self == Self::Present,
            },
            Self::Last => FloatWindows::Last {
                windows: OccupiedWindows::new(first, account),
                latest: 0.,
            },
            Self::Select(kind) => FloatWindows::Select {
                windows: OccupiedWindows::new(first, account),
                kind,
            },
            Self::Transitions {
                kind,
                start_timestamps,
            } => FloatWindows::Transitions {
                windows: OccupiedWindows::new(first, account),
                previous: None,
                total: 0,
                kind,
                start_timestamps,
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
        last: i64,
        schedule: WindowSchedule,
        control: &Control,
        captures: &mut OwnedSamples,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        if sample.value.is_stale() {
            return Ok(());
        }
        let time = sample.time_ms;
        match (self, sample.value) {
            (Self::Rolling(w, kind), SampleValueRef::Float(value)) => {
                w.receive(time, value, last, schedule, *kind, control, captures, work)?
            }
            (
                Self::Counts {
                    windows,
                    read_units,
                    ..
                },
                value,
            ) => {
                windows.open_for_sample(time, last, schedule, *read_units, control, work)?;
                if let Some(&(end, _, _)) = windows.active.first() {
                    // The reference keeps the representation first admitted to overlapping windows.
                    *read_units += u128::from(weight(window_value(value, time, end)));
                }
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
                    tail[1] = Point::from_sample(sample, value, *start_timestamps);
                }
                captures.resize(windows.tail_len(2));
            }
            (Self::Select { windows, kind }, SampleValueRef::Float(value)) => {
                if *kind != FoldKind::First {
                    let mut stride = ControlStride::new(control);
                    for (_, _, current) in windows.active.iter_mut() {
                        stride.tick()?;
                        if kind.replaces_extremum(*current, value) {
                            *current = value;
                        }
                    }
                }
                let opened = windows.open_for_sample(time, last, schedule, value, control, work);
                captures.resize(windows.active.len() as u64);
                opened?;
                if *kind != FoldKind::First {
                    work.folds = work.folds.saturating_add(windows.active.len() as u64);
                }
            }
            (
                Self::Transitions {
                    windows,
                    previous,
                    total,
                    kind,
                    start_timestamps,
                },
                SampleValueRef::Float(value),
            ) => {
                let current = Point::from_sample(sample, value, *start_timestamps);
                if let Some(old) = *previous {
                    *total = total.wrapping_add(i64::from(kind.float_transition(old, current)));
                    work.folds = work.folds.saturating_add(1);
                }
                // A window starts after any transition into its first sample.
                windows.open_for_sample(time, last, schedule, *total, control, work)?;
                *previous = (!windows.active.is_empty()).then_some(current);
                captures.resize(u64::from(previous.is_some()));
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
        emit: &mut impl FnMut(i64, Option<f64>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        match self {
            Self::Rolling(w, kind) => {
                w.finish_before(time, schedule, *kind, control, captures, emit)
            }
            Self::Counts {
                windows,
                read_units,
                present,
            } => windows.finish_before(time, control, |end, before, count| {
                let units = report_units(*read_units - before, captures.accounting());
                emit(end, Some(if *present { 1. } else { count as f64 }), units)
            }),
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
            Self::Select { windows, .. } => {
                windows.finish_before(time, control, |end, value, count| {
                    emit(end, Some(value), count)?;
                    captures.resize(captures.units() - 1);
                    Ok(())
                })
            }
            Self::Transitions {
                windows,
                previous,
                total,
                ..
            } => {
                windows.finish_before(time, control, |end, at_first, count| {
                    emit(end, Some(total.wrapping_sub(at_first) as f64), count)
                })?;
                if windows.active.is_empty() {
                    *previous = None;
                    captures.resize(0);
                }
                Ok(())
            }
        }
    }

    pub(crate) fn read_units(&self, account: &QueryAccounting) -> u64 {
        match self {
            Self::Rolling(w, _) => w.seen,
            Self::Counts { read_units, .. } => report_units(*read_units, account),
            Self::Last { windows, .. } | Self::Instant { windows, .. } => windows.seen,
            Self::Select { windows, .. } => windows.seen,
            Self::Transitions { windows, .. } => windows.seen,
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
            }
            .open(2000, &account);
            let mut work = WindowWork::default();
            let mut actual = Vec::new();
            let mut emit = |end, value: Option<f64>, count| {
                actual.push((end, value.unwrap(), count));
                Ok(())
            };
            for (time_ms, start_time_ms) in [(1000, 200), (2000, 500), (3000, 2500), (8000, 0)] {
                windows
                    .finish_before(time_ms, schedule, &control, &mut captures, &mut emit)
                    .unwrap();
                if time_ms == 8000 {
                    assert_eq!(captures.units(), 0);
                }
                let sample = SampleRef {
                    time_ms,
                    start_time_ms,
                    value: SampleValueRef::Float(4.),
                };
                windows
                    .receive(sample, 9000, schedule, &control, &mut captures, &mut work)
                    .unwrap();
                assert_eq!(captures.units(), 1);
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
            assert_eq!(captures.units(), 0);
            assert_eq!(work.max_windows, 3);
            drop(windows);
            account.snapshot().assert_memory_released();
        }
    }
}
