// SPDX-License-Identifier: GPL-3.0-or-later
//! Chronological folds over overlapping, left-open windows.
use crate::{
    accounting::{AccountedVec, MemoryKind, QueryAccounting},
    execution::ExecutionError,
    numerical::{source_add, source_mul, source_sub},
    range_float::{Extrapolation, RateKind, RateWindow, extrapolation_factor},
    range_reduce::{FoldKind, NumericalFold},
    statistics::OwnedSamples,
    storage::{Control, ControlStride, Interrupted},
};

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum RollingOperator {
    Extrapolated(RateKind),
    Numeric(FoldKind),
}

#[cfg(any(test, feature = "qualification"))]
impl RollingOperator {
    // Extrapolation without source start timestamps requires two live members.
    pub(crate) fn needs_histogram_pass(self, count: u64) -> bool {
        matches!(self, Self::Numeric(_)) || count >= 2
    }
}

#[derive(Clone, Copy)]
pub(crate) struct WindowSchedule {
    pub(crate) step_ms: i64,
    pub(crate) width: i64,
    pub(crate) range_ns: i64,
    pub(crate) max_windows: usize,
}

/// Earliest tick at or after a sample on the prepared grid from `first` through `last`.
pub(crate) fn first_window_tick(time: i64, first: i64, last: i64, step: i64) -> i64 {
    debug_assert!(step > 0 && first <= last && time <= last);
    if time <= first {
        first
    } else {
        time + (last - time) % step
    }
}

impl WindowSchedule {
    pub(crate) fn rate_window(self, end_ms: i64, start_timestamps: bool) -> RateWindow {
        RateWindow {
            start_ms: end_ms - self.width,
            end_ms,
            range_ns: self.range_ns,
            start_timestamps,
        }
    }

    // A window (end - width, end] is allocated only after its first present sample.
    pub(crate) fn open_for_sample(
        self,
        time: i64,
        next: &mut i64,
        last: i64,
        control: &Control,
        mut open: impl FnMut(i64),
    ) -> Result<(), Interrupted> {
        while *next <= last && *next - self.width < time {
            control.check()?;
            if time <= *next {
                open(*next);
            }
            *next += self.step_ms;
        }
        Ok(())
    }
}

#[derive(Default)]
pub(crate) struct WindowWork {
    pub(crate) folds: u64,
    pub(crate) max_windows: u64,
    pub(crate) max_resets: u64,
}

enum Accumulator {
    First(f64),
    Numeric(NumericalFold),
}

struct Window {
    end: i64,
    first_time: i64,
    before: u64,
    accumulator: Accumulator,
}

pub(crate) struct Windows {
    active: AccountedVec<Window>,
    // Only drops between consecutive present samples within a still-open window are needed.
    resets: AccountedVec<(i64, f64)>,
    previous: Option<(i64, f64)>,
    pub(crate) seen: u64,
    next: i64,
}

impl Windows {
    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn last_open_tick(&self) -> Option<i64> {
        self.active.last().map(|window| window.end)
    }

    pub(crate) fn new(first: i64, account: &QueryAccounting) -> Self {
        Self {
            active: AccountedVec::new(account, MemoryKind::Workspace),
            resets: AccountedVec::new(account, MemoryKind::Workspace),
            previous: None,
            seen: 0,
            next: first,
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub(crate) fn receive(
        &mut self,
        time: i64,
        value: f64,
        last: i64,
        schedule: WindowSchedule,
        operator: RollingOperator,
        control: &Control,
        captures: &mut OwnedSamples,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        schedule.open_for_sample(time, &mut self.next, last, control, |end| {
            self.active.push_with_capacity_hint(
                Window {
                    end,
                    first_time: time,
                    before: self.seen,
                    accumulator: match operator {
                        RollingOperator::Numeric(kind) => {
                            Accumulator::Numeric(NumericalFold::new(kind).expect("numeric fold"))
                        }
                        RollingOperator::Extrapolated(_) => Accumulator::First(value),
                    },
                },
                schedule.max_windows,
            );
            work.max_windows = work.max_windows.max(self.active.len() as u64);
        })?;
        if !self.active.is_empty() {
            if let RollingOperator::Extrapolated(kind) = operator {
                if kind != RateKind::Delta
                    && let Some((previous_time, previous_value)) = self.previous
                    && value < previous_value
                    && previous_time >= self.active[0].first_time
                {
                    self.resets.push((time, previous_value));
                    work.max_resets = work.max_resets.max(self.resets.len() as u64);
                }
                self.previous = Some((time, value));
                captures.resize(1 + self.resets.len() as u64 + self.active.len() as u64);
            } else {
                work.folds = work.folds.saturating_add(self.active.len() as u64);
                let mut stride = ControlStride::new(control);
                for window in self.active.iter_mut() {
                    stride.tick()?;
                    let Accumulator::Numeric(fold) = &mut window.accumulator else {
                        unreachable!("numeric window")
                    };
                    fold.add(value);
                }
            }
            self.seen += 1;
        }
        Ok(())
    }

    pub(crate) fn finish_before(
        &mut self,
        time: i64,
        schedule: WindowSchedule,
        operator: RollingOperator,
        control: &Control,
        captures: &mut OwnedSamples,
        emit: &mut impl FnMut(i64, Option<f64>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let expired = self.active.partition_point(|w| w.end < time);
        if expired == 0 {
            return Ok(());
        }
        for w in self.active.drain(..expired) {
            control.check()?;
            let count = self.seen - w.before;
            let value = match (operator, w.accumulator) {
                (RollingOperator::Numeric(kind), Accumulator::Numeric(fold)) => {
                    Some(fold.finish(kind))
                }
                (RollingOperator::Extrapolated(kind), Accumulator::First(first_value)) => {
                    let (last_time, last_value) = self.previous.expect("occupied rate window");
                    let mut delta = source_sub(last_value, first_value);
                    let start = self.resets.partition_point(|(t, _)| *t <= w.first_time);
                    let mut stride = ControlStride::new(control);
                    for &(_, correction) in &self.resets[start..] {
                        stride.tick()?;
                        delta = source_add(delta, correction);
                    }
                    let window = schedule.rate_window(w.end, false);
                    extrapolation_factor(
                        window.into(),
                        kind,
                        Extrapolation {
                            first_time: w.first_time,
                            last_time,
                            first_start: 0,
                            count,
                            first_value,
                            result_value: delta,
                        },
                    )
                    .map(|factor| source_mul(delta, factor))
                }
                _ => unreachable!("window and operator must agree"),
            };
            emit(w.end, value, count)?;
        }
        let discard = self.active.first().map_or(self.resets.len(), |w| {
            self.resets.partition_point(|(t, _)| *t <= w.first_time)
        });
        self.resets.drain(..discard);
        if matches!(operator, RollingOperator::Extrapolated(_)) {
            if self.active.is_empty() {
                self.previous = None;
            }
            captures.resize(
                self.active.len() as u64
                    + self.resets.len() as u64
                    + u64::from(self.previous.is_some()),
            );
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::accounting::EngineAccounting;

    #[test]
    fn a_gap_releases_all_rate_sample_credits_before_the_next_window() {
        for kind in [RateKind::Rate, RateKind::Increase, RateKind::Delta] {
            let operator = RollingOperator::Extrapolated(kind);
            let account = EngineAccounting::default().query();
            let mut windows = Windows::new(3000, &account);
            let mut captures = OwnedSamples::new(&account, 0);
            let mut work = WindowWork::default();
            let control = Control::default();
            let schedule = WindowSchedule {
                step_ms: 1000,
                width: 3000,
                range_ns: 3_000_000_000,
                max_windows: 3,
            };
            for (time, value) in [(1000, 10.), (2000, 0.), (3000, 1.)] {
                windows
                    .receive(
                        time,
                        value,
                        9000,
                        schedule,
                        operator,
                        &control,
                        &mut captures,
                        &mut work,
                    )
                    .unwrap();
            }
            assert_eq!(work.max_resets, u64::from(kind != RateKind::Delta));
            assert!(captures.units() > 0);
            let mut rows = Vec::new();
            windows
                .finish_before(
                    9000,
                    schedule,
                    operator,
                    &control,
                    &mut captures,
                    &mut |t, _, n| {
                        rows.push((t, n));
                        Ok(())
                    },
                )
                .unwrap();
            assert_eq!(rows, [(3000, 3), (4000, 2), (5000, 1)]);
            assert_eq!(captures.units(), 0);
            windows
                .receive(
                    9000,
                    0.,
                    9000,
                    schedule,
                    operator,
                    &control,
                    &mut captures,
                    &mut work,
                )
                .unwrap();
            assert!(windows.resets.is_empty());
            assert_eq!(captures.units(), 2);
        }
    }
}
