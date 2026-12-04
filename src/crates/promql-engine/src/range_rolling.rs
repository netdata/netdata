// SPDX-License-Identifier: GPL-3.0-or-later
//! Chronological folds over overlapping, left-open windows.
use crate::{
    accounting::{AccountedVec, MemoryKind, QueryAccounting},
    execution::ExecutionError,
    numerical::{source_add, source_sub},
    range_float::{
        Extrapolation, Point, RateKind, RateWindow, extrapolated_float, start_time_overlap,
        start_timestamp_reset,
    },
    range_reduce::{FoldKind, NumericalFold},
    statistics::OwnedSamples,
    storage::{Control, ControlStride, Interrupted, TimeBounds},
};

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum RollingOperator {
    Extrapolated {
        kind: RateKind,
        start_timestamps: bool,
    },
    Numeric(FoldKind),
    #[cfg(any(test, feature = "qualification"))]
    Extended {
        kind: RateKind,
        smoothed: bool,
    },
}

#[cfg(any(test, feature = "qualification"))]
impl RollingOperator {
    pub(crate) fn needs_histogram_pass(
        self,
        count: u64,
        tick: i64,
        schedule: WindowSchedule,
        (last_time, last_start): (i64, i64),
    ) -> bool {
        match self {
            Self::Numeric(_) | Self::Extended { .. } => true,
            Self::Extrapolated {
                kind,
                start_timestamps,
            } => {
                count >= 2
                    || start_timestamps
                        && crate::range_float::uses_first_start(
                            schedule.rate_window(tick, true).into(),
                            kind,
                            last_time,
                            last_start,
                        )
            }
        }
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
    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn extended_window(self, physical_end: i64, smoothed: bool) -> RateWindow {
        let interior = self.range_ns / 1_000_000;
        // A whole-ms range has one equally wide lookback on each side under smoothing.
        let right = if smoothed {
            (self.width - interior) / 2
        } else {
            0
        };
        let end_ms = physical_end - right;
        RateWindow {
            start_ms: end_ms - interior,
            end_ms,
            range_ns: self.range_ns,
            start_timestamps: false,
        }
    }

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
        if *next < time && *next <= last {
            // Ticks before the sample cannot hold it, so a sparse gap costs one poll, not one per tick.
            control.check()?;
            let step = i128::from(self.step_ms);
            let to_sample = (i128::from(time) - i128::from(*next) + step - 1) / step;
            let past_last = (i128::from(last) - i128::from(*next)) / step + 1;
            let skipped = i128::from(*next) + to_sample.min(past_last) * step;
            *next = i64::try_from(skipped).unwrap_or(i64::MAX);
        }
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
    First(Point),
    Numeric(NumericalFold),
    #[cfg(any(test, feature = "qualification"))]
    Extended(crate::range_extended::ExtendedFloats),
}

struct Window {
    end: i64,
    before: u64,
    accumulator: Accumulator,
}

pub(crate) struct Windows {
    active: AccountedVec<Window>,
    // Only drops between consecutive present samples within a still-open window are needed.
    resets: AccountedVec<(i64, f64)>,
    previous: Point,
    // Settlement precedes every later input. The latest overlap is in this window if its right endpoint follows the first member.
    last_overlap: i64,
    pub(crate) seen: u64,
}

impl Windows {
    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn last_open_tick(&self) -> Option<i64> {
        self.active.last().map(|window| window.end)
    }

    pub(crate) fn new(account: &QueryAccounting) -> Self {
        Self {
            active: AccountedVec::new(account, MemoryKind::Workspace),
            resets: AccountedVec::new(account, MemoryKind::Workspace),
            previous: Point::default(),
            last_overlap: i64::MIN,
            seen: 0,
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub(crate) fn receive(
        &mut self,
        point: Point,
        ticks: TimeBounds,
        schedule: WindowSchedule,
        operator: RollingOperator,
        control: &Control,
        captures: &mut OwnedSamples,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let time = point.time;
        if time > ticks.end_ms {
            return Ok(());
        }
        // Earlier ticks settled before this sample. The newest open end identifies the next unopened tick.
        let mut next = self.active.last().map_or_else(
            || first_window_tick(time, ticks.start_ms, ticks.end_ms, schedule.step_ms),
            |w| w.end + schedule.step_ms,
        );
        schedule.open_for_sample(time, &mut next, ticks.end_ms, control, |end| {
            self.active.push_with_capacity_hint(
                Window {
                    end,
                    before: self.seen,
                    accumulator: match operator {
                        RollingOperator::Numeric(kind) => {
                            Accumulator::Numeric(NumericalFold::new(kind).expect("numeric fold"))
                        }
                        RollingOperator::Extrapolated { .. } => Accumulator::First(point),
                        #[cfg(any(test, feature = "qualification"))]
                        RollingOperator::Extended { .. } => {
                            Accumulator::Extended(Default::default())
                        }
                    },
                },
                schedule.max_windows,
            );
            work.max_windows = work.max_windows.max(self.active.len() as u64);
        })?;
        if !self.active.is_empty() {
            if let RollingOperator::Extrapolated {
                kind,
                start_timestamps,
            } = operator
            {
                if kind != RateKind::Delta && self.seen > self.active[0].before {
                    let previous = self.previous;
                    if start_timestamps
                        && start_time_overlap(previous.start, previous.time, point.start)
                    {
                        self.last_overlap = time;
                    }
                    if point.value < previous.value
                        || start_timestamps
                            && start_timestamp_reset(
                                previous.start,
                                previous.time,
                                point.start,
                                time,
                            )
                    {
                        self.resets.push((time, previous.value));
                        work.max_resets = work.max_resets.max(self.resets.len() as u64);
                    }
                }
                self.previous = point;
                captures.resize(1 + self.resets.len() as u64 + self.active.len() as u64);
            } else {
                work.folds = work.folds.saturating_add(self.active.len() as u64);
                let mut stride = ControlStride::new(control);
                for window in self.active.iter_mut() {
                    stride.tick()?;
                    match &mut window.accumulator {
                        Accumulator::Numeric(fold) => fold.add(point.value),
                        #[cfg(any(test, feature = "qualification"))]
                        Accumulator::Extended(floats) => {
                            let RollingOperator::Extended { kind, smoothed } = operator else {
                                unreachable!("extended window")
                            };
                            let interval = schedule.extended_window(window.end, smoothed);
                            let before = floats.captures();
                            floats.receive(
                                time,
                                point.value,
                                interval.start_ms,
                                interval.end_ms,
                                kind,
                                smoothed,
                            );
                            if floats.captures() != before {
                                captures.resize(captures.units() + floats.captures() - before);
                            }
                        }
                        Accumulator::First(_) => {
                            unreachable!("ordinary rates update the shared reset list")
                        }
                    }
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
        emit: &mut impl FnMut(i64, Option<f64>, u64, bool) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let expired = self.active.partition_point(|w| w.end < time);
        if expired == 0 {
            return Ok(());
        }
        for w in self.active.drain(..expired) {
            control.check()?;
            let count = self.seen - w.before;
            let (value, overlap) = match (operator, w.accumulator) {
                #[cfg(any(test, feature = "qualification"))]
                (RollingOperator::Extended { kind, .. }, Accumulator::Extended(floats)) => {
                    let value = floats.rate(kind, schedule.range_ns);
                    captures.resize(captures.units() - floats.captures());
                    (value, false)
                }
                (RollingOperator::Numeric(kind), Accumulator::Numeric(fold)) => {
                    (Some(fold.finish(kind)), false)
                }
                (
                    RollingOperator::Extrapolated {
                        kind,
                        start_timestamps,
                    },
                    Accumulator::First(first),
                ) => {
                    let mut delta = source_sub(self.previous.value, first.value);
                    let start = self.resets.partition_point(|(t, _)| *t <= first.time);
                    let mut stride = ControlStride::new(control);
                    for &(_, correction) in &self.resets[start..] {
                        stride.tick()?;
                        delta = source_add(delta, correction);
                    }
                    let window = schedule.rate_window(w.end, start_timestamps);
                    let value = extrapolated_float(
                        window.into(),
                        kind,
                        Extrapolation {
                            first_time: first.time,
                            last_time: self.previous.time,
                            first_start: first.start,
                            count,
                            first_value: first.value,
                            result_value: delta,
                        },
                    );
                    (value, start_timestamps && self.last_overlap > first.time)
                }
                _ => unreachable!("window and operator must agree"),
            };
            emit(w.end, value, count, overlap)?;
        }
        if matches!(operator, RollingOperator::Extrapolated { .. }) {
            let discard = self.active.first().map_or(self.resets.len(), |w| {
                let Accumulator::First(first) = w.accumulator else {
                    unreachable!("rate window")
                };
                self.resets.partition_point(|(t, _)| *t <= first.time)
            });
            self.resets.drain(..discard);
            if self.active.is_empty() {
                self.previous = Point::default();
                self.last_overlap = i64::MIN;
            }
            captures.resize(
                self.active.len() as u64
                    + self.resets.len() as u64
                    + u64::from(!self.active.is_empty()),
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
    fn sparse_openings_poll_only_the_gap_and_occupied_windows() {
        let control = Control {
            deadline: Some(std::time::Instant::now() + std::time::Duration::from_secs(600)),
            ..Control::default()
        };
        let high = i64::MAX;
        for (start, time, last, width, expected, following) in [
            (-10_003, 3, 36, 12, &[7, 14][..], 21),
            (-10_003, 7, 36, 12, &[7, 14], 21),
            (-10_003, -99, 36, 12, &[-98, -91], -84),
            (-10_003, -10_006, 36, 12, &[-10_003, -9_996], -9_989),
            (-10_003, 9, 10, 12, &[], 14),
            (-10_003, 11, 10, 12, &[], 14),
            (14, 18, 10, 12, &[], 14),
            (-10_003, 3, 36, 1, &[], 7),
            (
                high - 10_005,
                high - 13,
                high - 8,
                12,
                &[high - 9],
                high - 2,
            ),
        ] {
            let schedule = WindowSchedule {
                step_ms: 7,
                width,
                range_ns: width * 1_000_000,
                max_windows: 2,
            };
            let mut next = start;
            let mut opened = Vec::new();
            crate::storage::clock_reads::take();
            schedule
                .open_for_sample(time, &mut next, last, &control, |end| opened.push(end))
                .unwrap();
            let polls: u64 = crate::storage::clock_reads::take().values().sum();
            assert_eq!(opened, expected);
            assert_eq!(next, following);
            assert!(polls <= opened.len() as u64 + 2, "{polls} polls at {time}");
        }

        let schedule = WindowSchedule {
            step_ms: 7,
            width: 1,
            range_ns: 1_000_000,
            max_windows: 1,
        };
        let mut next = -10_003;
        control.cancellation.cancel();
        assert_eq!(
            schedule.open_for_sample(3, &mut next, 10, &control, |_| panic!("empty window")),
            Err(Interrupted::Cancelled)
        );
        assert_eq!(next, -10_003);
    }

    #[test]
    fn extended_boundaries_fit_in_the_ordinary_rolling_window() {
        assert!(size_of::<crate::range_extended::ExtendedFloats>() <= size_of::<NumericalFold>());
        assert_eq!(size_of::<Window>(), size_of::<(i64, u64, NumericalFold)>());
    }

    #[test]
    fn a_gap_releases_all_rate_sample_credits_before_the_next_window() {
        for kind in [RateKind::Rate, RateKind::Increase, RateKind::Delta] {
            let operator = RollingOperator::Extrapolated {
                kind,
                start_timestamps: false,
            };
            let account = EngineAccounting::default().query();
            let mut windows = Windows::new(&account);
            let ticks = TimeBounds {
                start_ms: 3000,
                end_ms: 9000,
            };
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
                        Point {
                            time,
                            start: 0,
                            value,
                        },
                        ticks,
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
                    &mut |t, _, n, _| {
                        rows.push((t, n));
                        Ok(())
                    },
                )
                .unwrap();
            assert_eq!(rows, [(3000, 3), (4000, 2), (5000, 1)]);
            assert_eq!(captures.units(), 0);
            windows
                .receive(
                    Point {
                        time: 9000,
                        start: 0,
                        value: 0.,
                    },
                    ticks,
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
